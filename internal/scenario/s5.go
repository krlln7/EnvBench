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

	eRef, _, err := e.Create(ctx, spec)
	if err != nil {
		return res, fmt.Errorf("create ref: %w", err)
	}
	defer e.Delete(ctx, eRef)

	currentState := spec.State
	ttrs := make([]int64, 0, len(p.Migrations))
	prepCosts := make([]int64, 0, len(p.Migrations))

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

		e.Delete(ctx, eI)
		ttrs = append(ttrs, ttr.Nanoseconds())
		res.Checks[fmt.Sprintf("step_%d", i+1)] = "created"
		currentState = newState
	}

	res.Metrics[metrics.MetricTTRs] = ttrs
	res.Metrics[metrics.MetricPreparationCostList] = prepCosts
	if len(ttrs) >= 2 && ttrs[0] > 0 {
		res.Metrics[metrics.MetricDegradationRatio] = float64(ttrs[len(ttrs)-1]) / float64(ttrs[0])
	}

	res.Verdict = "admitted"
	return res, nil
}
