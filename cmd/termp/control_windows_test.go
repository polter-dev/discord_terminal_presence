//go:build windows

package main

import (
	"context"
	"os"
	"runtime"
	"testing"
	"time"
)

func TestWindowsControlPipeRoundTripValidatesServerProcess(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	stop, err := startControlServer(ctx, os.Getpid(), func(_ context.Context, request controlRequest) controlResponse {
		return controlResponse{Status: request.Command}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		stop()
	}()

	requestCtx, requestCancel := context.WithTimeout(context.Background(), time.Second)
	defer requestCancel()
	response, err := sendControlRequest(requestCtx, os.Getpid(), controlRequest{Command: "connected"})
	if err != nil {
		t.Fatal(err)
	}
	if response.Status != "connected" {
		t.Fatalf("response = %+v", response)
	}
}

// TestWindowsControlServerStopReturns stops the server while its first accept is being set up, as
// a start that fails does, at a slightly different point each time (#1062). The negative ids give
// pipe names that no process has.
func TestWindowsControlServerStopReturns(t *testing.T) {
	for i := range 5000 {
		ctx, cancel := context.WithCancel(context.Background())
		stop, err := startControlServer(ctx, -1-i, nil)
		if err != nil {
			t.Fatal(err)
		}
		for range i % 50 {
			runtime.Gosched()
		}
		stopped := make(chan struct{})
		go func() {
			stop()
			close(stopped)
		}()
		select {
		case <-stopped:
		case <-time.After(10 * time.Second):
			t.Fatalf("stop %d did not return", i)
		}
		cancel() // only now: stop must return without it
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		left := goroutinesIn("termp.startControlServer")
		if left == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines of startControlServer are left after the last stop", left)
		}
	}
}
