package engine

import (
	"context"
	"fmt"
	"os"
	"os/exec"
)

func execFile(ctx context.Context, dsn, path string) error {
	if _, err := os.Stat(path); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "psql", "--no-psqlrc", "--set", "ON_ERROR_STOP=1", "--file", path, dsn)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("psql restore: %w: %s", err, out)
	}
	return nil
}
