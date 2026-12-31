//go:build windows

package service

import (
	"context"
	"os/exec"
	"slices"
	"syscall"
	"time"

	"github.com/shirou/gopsutil/v4/process"
	"golang.org/x/sys/windows"
)

// serviceCommand is ExecCommand, except that a task's XML is asked for in UTF-8: schtasks
// prints it in its console's code page, where other letters are lost (#1063).
func serviceCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	if name == "schtasks" && slices.Contains(args, "/Query") && slices.Contains(args, "/XML") {
		return utf8Command(ctx, name, args...)
	}
	return ExecCommand(ctx, name, args...)
}

// utf8Command runs a System32 program on a hidden console of its own that is switched to
// UTF-8 first, so the user's console keeps its code page. The exit status is the program's.
// cmd reads the arguments, so they must hold none of its special characters.
func utf8Command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := ExecCommand(ctx, "cmd", append([]string{"/d", "/c", "chcp", "65001", ">nul", "&", name}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	// cmd looks for a program in its folder first, and complains in the output about a network folder.
	cmd.Dir, _ = windows.GetSystemDirectory()
	built := time.Now().UnixMilli()
	cmd.Cancel = func() error {
		err := cmd.Process.Kill()
		// The program outlives cmd and holds the output open. An older process is not
		// cmd's: its parent only had the same id.
		children, _ := (&process.Process{Pid: int32(cmd.Process.Pid)}).Children()
		for _, child := range children {
			if created, createdErr := child.CreateTime(); createdErr == nil && created >= built {
				_ = child.Kill()
			}
		}
		return err
	}
	return cmd
}
