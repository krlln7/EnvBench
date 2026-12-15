package engine

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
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
	if dsn, envName := externalReferenceDSN(spec.State.ID); dsn != "" {
		if _, err := WaitReady(ctx, dsn, spec.Config.Timeout); err != nil {
			return adapter.EnvHandle{}, fmt.Errorf("external reference database is not ready (%s): %w", envName, err)
		}
		source := strings.TrimSpace(os.Getenv("ENVBENCH_REFERENCE_SOURCE"))
		if source == "" {
			source = "external_dsn"
		}
		state := map[string]string{
			"reference":        "true",
			"reference_source": source,
			"reference_env":    envName,
		}
		referenceID := strings.TrimSpace(os.Getenv("ENVBENCH_REFERENCE_ID_" + referenceStateSuffix(spec.State.ID)))
		if referenceID == "" {
			referenceID = strings.TrimSpace(os.Getenv("ENVBENCH_REFERENCE_ID"))
		}
		if referenceID == "" {
			referenceID = spec.State.ID
		}
		state["reference_id"] = referenceID
		return adapter.EnvHandle{
			ConnectionString: dsn,
			CreatedAt:        time.Now(),
			StateRef:         spec.State,
			AdapterState:     state,
		}, nil
	}

	if provider, ok := e.Adapter.(adapter.ReferenceProvider); ok {
		h, err := provider.Reference(ctx, spec)
		if err != nil {
			return adapter.EnvHandle{}, err
		}
		if h.AdapterState == nil {
			h.AdapterState = map[string]string{}
		}
		h.AdapterState["reference_source"] = "adapter_native"
		return h, nil
	}

	h, _, err := e.Create(ctx, spec)
	if err == nil {
		if h.AdapterState == nil {
			h.AdapterState = map[string]string{}
		}
		h.AdapterState["reference_source"] = "adapter_created_from_state"
	}
	return h, err
}

func referenceStateSuffix(stateID string) string {
	var suffix strings.Builder
	for _, r := range strings.ToUpper(stateID) {
		if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			suffix.WriteRune(r)
		} else {
			suffix.WriteByte('_')
		}
	}
	return suffix.String()
}

func externalReferenceDSN(stateID string) (dsn, envName string) {
	envName = "ENVBENCH_REFERENCE_DSN_" + referenceStateSuffix(stateID)
	if value := strings.TrimSpace(os.Getenv(envName)); value != "" {
		return value, envName
	}
	if value := strings.TrimSpace(os.Getenv("ENVBENCH_REFERENCE_DSN")); value != "" && os.Getenv("ENVBENCH_REFERENCE_STATE_ID") == stateID {
		return value, "ENVBENCH_REFERENCE_DSN"
	}
	return "", ""
}

// Restart restarts the environment process while retaining its current data.
// Readiness is measured through the same client-side connection used by TTR.
func (e *Engine) Restart(ctx context.Context, h adapter.EnvHandle, spec adapter.EnvSpec) (time.Duration, error) {
	restarter, ok := e.Adapter.(adapter.ProcessRestarter)
	if !ok {
		return 0, fmt.Errorf("adapter %q does not support process restart", e.Adapter.Name())
	}
	t0 := time.Now()
	if err := restarter.RestartEnv(ctx, h); err != nil {
		return 0, err
	}
	if err := WaitReadyStable(ctx, h.ConnectionString, spec.Config.Timeout); err != nil {
		return time.Since(t0), fmt.Errorf("wait for stable environment after restart: %w", err)
	}
	return time.Since(t0), nil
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

// RestoreFromReference replaces the selected logical schemas in an existing
// environment with their contents from the immutable reference. It does not
// recreate the container, VM, branch, or PostgreSQL process.
func (e *Engine) RestoreFromReference(ctx context.Context, targetDSN, referenceDSN string, timeout time.Duration) (time.Duration, error) {
	schemas := selectedSchemaNames()
	if len(schemas) == 0 {
		return 0, fmt.Errorf("restore requires ENVBENCH_CHECK_SCHEMAS to name the logical application schemas")
	}
	t0 := time.Now()
	dump, err := os.CreateTemp("", "envbench-reference-*.sql")
	if err != nil {
		return 0, fmt.Errorf("create temporary reference dump: %w", err)
	}
	dumpPath := dump.Name()
	if err := dump.Close(); err != nil {
		_ = os.Remove(dumpPath)
		return 0, err
	}
	defer os.Remove(dumpPath)

	args := []string{"--no-owner", "--no-privileges", "--format=plain", "--file", dumpPath}
	for _, schema := range schemas {
		args = append(args, "--schema", schema)
	}
	args = append(args, referenceDSN)
	if out, err := exec.CommandContext(ctx, "pg_dump", args...).CombinedOutput(); err != nil {
		return time.Since(t0), fmt.Errorf("dump reference state: %w: %s", err, strings.TrimSpace(string(out)))
	}

	drop := make([]string, 0, len(schemas))
	for _, schema := range schemas {
		drop = append(drop, "DROP SCHEMA IF EXISTS "+quoteIdentifier(schema)+" CASCADE;")
	}
	cmd := exec.CommandContext(ctx, "psql", "--no-psqlrc", "--set", "ON_ERROR_STOP=1", "--dbname", targetDSN, "--command", strings.Join(drop, "\n"))
	if out, err := cmd.CombinedOutput(); err != nil {
		return time.Since(t0), fmt.Errorf("clear environment schemas: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if err := execFile(ctx, targetDSN, dumpPath); err != nil {
		return time.Since(t0), fmt.Errorf("restore reference state: %w", err)
	}
	if _, err := WaitReady(ctx, targetDSN, timeout); err != nil {
		return time.Since(t0), fmt.Errorf("wait for environment after restore: %w", err)
	}
	return time.Since(t0), nil
}

func selectedSchemaNames() []string {
	var schemas []string
	seen := map[string]bool{}
	for _, name := range strings.Split(os.Getenv("ENVBENCH_CHECK_SCHEMAS"), ",") {
		name = strings.TrimSpace(name)
		if name != "" && !seen[name] {
			seen[name] = true
			schemas = append(schemas, name)
		}
	}
	return schemas
}

func quoteIdentifier(value string) string {
	return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
}
