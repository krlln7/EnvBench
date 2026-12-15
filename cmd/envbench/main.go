package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"envbench/internal/adapter"

	_ "envbench/internal/adapter/docker"
	_ "envbench/internal/adapter/firecracker"
	_ "envbench/internal/adapter/neon"

	"envbench/internal/engine"
	"envbench/internal/result"
	"envbench/internal/scenario"
	"envbench/internal/version"
)

func main() {
	if err := run(); err != nil {
		log.Printf("envbench: %v", err)
		os.Exit(1)
	}
}

func run() (runErr error) {
	if len(os.Args) < 2 {
		return fmt.Errorf("usage: envbench <scenario.yaml>")
	}

	sc, err := scenario.Load(os.Args[1])
	if err != nil {
		return fmt.Errorf("load scenario: %w", err)
	}

	ad, err := adapter.New(sc.Adapter)
	if err != nil {
		return fmt.Errorf("initialize adapter: %w", err)
	}

	if closer, ok := ad.(interface{ Close() error }); ok {
		defer func() {
			if cleanupErr := closer.Close(); cleanupErr != nil {
				runErr = errors.Join(runErr, fmt.Errorf("adapter cleanup: %w", cleanupErr))
			}
		}()
	}

	signalCtx, stopSignals := signal.NotifyContext(
		context.Background(),
		os.Interrupt,
		syscall.SIGTERM,
	)
	defer stopSignals()

	ctx, cancel := context.WithTimeout(signalCtx, 10*time.Minute)
	defer cancel()

	log.Printf("starting scenario %q with adapter %q", sc.ID, sc.Adapter)
	res, runErr := scenario.Run(ctx, &engine.Engine{Adapter: ad}, sc)
	if runErr != nil {
		if res.ScenarioID == "" {
			res.ScenarioID = sc.ID
		}
		if res.LogicalStateID == "" {
			res.LogicalStateID = sc.State.ID
		}
		if res.StateKind == "" {
			res.StateKind = sc.State.Kind
		}
		if res.Adapter == "" {
			res.Adapter = sc.Adapter
		}
		if res.Verdict == "" || res.Verdict == "admitted" {
			res.Verdict = "execution_failure"
		}
		if res.ExecutionError == "" {
			res.ExecutionError = runErr.Error()
		}
	}

	applyAdapterVersion(&res)
	out, marshalErr := json.MarshalIndent(res, "", "  ")
	if marshalErr != nil {
		if runErr != nil {
			return fmt.Errorf("run scenario: %w (also failed to encode partial result: %v)", runErr, marshalErr)
		}
		return fmt.Errorf("encode result: %w", marshalErr)
	}
	fmt.Println(string(out))

	if runErr != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return fmt.Errorf("scenario interrupted or canceled: %w", runErr)
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("scenario deadline exceeded: %w", runErr)
		}
		return fmt.Errorf("run scenario: %w", runErr)
	}
	return nil
}

func applyAdapterVersion(res *result.Result) {
	res.AdapterVersion = version.AdapterVersion
	for i := range res.Runs {
		applyAdapterVersion(&res.Runs[i])
	}
}
