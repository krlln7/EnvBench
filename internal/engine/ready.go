package engine

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

func WaitReady(ctx context.Context, dsn string, timeout time.Duration) (time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error

	for {
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return time.Time{}, fmt.Errorf("ready timeout: %w; last probe: %v", ctx.Err(), lastErr)
			}
			return time.Time{}, fmt.Errorf("ready timeout: %w", ctx.Err())
		case <-ticker.C:
			if err := probeReady(ctx, dsn); err != nil {
				lastErr = err
				continue
			}
			return time.Now(), nil
		}
	}
}

// WaitReadyStable requires three consecutive successful client connections.
// It is used after a process restart, when PostgreSQL may still be recovering
// or a managed provider may report endpoint activation before SQL is stable.
func WaitReadyStable(ctx context.Context, dsn string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	successes := 0
	var lastErr error

	for {
		if err := probeReady(ctx, dsn); err != nil {
			successes = 0
			lastErr = err
		} else {
			successes++
			if successes >= 3 {
				return nil
			}
		}

		select {
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("stable readiness timeout: %w; last probe: %v", ctx.Err(), lastErr)
			}
			return fmt.Errorf("stable readiness timeout: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func probeReady(ctx context.Context, dsn string) error {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.Background()) }()

	var one int
	if err := conn.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		return err
	}
	if one != 1 {
		return fmt.Errorf("readiness probe returned %d, want 1", one)
	}
	return nil
}
