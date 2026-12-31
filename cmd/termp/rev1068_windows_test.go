package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

var procHandleCount = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetProcessHandleCount")

func rev1068Listeners() int {
	buf := make([]byte, 16<<20)
	return strings.Count(string(buf[:runtime.Stack(buf, true)]), "win32PipeListener")
}

func rev1068Handles() uint32 {
	var n uint32
	_, _, _ = procHandleCount.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&n)))
	return n
}

func rev1068Stop(t *testing.T, i int, stop func()) time.Duration {
	t.Helper()
	began := time.Now()
	done := make(chan struct{})
	go func() { stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("stop %d did not return", i)
	}
	return time.Since(began)
}

// Retried closes must leave no goroutine and no handle behind.
func TestRev1068NothingLeftBehind(t *testing.T) {
	for _, dial := range []bool{false, true} {
		goroutines, handles := runtime.NumGoroutine(), rev1068Handles()
		slow, longest := 0, time.Duration(0)
		for i := range 5000 {
			pid := -200001 - i
			stop, err := startControlServer(context.Background(), pid, nil)
			if err != nil {
				t.Fatal(err)
			}
			dialed := make(chan struct{})
			go func() {
				defer close(dialed)
				if dial {
					if conn, err := winio.DialPipeContext(context.Background(), controlPipeName(pid)); err == nil {
						_ = conn.Close()
					}
				}
			}()
			for range i % 50 {
				runtime.Gosched()
			}
			took := rev1068Stop(t, i, stop)
			<-dialed
			longest = max(longest, took)
			if took >= 40*time.Millisecond {
				slow++
			}
		}
		time.Sleep(time.Second)
		t.Logf("dial=%v: %d of 5000 stops retried, longest %v; goroutines %d -> %d, handles %d -> %d, listener frames %d",
			dial, slow, longest, goroutines, runtime.NumGoroutine(), handles, rev1068Handles(), rev1068Listeners())
		if n := rev1068Listeners(); n != 0 {
			t.Errorf("%d listener frames left", n)
		}
	}
}

// A request in progress at the stop must still get its answer.
func TestRev1068RequestInProgressIsAnswered(t *testing.T) {
	for i := range 200 {
		pid := -300001 - i
		entered := make(chan struct{})
		stop, err := startControlServer(context.Background(), pid, func(context.Context, controlRequest) controlResponse {
			close(entered)
			time.Sleep(120 * time.Millisecond)
			return controlResponse{Status: "done"}
		})
		if err != nil {
			t.Fatal(err)
		}
		answered := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, err := winio.DialPipeContext(ctx, controlPipeName(pid))
			if err == nil {
				_, err = exchangeControlRequest(ctx, conn, controlRequest{Command: "connect"})
			}
			answered <- err
		}()
		select {
		case <-entered:
		case err := <-answered:
			t.Fatalf("request %d: %v", i, err)
		}
		if took := rev1068Stop(t, i, stop); took < 80*time.Millisecond {
			t.Errorf("stop %d returned after %v, before the request ended", i, took)
		}
		if err := <-answered; err != nil {
			t.Errorf("request %d: %v", i, err)
		}
	}
}

// The user's path: start() refused because the PID file cannot be written.
func TestRev1068FailedStartReturns(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(file, "run"))
	began := time.Now()
	n := 0
	for ; n < 3000 && time.Since(began) < 2*time.Minute; n++ {
		done := make(chan error, 1)
		go func() { done <- start([]string{"--foreground"}) }()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("start() succeeded")
			}
			if n == 0 {
				t.Logf("start() = %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("failed start %d did not return", n)
		}
	}
	t.Logf("%d failed starts returned in %v", n, time.Since(began))
}
