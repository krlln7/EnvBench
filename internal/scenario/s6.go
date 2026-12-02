// internal/scenario/s6.go
package scenario

import (
	"context"
	"fmt"
	"math"
	"time"

	"envbench/internal/adapter"
	"envbench/internal/engine"
	"envbench/internal/metrics"
	"envbench/internal/result"

	"gopkg.in/yaml.v3"
)

type s6Params struct {
	K int `yaml:"k"`
}

func init() { Register("s6", runS6) }

// 1) Create E
// 2) Compare with etalon
// 3) Delete E
// K) Repeat K times
func runS6(ctx context.Context, e *engine.Engine, spec adapter.EnvSpec, params yaml.Node) (result.Result, error) {
	var p s6Params
	if err := params.Decode(&p); err != nil {
		return result.Result{}, fmt.Errorf("s6 params: %w", err)
	}
	if p.K <= 0 {
		p.K = 5
	}

	res := result.Result{Checks: map[string]string{}, Metrics: map[string]any{}}

	eRef, err := e.Reference(ctx, spec)
	if err != nil {
		return res, fmt.Errorf("create ref: %w", err)
	}
	defer e.Delete(ctx, eRef)

	ttrs := make([]int64, 0, p.K)
	recTimes := make([]int64, 0, p.K)
	allEq := true

	for i := 0; i < p.K; i++ {
		if err := ctx.Err(); err != nil {
			return res, err
		}

		e1, ttr, err := e.Create(ctx, spec)
		if err != nil {
			return res, fmt.Errorf("cycle %d create: %w", i, err)
		}

		rep, err := e.Check(ctx, e1, eRef.ConnectionString)
		if err != nil {
			e.Delete(ctx, e1)
			return res, fmt.Errorf("cycle %d check: %w", i, err)
		}
		res.Checks[fmt.Sprintf("cycle_%d", i)] = rep.Verdict
		if rep.Verdict != "equivalent" {
			allEq = false
		}

		delT0 := time.Now()
		if err := e.Delete(ctx, e1); err != nil {
			return res, fmt.Errorf("cycle %d delete: %w", i, err)
		}
		recTimes = append(recTimes, time.Since(delT0).Nanoseconds())
		ttrs = append(ttrs, ttr.Nanoseconds())
	}

	res.Metrics[metrics.MetricTTRs] = ttrs
	res.Metrics[metrics.MetricReclamationTimes] = recTimes
	if len(ttrs) >= 2 && ttrs[0] > 0 {
		res.Metrics[metrics.MetricReuseCost] = float64(ttrs[len(ttrs)-1]) / float64(ttrs[0])
	}
	res.Metrics[metrics.MetricStddevTTR] = stddev(ttrs)

	if allEq {
		res.Verdict = "admitted"
	} else {
		res.Verdict = "correctness_failure"
	}
	return res, nil
}

// to utils
func stddev(xs []int64) float64 {
	if len(xs) < 2 {
		return 0
	}
	var sum float64
	for _, x := range xs {
		sum += float64(x)
	}
	mean := sum / float64(len(xs))
	var sq float64
	for _, x := range xs {
		d := float64(x) - mean
		sq += d * d
	}
	return math.Sqrt(sq / float64(len(xs)-1))
}
