package main

import (
	"context"
	"encoding/json"
	"envbench/internal/adapter"

	// for init()
	_ "envbench/internal/adapter/docker"
	_ "envbench/internal/adapter/firecracker"
	_ "envbench/internal/adapter/neon"

	"envbench/internal/engine"
	"envbench/internal/scenario"
	"fmt"
	"log"
	"os"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: envbench <scenario.yaml>")
	}
	sc, err := scenario.Load(os.Args[1])
	if err != nil {
		log.Fatal(err)
	}

	ad, err := adapter.New(sc.Adapter)
	if err != nil {
		log.Fatalf("adapter: %v", err)
	}

	e := &engine.Engine{Adapter: ad}
	if closer, ok := ad.(interface{ Close() error }); ok {
		defer func() {
			if err := closer.Close(); err != nil {
				log.Printf("adapter cleanup: %v", err)
			}
		}()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute) //move to config?
	defer cancel()

	res, err := scenario.Run(ctx, e, sc)
	if err != nil {
		log.Fatal(err)
	}

	out, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(out))
}
