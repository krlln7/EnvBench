package scenario

import (
	"context"
	"fmt"

	"envbench/internal/adapter"
	"envbench/internal/engine"
	"envbench/internal/result"

	"gopkg.in/yaml.v3"
)

type S4Result struct {
	IsolationOK bool
	ReferenceOK bool
	E1Report    string
	E2Report    string
	RefReport   string
}

type s4Params struct {
	MutationSQL string `yaml:"mutation_sql"`
}

func init() {
	Register("s4", runS4)
}

// 1) Create E1, E2
// 2) Check isolation property (equality to etalon)
// 3) Mutate E1
// 4) Check E2 (not changed)
// 5) Clear
func runS4(ctx context.Context, e *engine.Engine, spec adapter.EnvSpec, params yaml.Node) (result.Result, error) {
	var p s4Params
	if err := params.Decode(&p); err != nil {
		return result.Result{}, fmt.Errorf("s4 params: %w", err)
	}
	if p.MutationSQL == "" {
		return result.Result{}, fmt.Errorf("s4: mutation_sql is required")
	}

	res := result.Result{Checks: map[string]string{}}

	eRef, err := e.Reference(ctx, spec)
	if err != nil {
		return res, fmt.Errorf("create ref: %w", err)
	}
	defer e.Delete(ctx, eRef)

	e1, _, err := e.Create(ctx, spec)
	if err != nil {
		return res, fmt.Errorf("create e1: %w", err)
	}
	defer e.Delete(ctx, e1)

	e2, _, err := e.Create(ctx, spec)
	if err != nil {
		return res, fmt.Errorf("create e2: %w", err)
	}
	defer e.Delete(ctx, e2)

	rep1, err := e.Check(ctx, e1, eRef.ConnectionString)
	if err != nil {
		return res, err
	}
	rep2, err := e.Check(ctx, e2, eRef.ConnectionString)
	if err != nil {
		return res, err
	}
	res.Checks["E1_pre"] = rep1.Verdict
	res.Checks["E2_pre"] = rep2.Verdict
	preOK := rep1.Verdict == "equivalent" && rep2.Verdict == "equivalent"

	if err := e.ExecSQL(ctx, e1.ConnectionString, p.MutationSQL); err != nil {
		return res, fmt.Errorf("mutation: %w", err)
	}

	rep2After, err := e.Check(ctx, e2, eRef.ConnectionString)
	if err != nil {
		return res, err
	}
	res.Checks["E2_post"] = rep2After.Verdict

	// check etalon
	rep1After, err := e.Check(ctx, e1, eRef.ConnectionString)
	if err != nil {
		return res, err
	}
	res.Checks["E1_post"] = rep1After.Verdict

	mutationObserved := rep1After.Verdict == "not_equivalent"
	noLeak := rep2After.Verdict == "equivalent"
	res.Checks["mutation_observed"] = fmt.Sprint(mutationObserved)
	res.Checks["no_leak"] = fmt.Sprint(noLeak)
	if preOK && mutationObserved && noLeak {
		res.Verdict = "admitted"
	} else {
		res.Verdict = "correctness_failure"
	}
	return res, nil
}
