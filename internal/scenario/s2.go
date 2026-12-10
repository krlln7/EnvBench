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
	eRef, err := e.Reference(ctx, spec)
	if err != nil {
		return res, fmt.Errorf("get reference: %w", err)
	}
	recordReference(res.Checks, eRef)
	defer e.Delete(ctx, eRef)

	e1, ttr, err := e.Create(ctx, spec)
	if err != nil {
		return res, fmt.Errorf("create e1: %w", err)
	}
	defer e.Delete(ctx, e1)

	rep1, err := e.Check(ctx, e1, eRef.ConnectionString)
	if err != nil {
		return res, err
	}

	recordReport(res.Checks, "E1", rep1)
	res.Metrics[metrics.MetricTimeToReady] = ttr.Milliseconds()
	res.Metrics[metrics.MetricStateLoadTime] = e1.StateLoadTime.Milliseconds()

	if rep1.Verdict == "equivalent" {
		res.Verdict = "admitted"
	} else {
		res.Verdict = "correctness_failure"
	}
	return res, nil
}
