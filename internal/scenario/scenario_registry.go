package scenario

import (
	"context"
	"fmt"
	"sort"

	"envbench/internal/adapter"
	"envbench/internal/engine"
	"envbench/internal/result"

	"gopkg.in/yaml.v3"
)

type RunnerFunc func(ctx context.Context, e *engine.Engine, spec adapter.EnvSpec, params yaml.Node) (result.Result, error)

var registry = map[string]RunnerFunc{}

func Register(kind string, fn RunnerFunc) {
	if _, ok := registry[kind]; ok {
		panic("scenario already registered: " + kind)
	}
	registry[kind] = fn
}

func Run(ctx context.Context, e *engine.Engine, sc Scenario) (result.Result, error) {
	fn, ok := registry[sc.Run.Kind]
	if !ok {
		return result.Result{}, fmt.Errorf("unknown scenario kind %q (registered: %v)", sc.Run.Kind, Names())
	}
	repeat := sc.Repeat
	if repeat < 1 {
		repeat = 1
	}
	if repeat == 1 {
		res, err := fn(ctx, e, sc.ToEnvSpec(), sc.Run.Params)
		res.ScenarioID = sc.ID
		res.LogicalStateID = sc.State.ID
		res.StateKind = sc.State.Kind
		res.Adapter = sc.Adapter
		if err != nil {
			res.Verdict = "execution_failure"
			res.ExecutionError = err.Error()
			return res, err
		}
		return res, nil
	}

	out := result.Result{ScenarioID: sc.ID, LogicalStateID: sc.State.ID, StateKind: sc.State.Kind, Adapter: sc.Adapter, Verdict: "admitted"}
	for i := 1; i <= repeat; i++ {
		if err := ctx.Err(); err != nil {
			out.Verdict = "execution_failure"
			out.ExecutionError = err.Error()
			return out, err
		}
		run, err := fn(ctx, e, sc.ToEnvSpec(), sc.Run.Params)
		run.ScenarioID = sc.ID
		run.LogicalStateID = sc.State.ID
		run.StateKind = sc.State.Kind
		run.Adapter = sc.Adapter
		run.RepeatIndex = i
		if err != nil {
			run.Verdict = "execution_failure"
			run.ExecutionError = err.Error()
			out.Runs = append(out.Runs, run)
			out.Verdict = "execution_failure"
			out.ExecutionError = fmt.Sprintf("repeat %d/%d: %v", i, repeat, err)
			return out, fmt.Errorf("repeat %d/%d: %w", i, repeat, err)
		}
		out.Runs = append(out.Runs, run)
		if run.Verdict != "admitted" {
			out.Verdict = run.Verdict
		}
	}
	return out, nil
}

func Names() []string {
	out := make([]string, 0, len(registry))
	for k := range registry {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
