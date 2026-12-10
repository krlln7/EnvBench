// internal/scenario/s5.go
package scenario

import (
	"context"
	"fmt"
	"os"
	"time"

	"envbench/internal/adapter"
	"envbench/internal/engine"
	"envbench/internal/metrics"
	"envbench/internal/result"

	"gopkg.in/yaml.v3"
)

type s5Params struct {
	Migrations []string `yaml:"migrations"`
}

func init() { Register("s5", runS5) }

// 1) Create E
// 2) Do migration M
// 3) Snapshot S
// K) Repeate k times
func runS5(ctx context.Context, e *engine.Engine, spec adapter.EnvSpec, params yaml.Node) (result.Result, error) {
	var p s5Params
	if err := params.Decode(&p); err != nil {
		return result.Result{}, fmt.Errorf("s5 params: %w", err)
	}
	if len(p.Migrations) == 0 {
		return result.Result{}, fmt.Errorf("s5: at least one migration required")
	}

	snapper, ok := e.Adapter.(adapter.Snapshotable)
	if !ok {
		return result.Result{}, fmt.Errorf("s5: adapter %q does not implement Snapshotable", e.Adapter.Name())
	}

	res := result.Result{Checks: map[string]string{}, Metrics: map[string]any{}}

	currentState := spec.State
	ttrs := make([]int64, 0, len(p.Migrations))
	prepCosts := make([]int64, 0, len(p.Migrations))
	// Neon snapshots are references to branch timelines. Keep their parent
	// branches alive until all child branches have been deleted.
	var retained []adapter.EnvHandle
	defer func() {
		for i := len(retained) - 1; i >= 0; i-- {
			_ = e.Delete(ctx, retained[i])
		}
	}()

	for i, migFile := range p.Migrations {
		if err := ctx.Err(); err != nil {
			return res, err
		}

		specI := spec
		specI.State = currentState

		eI, ttr, err := e.Create(ctx, specI)
		if err != nil {
			return res, fmt.Errorf("step %d create: %w", i+1, err)
		}

		stepRef, err := e.Reference(ctx, specI)
		if err != nil {
			_ = e.Delete(ctx, eI)
			return res, fmt.Errorf("step %d reference: %w", i+1, err)
		}
		stepCheck, err := e.Check(ctx, eI, stepRef.ConnectionString)
		_ = e.Delete(ctx, stepRef)
		if err != nil {
			_ = e.Delete(ctx, eI)
			return res, fmt.Errorf("step %d correctness check: %w", i+1, err)
		}
		if i == 0 {
			recordReference(res.Checks, stepRef)
		}
		res.Checks[fmt.Sprintf("step_%d_reference_source", i+1)] = stepRef.AdapterState["reference_source"]
		res.Checks[fmt.Sprintf("step_%d_reference_id", i+1)] = stepRef.AdapterState["reference_id"]
		recordReport(res.Checks, fmt.Sprintf("step_%d_source_state", i+1), stepCheck)
		if stepCheck.Verdict != "equivalent" {
			_ = e.Delete(ctx, eI)
			res.Verdict = "correctness_failure"
			return res, nil
		}

		migSQL, err := os.ReadFile(migFile)
		if err != nil {
			e.Delete(ctx, eI)
			return res, fmt.Errorf("step %d read migration: %w", i+1, err)
		}
		if err := e.ExecSQL(ctx, eI.ConnectionString, string(migSQL)); err != nil {
			e.Delete(ctx, eI)
			return res, fmt.Errorf("step %d apply migration: %w", i+1, err)
		}

		snapT0 := time.Now()
		newState, err := snapper.Snapshot(ctx, eI, fmt.Sprintf("s5_step_%d", i+1))
		if err != nil {
			e.Delete(ctx, eI)
			return res, fmt.Errorf("step %d snapshot: %w", i+1, err)
		}
		prepCosts = append(prepCosts, time.Since(snapT0).Nanoseconds())

		if newState.Kind == "neon_branch" {
			retained = append(retained, eI)
		} else {
			if err := e.Delete(ctx, eI); err != nil {
				return res, fmt.Errorf("step %d delete: %w", i+1, err)
			}
		}
		ttrs = append(ttrs, ttr.Nanoseconds())
		res.Checks[fmt.Sprintf("step_%d", i+1)] = "created"
		currentState = newState
	}

	res.Metrics[metrics.MetricTTRs] = ttrs
	res.Metrics[metrics.MetricPreparationCostList] = prepCosts
	res.Metrics["time_to_ready_ms_by_step"] = nanosToMillis(ttrs)
	res.Metrics["preparation_cost_ms_by_step"] = nanosToMillis(prepCosts)
	if len(ttrs) >= 2 && ttrs[0] > 0 {
		res.Metrics[metrics.MetricDegradationRatio] = float64(ttrs[len(ttrs)-1]) / float64(ttrs[0])
	}

	res.Verdict = "admitted"
	return res, nil
}
