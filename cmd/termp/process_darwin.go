//go:build darwin

package main

import (
	"bytes"
	"debug/buildinfo"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

type darwinProcessIdentity struct {
	uid       uint32
	path      string
	startSec  int64
	startUsec int32
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := unix.Kill(pid, 0)
	return err == nil || errors.Is(err, unix.EPERM)
}

func processLooksLikeTermp(pid int) bool {
	return processLooksLikeTermpAtPath(pid, "")
}

func processLooksLikeTermpAtPath(pid int, expectedPath string) bool {
	_, err := validatedDarwinIdentity(pid, expectedPath, 0)
	return err == nil
}

// processIsUpgradedDaemon recognizes the recorded daemon after Homebrew deleted
// its binary. The path evidence left then is weak, so the start time must match.
func processIsUpgradedDaemon(pid int, expectedPath string, expectedStartTime uint64) bool {
	_, err := validatedDarwinIdentity(pid, expectedPath, expectedStartTime)
	return err == nil
}

func currentProcessExecutablePath() (string, error) {
	currentPath, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("cannot determine current executable: %w", err)
	}
	currentPath, err = normalizeDarwinExecutablePath(currentPath)
	if err != nil {
		return "", fmt.Errorf("cannot resolve current executable: %w", err)
	}
	return currentPath, nil
}

func processStartTime(pid int) (uint64, error) {
	if pid <= 0 {
		return 0, errors.New("invalid PID")
	}
	kinfo, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return 0, fmt.Errorf("read process start time: %w", err)
	}
	if kinfo.Proc.P_starttime.Sec < 0 || kinfo.Proc.P_starttime.Usec < 0 {
		return 0, errors.New("invalid process start time")
	}
	return uint64(kinfo.Proc.P_starttime.Sec)*1_000_000 + uint64(kinfo.Proc.P_starttime.Usec), nil
}

func signalTermpProcessAtPath(pid int, expectedPath string, expectedStartTime uint64, startTimeKnown bool) error {
	if !startTimeKnown {
		expectedStartTime = 0
	}
	first, err := validatedDarwinIdentity(pid, expectedPath, expectedStartTime)
	if err != nil {
		return err
	}
	second, err := validatedDarwinIdentity(pid, expectedPath, expectedStartTime)
	if err != nil {
		return err
	}
	if !sameDarwinProcess(first, second) {
		return errors.New("process identity changed before signaling")
	}
	// Darwin has no pidfd equivalent, so the signal itself is still by PID.
	// Binding the record's expected start time to this last snapshot (taken
	// immediately before the kill) is the closest available guard against a
	// PID-reuse race changing the target underneath us (issue #560).
	if startTimeKnown && darwinIdentityStartTime(second) != expectedStartTime {
		return errors.New("process start time does not match recorded termp daemon")
	}
	if err := unix.Kill(pid, unix.SIGTERM); err != nil {
		return fmt.Errorf("signal failed: %w", err)
	}
	return nil
}

func darwinIdentityStartTime(identity darwinProcessIdentity) uint64 {
	return uint64(identity.startSec)*1_000_000 + uint64(identity.startUsec)
}

// validatedDarwinIdentity takes 0 for an unknown expectedStartTime. A known one
// is not enforced here; it only admits the weaker evidence left by an upgrade.
func validatedDarwinIdentity(pid int, expectedPath string, expectedStartTime uint64) (darwinProcessIdentity, error) {
	if pid <= 0 {
		return darwinProcessIdentity{}, errors.New("invalid PID")
	}
	kinfo, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return darwinProcessIdentity{}, fmt.Errorf("cannot inspect process: %w", err)
	}
	if expectedPath == "" {
		expectedPath, err = currentProcessExecutablePath()
		if err != nil {
			return darwinProcessIdentity{}, err
		}
	} else {
		expectedPath = filepath.Clean(expectedPath)
	}
	identity := darwinProcessIdentity{
		uid:       kinfo.Eproc.Ucred.Uid,
		startSec:  kinfo.Proc.P_starttime.Sec,
		startUsec: kinfo.Proc.P_starttime.Usec,
	}
	startTimeMatches := expectedStartTime != 0 && darwinIdentityStartTime(identity) == expectedStartTime
	identity.path, err = darwinProcessImage(pid, expectedPath, startTimeMatches)
	if err != nil {
		return darwinProcessIdentity{}, err
	}
	if !darwinIdentityMatches(identity.uid, uint32(os.Geteuid()), identity.path, expectedPath) {
		return darwinProcessIdentity{}, errors.New("process executable or owner does not match recorded termp daemon")
	}
	return identity, nil
}

// darwinProcessImage returns the path to compare with expectedPath. The kernel's
// image path is direct evidence, so a program there that is not termp settles it
// (#726). It has none once the image is deleted, and it follows renames and hard
// links, so any other answer falls back to the path the process was started by.
func darwinProcessImage(pid int, expectedPath string, startTimeMatches bool) (string, error) {
	if path, err := darwinKernelProcessImage(pid); err == nil {
		if path == expectedPath {
			return path, nil
		}
		if isTermp, err := darwinIsTermpBuild(path); !isTermp && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("process is running %q, which is not termp", path)
		}
	}
	procArgs, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return "", fmt.Errorf("cannot determine process image: %w", err)
	}
	startedBy, ok := darwinExecutableFromProcArgs(procArgs)
	if !ok {
		return "", errors.New("cannot parse process image")
	}
	resolved, err := normalizeDarwinExecutablePath(startedBy)
	if err != nil {
		// A package upgrade can unlink the old image while the daemon is still
		// running; the path it was started by then no longer resolves.
		absolute, err := filepath.Abs(startedBy)
		if err != nil {
			return "", fmt.Errorf("cannot resolve process executable: %w", err)
		}
		return absolute, nil
	}
	// Homebrew deletes the recorded binary and points the symlink the daemon was
	// started by at the new version. Accept that only when the start time matches
	// the record, the recorded binary is gone and the symlink now leads to this
	// very executable (#717).
	if _, err := os.Lstat(expectedPath); startTimeMatches && errors.Is(err, os.ErrNotExist) {
		if current, err := currentProcessExecutablePath(); err == nil && resolved == current {
			return expectedPath, nil
		}
	}
	return resolved, nil
}

// darwinIsTermpBuild reports whether the file at path is any version of this
// program, by the package path Go embeds in every binary.
func darwinIsTermpBuild(path string) (bool, error) {
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return false, err
	}
	self, ok := debug.ReadBuildInfo()
	return ok && info.Path == self.Path, nil
}

func normalizeDarwinExecutablePath(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(absolute)
}

func darwinKernelProcessImage(pid int) (string, error) {
	const (
		procInfoCallPIDInfo = 2
		procPIDPathInfo     = 11
		procPIDPathMaxSize  = 4 * 1024
	)
	buffer := make([]byte, procPIDPathMaxSize)
	_, _, errno := syscall.Syscall6(
		//lint:ignore SA1019 x/sys has no libSystem wrapper for proc_pidpath.
		unix.SYS_PROC_INFO,
		procInfoCallPIDInfo,
		uintptr(pid),
		procPIDPathInfo,
		0,
		uintptr(unsafe.Pointer(&buffer[0])),
		uintptr(len(buffer)),
	)
	if errno != 0 {
		return "", errno
	}
	// The raw syscall returns 0, not a length, for this flavor.
	length := bytes.IndexByte(buffer, 0)
	if length <= 0 {
		return "", errors.New("kernel returned an invalid process image")
	}
	return string(buffer[:length]), nil
}

func darwinExecutableFromProcArgs(procArgs []byte) (string, bool) {
	const argcSize = 4
	if len(procArgs) <= argcSize {
		return "", false
	}
	end := bytes.IndexByte(procArgs[argcSize:], 0)
	if end <= 0 {
		return "", false
	}
	return string(procArgs[argcSize : argcSize+end]), true
}

func darwinIdentityMatches(kinfoUID, currentUID uint32, actualPath, currentPath string) bool {
	return kinfoUID == currentUID && actualPath != "" && currentPath != "" &&
		filepath.Clean(actualPath) == filepath.Clean(currentPath)
}

func sameDarwinProcess(left, right darwinProcessIdentity) bool {
	return left.uid == right.uid && left.path == right.path &&
		left.startSec == right.startSec && left.startUsec == right.startUsec
}
