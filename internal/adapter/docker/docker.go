package docker

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"envbench/internal/adapter"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

type Adapter struct {
	cli *client.Client
}

func init() {
	adapter.Register("docker", func() (adapter.DatabaseAdapter, error) {
		return New()
	})
}

func New() (*Adapter, error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, err
	}
	return &Adapter{cli: cli}, nil
}

func (a *Adapter) Name() string { return "docker-postgres" }
func (a *Adapter) Class() string {
	return "logical-restore/shared-kernel/self-hosted"
}

func (a *Adapter) CreateEnv(ctx context.Context, spec adapter.EnvSpec) (adapter.EnvHandle, error) {
	if spec.State.ID == "" {
		return adapter.EnvHandle{}, fmt.Errorf("StateRef.LogicalID is required")
	}

	pgPort := network.MustParsePort("5432/tcp")

	hostPortStr := ""
	if spec.Config.Connection.Port != 0 {
		hostPortStr = fmt.Sprintf("%d", spec.Config.Connection.Port)
	}

	resp, err := a.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{
			Image: "postgres:" + spec.Config.DBVersion,
			Env: []string{
				"POSTGRES_PASSWORD=bench",
				"POSTGRES_DB=bench",
			},
			ExposedPorts: network.PortSet{pgPort: struct{}{}},
		},
		HostConfig: &container.HostConfig{
			PortBindings: network.PortMap{
				pgPort: []network.PortBinding{{
					HostIP:   netip.MustParseAddr("127.0.0.1"),
					HostPort: hostPortStr,
				}},
			},
			NanoCPUs: int64(spec.Config.Resources.CPU) * 1_000_000_000,
			// other specs?
		},
	})
	if err != nil {
		return adapter.EnvHandle{}, fmt.Errorf("container create: %w", err)
	}

	if _, err := a.cli.ContainerStart(ctx, resp.ID, client.ContainerStartOptions{}); err != nil {
		_, _ = a.cli.ContainerRemove(ctx, resp.ID, client.ContainerRemoveOptions{Force: true})
		return adapter.EnvHandle{}, fmt.Errorf("container start: %w", err)
	}

	inspect, err := a.cli.ContainerInspect(ctx, resp.ID, client.ContainerInspectOptions{})
	if err != nil {
		return adapter.EnvHandle{}, fmt.Errorf("inspect: %w", err)
	}
	actualPort := inspect.Container.NetworkSettings.Ports[pgPort][0].HostPort
	dsn := fmt.Sprintf("postgres://postgres:bench@127.0.0.1:%s/bench?sslmode=disable", actualPort)

	return adapter.EnvHandle{
		ID:               resp.ID,
		ConnectionString: dsn,
		Class:            "logical-restore/shared-kernel/self-hosted",
		CreatedAt:        time.Now(),
		StateRef:         spec.State,
		AdapterState:     map[string]string{"container_id": resp.ID},
	}, nil
}

func (a *Adapter) DeleteEnv(ctx context.Context, h adapter.EnvHandle) error {
	_, _ = a.cli.ContainerRemove(ctx, h.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	return nil
}

// RestartEnv restarts PostgreSQL in the same container. The writable container
// layer is retained, so database changes survive the process restart.
func (a *Adapter) RestartEnv(ctx context.Context, h adapter.EnvHandle) error {
	if h.ID == "" {
		return fmt.Errorf("Docker restart requires a container ID")
	}
	_, err := a.cli.ContainerRestart(ctx, h.ID, client.ContainerRestartOptions{})
	return err
}

func (a *Adapter) Snapshot(ctx context.Context, h adapter.EnvHandle, id string) (adapter.StateRef, error) {
	dir := "/tmp/envbench"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return adapter.StateRef{}, err
	}
	path := filepath.Join(dir, fmt.Sprintf("snapshot_%s.sql", id))
	cmd := exec.CommandContext(ctx, "pg_dump", "--no-owner", "--no-privileges", h.ConnectionString, "-f", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		return adapter.StateRef{}, fmt.Errorf("pg_dump: %w: %s", err, out)
	}
	return adapter.StateRef{ID: id, Kind: "dump", Locator: path}, nil
}

func (a *Adapter) ReuseDescription(spec adapter.EnvSpec) adapter.ReuseDescription {
	return adapter.ReuseDescription{
		Retained: []string{
			"Docker daemon and the postgres:" + spec.Config.DBVersion + " image (provided the image is already present locally)",
		},
		PerCycle: []string{
			"create a new container and writable container filesystem layer",
			"start a new PostgreSQL server and wait for client readiness",
			"initialize the benchmark database and restore the logical dump when state.kind=dump",
		},
		Caveats: []string{
			"the PostgreSQL process and writable database state are not reused between cycles",
			"the postgres image must already be present locally; this adapter does not pull it, so image download is outside TTR",
			"the cold/warm mode label is not enforced by this adapter",
		},
	}
}
