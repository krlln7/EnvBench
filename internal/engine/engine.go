package engine

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"time"

	"envbench/internal/adapter"
	"envbench/internal/checker"
)

type Engine struct {
	Adapter adapter.DatabaseAdapter
}

func (e *Engine) Create(ctx context.Context, spec adapter.EnvSpec) (adapter.EnvHandle, time.Duration, error) {
	t0 := time.Now()
	h, err := e.Adapter.CreateEnv(ctx, spec)
	if err != nil {
		return adapter.EnvHandle{}, 0, err
	}
	cleanup := func() { _ = e.Adapter.DeleteEnv(context.Background(), h) }

	// db must be reachable before a logical dump can be restored
	if _, err := WaitReady(ctx, h.ConnectionString, spec.Config.Timeout); err != nil {
		cleanup()
		return adapter.EnvHandle{}, 0, err
	}

	prepTime, err := e.SetupState(ctx, h.ConnectionString, spec.State)
	if err != nil {
		cleanup()
		return adapter.EnvHandle{}, 0, fmt.Errorf("prepare state: %w", err)
	}
	h.StateLoadTime = prepTime

	if _, err := WaitReady(ctx, h.ConnectionString, spec.Config.Timeout); err != nil {
		cleanup()
		return adapter.EnvHandle{}, 0, err
	}
	return h, time.Since(t0), nil
}

// returns etalon
func (e *Engine) Reference(ctx context.Context, spec adapter.EnvSpec) (adapter.EnvHandle, error) {
	if provider, ok := e.Adapter.(adapter.ReferenceProvider); ok {
		return provider.Reference(ctx, spec)
	}
	// For self-hosted adapters, allow an independently prepared, immutable
	// reference database. Without it, fall back to a second restore of S.
	if dsn := os.Getenv("ENVBENCH_REFERENCE_DSN"); dsn != "" && os.Getenv("ENVBENCH_REFERENCE_STATE_ID") == spec.State.ID {
		if _, err := WaitReady(ctx, dsn, spec.Config.Timeout); err != nil {
			return adapter.EnvHandle{}, fmt.Errorf("reference database is not ready: %w", err)
		}
		return adapter.EnvHandle{
			ConnectionString: dsn,
			CreatedAt:        time.Now(),
			StateRef:         spec.State,
			AdapterState:     map[string]string{"reference": "true"},
		}, nil
	}
	h, _, err := e.Create(ctx, spec)
	return h, err
}

func (e *Engine) Delete(ctx context.Context, h adapter.EnvHandle) error {
	if h.AdapterState["reference"] == "true" {
		return nil
	}
	cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return e.Adapter.DeleteEnv(cctx, h)
}

func (e *Engine) Check(ctx context.Context, h adapter.EnvHandle, referenceDSN string) (checker.Report, error) {
	return checker.EqEnv(ctx, h.ConnectionString, referenceDSN)
}

func (e *Engine) ExecSQL(ctx context.Context, dsn, sqlText string) error {
	cmd := exec.CommandContext(ctx, "psql", "--no-psqlrc", "--set", "ON_ERROR_STOP=1", "--dbname", dsn, "--command", sqlText)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("psql execute: %w: %s", err, out)
	}
	return nil
}

func (e *Engine) SetupState(ctx context.Context, dsn string, s adapter.StateRef) (time.Duration, error) {
	switch s.Kind {
	case "empty", "neon_branch":
		return 0, nil
	case "dump":
		t0 := time.Now()
		err := execFile(ctx, dsn, s.Locator)
		return time.Since(t0), err
	default:
		return 0, fmt.Errorf("unsupported state kind: %s", s.Kind)
	}
}
