//go:build !windows

package main

import (
	"os"
	"os/exec"
	"syscall"
)

func detachedExecutable() (string, error) {
	return os.Executable()
}

// startDetachedProcess is a variable so that TestMain can refuse it (#744).
var startDetachedProcess = func(command *exec.Cmd) error {
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return command.Start()
}
