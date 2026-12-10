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
	res, err := scenario.Run(ctx, &engine.Engine{Adapter: ad}, sc)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return fmt.Errorf("scenario interrupted or canceled: %w", err)
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("scenario deadline exceeded: %w", err)
		}
		return fmt.Errorf("run scenario: %w", err)
	}

	applyAdapterVersion(&res)
	out, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return fmt.Errorf("encode result: %w", err)
	}
	fmt.Println(string(out))
	return nil
}

func applyAdapterVersion(res *result.Result) {
	res.AdapterVersion = version.AdapterVersion
	for i := range res.Runs {
		applyAdapterVersion(&res.Runs[i])
	}
}
