//go:build !windows

package service

import (
	"context"
	"os/exec"
)

func serviceCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	return ExecCommand(ctx, name, args...)
}
