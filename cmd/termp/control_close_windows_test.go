package main

import (
	"net"
	"testing"
	"time"
)

type stuckListener struct{ net.Listener }

func (stuckListener) Close() error { select {} }

func TestCloseControlListenerGivesUp(t *testing.T) {
	closed := make(chan bool, 1)
	go func() { closed <- closeControlListener(stuckListener{}) }()
	select {
	case ok := <-closed:
		if ok {
			t.Error("closeControlListener() = true for a listener that never closes")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("closeControlListener() did not return")
	}
}
