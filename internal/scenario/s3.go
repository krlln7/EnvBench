// internal/scenario/s3.go
package scenario

import (
	"context"
	"fmt"
	"sync"
	"time"

	"envbench/internal/adapter"
	"envbench/internal/engine"
	"envbench/internal/metrics"
	"envbench/internal/result"

	"gopkg.in/yaml.v3"
)

type s3Params struct {
	Ns []int `yaml:"ns"`
}

func init() { Register("s3", runS3) }

// 1) Create N envs
// 2) Wait N env creation
// 3) Compare by etalon
func runS3(ctx context.Context, e *engine.Engine, spec adapter.EnvSpec, params yaml.Node) (result.Result, error) {
	var p s3Params
	if err := params.Decode(&p); err != nil {
		return result.Result{}, fmt.Errorf("s3 params: %w", err)
	}
	if len(p.Ns) == 0 {
		p.Ns = []int{1, 4}
	}
	for _, n := range p.Ns {
		if n <= 0 {
			return result.Result{}, fmt.Errorf("s3: N must be positive, got %d", n)
		}
	}

	res := result.Result{Checks: map[string]string{}, Metrics: map[string]any{}}

	eRef, err := e.Reference(ctx, spec)
	if err != nil {
		return res, fmt.Errorf("create ref: %w", err)
	}
	recordReference(res.Checks, eRef)
	defer e.Delete(ctx, eRef)

	ttrByN := map[int]int64{}
	ttrPerCopy := map[int][]int64{}
	allEq := true

	for _, n := range p.Ns {
		if err := ctx.Err(); err != nil {
			return res, err
		}

		t0 := time.Now()
		handles := make([]adapter.EnvHandle, n)
		ttrs := make([]time.Duration, n)
		errs := make([]error, n)

		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				handles[i], ttrs[i], errs[i] = e.Create(ctx, spec)
			}(i)
		}
		wg.Wait()

		var firstErr error
		for i := range errs {
			if errs[i] != nil && firstErr == nil {
				firstErr = errs[i]
			}
		}
		if firstErr != nil {
			for i, h := range handles {
				if errs[i] == nil && h.ID != "" {
					e.Delete(ctx, h)
				}
			}
			return res, fmt.Errorf("create N=%d: %w", n, firstErr)
		}

		ttrByN[n] = time.Since(t0).Nanoseconds()
		perCopy := make([]int64, n)
		for i, ttr := range ttrs {
			perCopy[i] = ttr.Nanoseconds()
		}
		ttrPerCopy[n] = perCopy

		for i, h := range handles {
			rep, err := e.Check(ctx, h, eRef.ConnectionString)
			if err != nil {
				for _, hh := range handles {
					e.Delete(ctx, hh)
				}
				return res, fmt.Errorf("check N=%d E%d: %w", n, i, err)
			}
			recordReport(res.Checks, fmt.Sprintf("N%d_E%d", n, i+1), rep)
			if rep.Verdict != "equivalent" {
				allEq = false
			}
		}

		for _, h := range handles {
			e.Delete(ctx, h)
		}
	}

	res.Metrics[metrics.MetricTTRByN] = ttrByN
	res.Metrics[metrics.MetricTTRPerCopy] = ttrPerCopy
	ttrByNMillis := make(map[int]float64, len(ttrByN))
	ttrPerCopyMillis := make(map[int][]float64, len(ttrPerCopy))
	for n, value := range ttrByN {
		ttrByNMillis[n] = float64(value) / float64(time.Millisecond)
	}
	for n, values := range ttrPerCopy {
		for _, value := range values {
			ttrPerCopyMillis[n] = append(ttrPerCopyMillis[n], float64(value)/float64(time.Millisecond))
		}
	}
	res.Metrics["time_to_ready_ms_by_n"] = ttrByNMillis
	res.Metrics["time_to_ready_ms_per_copy"] = ttrPerCopyMillis

	if ttr1, ok := ttrByN[1]; ok && ttr1 > 0 {
		maxN := p.Ns[0]
		for _, n := range p.Ns {
			if n > maxN {
				maxN = n
			}
		}
		if ttrMax, ok := ttrByN[maxN]; ok {
			res.Metrics[metrics.MetricDegradationRatio] = float64(ttrMax) / float64(ttr1)
		}
	}

	if allEq {
		res.Verdict = "admitted"
	} else {
		res.Verdict = "correctness_failure"
	}
	return res, nil
}
