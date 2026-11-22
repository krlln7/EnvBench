package scenario

import (
	"context"
	"envbench/internal/adapter"
	"envbench/internal/engine"
	"envbench/internal/metrics"
	"envbench/internal/result"
	"fmt"

	"gopkg.in/yaml.v3"
)

func init() {
	Register("s2", runS2)
}

// 1) Create E1
// 2) Check isolation property (equality to etalon)
// 3) Clear
func runS2(ctx context.Context, e *engine.Engine, spec adapter.EnvSpec, params yaml.Node) (result.Result, error) {
	res := result.Result{Checks: map[string]string{}, Metrics: map[string]any{}}
	eRef, _, err := e.Create(ctx, spec)
	if err != nil {
		return res, fmt.Errorf("create ref: %w", err)
	}
	defer e.Delete(ctx, eRef)

	_, err = e.SetupState(ctx, eRef.ConnectionString, spec.State)
	if err != nil {
		return res, err
	}

	e1, ttr, err := e.Create(ctx, spec)
	if err != nil {
		return res, fmt.Errorf("create e1: %w", err)
	}
	defer e.Delete(ctx, e1)

	prepCosts, err := e.SetupState(ctx, e1.ConnectionString, spec.State)
	if err != nil {
		return res, err
	}

	rep1, err := e.Check(ctx, e1, eRef.ConnectionString)
	if err != nil {
		return res, err
	}

	res.Checks["E1"] = rep1.Verdict
	res.Metrics[metrics.MetricTimeToReady] = ttr
	res.Metrics[metrics.MetricPreparationCost] = prepCosts

	if rep1.Verdict == "equivalent" {
		res.Verdict = "admitted"
	} else {
		res.Verdict = "correctness_failure"
	}
	return res, nil
}
