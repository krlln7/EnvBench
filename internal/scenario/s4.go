package scenario

import (
	"context"
	"fmt"

	"envbench/internal/adapter"
	"envbench/internal/engine"
	"envbench/internal/metrics"
	"envbench/internal/result"

	"gopkg.in/yaml.v3"
)

type s4Params struct {
	MutationSQL string `yaml:"mutation_sql"`
}

func init() { Register("s4", runS4) }

// S4 checks isolation, persistence across a process restart, and explicit
// restoration of the changed logical schemas from the immutable reference.
func runS4(ctx context.Context, e *engine.Engine, spec adapter.EnvSpec, params yaml.Node) (result.Result, error) {
	var p s4Params
	if err := params.Decode(&p); err != nil {
		return result.Result{}, fmt.Errorf("s4 params: %w", err)
	}
	if p.MutationSQL == "" {
		return result.Result{}, fmt.Errorf("s4: mutation_sql is required")
	}

	res := result.Result{Checks: map[string]string{}, Metrics: map[string]any{}}
	ref, err := e.Reference(ctx, spec)
	if err != nil {
		return res, fmt.Errorf("create reference: %w", err)
	}
	recordReference(res.Checks, ref)
	defer e.Delete(context.Background(), ref)

	e1, ttr1, err := e.Create(ctx, spec)
	if err != nil {
		return res, fmt.Errorf("create e1: %w", err)
	}
	defer func() { _ = e.Delete(context.Background(), e1) }()
	e2, ttr2, err := e.Create(ctx, spec)
	if err != nil {
		return res, fmt.Errorf("create e2: %w", err)
	}
	defer e.Delete(context.Background(), e2)

	res.Metrics["time_to_ready_ms_by_env"] = map[string]int64{"E1": ttr1.Milliseconds(), "E2": ttr2.Milliseconds()}
	res.Metrics["initial_time_to_ready_ms_by_env"] = []int64{ttr1.Milliseconds(), ttr2.Milliseconds()}
	res.Metrics["initial_state_load_time_ms_by_env"] = []int64{e1.StateLoadTime.Milliseconds(), e2.StateLoadTime.Milliseconds()}

	before1, err := e.Check(ctx, e1, ref.ConnectionString)
	if err != nil {
		return res, fmt.Errorf("check e1 before mutation: %w", err)
	}
	before2, err := e.Check(ctx, e2, ref.ConnectionString)
	if err != nil {
		return res, fmt.Errorf("check e2 before mutation: %w", err)
	}
	recordReport(res.Checks, "E1_pre", before1)
	recordReport(res.Checks, "E2_pre", before2)

	if err := e.ExecSQL(ctx, e1.ConnectionString, p.MutationSQL); err != nil {
		return res, fmt.Errorf("mutate e1: %w", err)
	}
	mutated1, err := e.Check(ctx, e1, ref.ConnectionString)
	if err != nil {
		return res, fmt.Errorf("check e1 after mutation: %w", err)
	}
	untouched2, err := e.Check(ctx, e2, ref.ConnectionString)
	if err != nil {
		return res, fmt.Errorf("check e2 after mutation: %w", err)
	}
	recordReport(res.Checks, "E1_mutated", mutated1)
	recordReport(res.Checks, "E2_after_mutation", untouched2)

	res.Metrics["restart_method"] = restartMethod(e.Adapter.Name())
	restartTime, err := e.Restart(ctx, e1, spec)
	res.Metrics[metrics.MetricRestartTime] = restartTime.Milliseconds()
	if err != nil {
		return res, fmt.Errorf("restart e1 without recreating its storage: %w", err)
	}
	afterRestart1, err := e.Check(ctx, e1, ref.ConnectionString)
	if err != nil {
		return res, fmt.Errorf("check e1 after restart: %w", err)
	}
	afterRestart2, err := e.Check(ctx, e2, ref.ConnectionString)
	if err != nil {
		return res, fmt.Errorf("check e2 after e1 restart: %w", err)
	}
	recordReport(res.Checks, "E1_after_restart", afterRestart1)
	recordReport(res.Checks, "E2_after_restart", afterRestart2)

	initialOK := before1.Verdict == "equivalent" && before2.Verdict == "equivalent"
	mutationObserved := mutated1.Verdict == "not_equivalent"
	noLeak := untouched2.Verdict == "equivalent"
	mutationSurvivedRestart := afterRestart1.Verdict == "not_equivalent"
	isolationSurvivedRestart := afterRestart2.Verdict == "equivalent"

	// Restarting the process must not roll back committed writes. Restore the
	// selected logical schemas in-place only after recording that checkpoint.
	restoreTime, err := e.RestoreFromReference(ctx, e1.ConnectionString, ref.ConnectionString, spec.Config.Timeout)
	res.Metrics[metrics.MetricRestoreTime] = restoreTime.Milliseconds()
	if err != nil {
		return res, fmt.Errorf("restore e1 from reference without recreating environment: %w", err)
	}
	afterRestore1, err := e.Check(ctx, e1, ref.ConnectionString)
	if err != nil {
		return res, fmt.Errorf("check e1 after restore: %w", err)
	}
	afterRestore2, err := e.Check(ctx, e2, ref.ConnectionString)
	if err != nil {
		return res, fmt.Errorf("check e2 after e1 restore: %w", err)
	}
	recordReport(res.Checks, "E1_after_restore", afterRestore1)
	recordReport(res.Checks, "E2_after_restore", afterRestore2)
	restored := afterRestore1.Verdict == "equivalent"
	secondStillIsolated := afterRestore2.Verdict == "equivalent"

	res.Checks["initial_equivalence"] = fmt.Sprint(initialOK)
	res.Checks["mutation_observed"] = fmt.Sprint(mutationObserved)
	res.Checks["no_leak"] = fmt.Sprint(noLeak)
	res.Checks["restart_preserved_mutation"] = fmt.Sprint(mutationSurvivedRestart)
	res.Checks["isolation_after_restart"] = fmt.Sprint(isolationSurvivedRestart)
	res.Checks["restore_matches_reference"] = fmt.Sprint(restored)
	res.Checks["isolation_after_restore"] = fmt.Sprint(secondStillIsolated)
	res.Metrics["restart_reference_verdict"] = afterRestart1.Verdict
	res.Metrics["restore_reference_verdict"] = afterRestore1.Verdict
	res.Metrics["restore_method"] = "in_place_logical_schema_restore_from_reference"

	if initialOK && mutationObserved && noLeak && mutationSurvivedRestart && isolationSurvivedRestart && restored && secondStillIsolated {
		res.Verdict = "admitted"
	} else {
		res.Verdict = "correctness_failure"
	}
	return res, nil
}

// restartMethod records the adapter-specific operation used by S4. The
// Firecracker method is deliberately a VMM power-cycle, not a guest OS reboot.
func restartMethod(adapterName string) string {
	switch adapterName {
	case "docker-postgres":
		return "docker_container_restart_sigterm_preserve_writable_layer"
	case "firecracker":
		return "firecracker_vmm_process_restart_same_rootfs_power_cycle"
	case "neon-postgres-branching":
		return "neon_compute_endpoint_restart_same_branch_wait_operations"
	default:
		return "adapter_specific_process_restart_preserving_storage"
	}
}
