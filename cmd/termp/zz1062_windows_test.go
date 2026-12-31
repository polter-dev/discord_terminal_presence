package main

import (
	"context"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
)

// Throwaway measurement for #1062.
func TestZZ1062Listener(t *testing.T) {
	for _, dial := range []bool{false, true} {
		for _, spread := range []int{1, 10, 50, 200, 1000} {
			hangs, healed, blocked := 0, 0, 0
			errs := map[string]int{}
			const n = 5000
			i := 0
			for ; i < n && hangs < 25; i++ {
				name := fmt.Sprintf(`\\.\pipe\termp-test-1062-%v-%d-%d`, dial, spread, i)
				l, err := winio.ListenPipe(name, nil)
				if err != nil {
					t.Fatal(err)
				}
				accepted := make(chan error, 1)
				go func() {
					for {
						c, err := l.Accept()
						if err != nil {
							accepted <- err
							return
						}
						c.Close()
					}
				}()
				if dial {
					limit := time.Second
					if c, err := winio.DialPipe(name, &limit); err == nil {
						c.Close()
					}
				}
				for range i % spread {
					runtime.Gosched()
				}
				closed := make(chan struct{})
				go func() { l.Close(); close(closed) }()
				select {
				case <-closed:
					continue
				case <-time.After(time.Second):
				}
				hangs++
				select {
				case err := <-accepted:
					errs[fmt.Sprintf("%v (%#v)", err, err)]++
				default:
					blocked++
				}
				go l.Close()
				select {
				case <-closed:
					healed++
				case <-time.After(5 * time.Second):
				}
			}
			t.Logf("dial=%v spread=%d: %d hangs in %d closes; accept blocked %d, returned %v; healed by a second Close %d", dial, spread, hangs, i, blocked, errs, healed)
		}
	}
}

func TestZZ1062Server(t *testing.T) {
	for _, dial := range []bool{false, true} {
		slow, hangs, i := 0, 0, 0
		var longest time.Duration
		for ; i < 5000 && hangs < 25; i++ {
			pid := -100000 - i
			if dial {
				pid -= 100000
			}
			stop, err := startControlServer(context.Background(), pid, func(context.Context, controlRequest) controlResponse { return controlResponse{} })
			if err != nil {
				t.Fatal(err)
			}
			if dial {
				limit := time.Second
				if c, err := winio.DialPipe(controlPipeName(pid), &limit); err == nil {
					c.Close()
				}
			}
			for range i % 50 {
				runtime.Gosched()
			}
			began := time.Now()
			stopped := make(chan struct{})
			go func() { stop(); close(stopped) }()
			select {
			case <-stopped:
			case <-time.After(3 * time.Second):
				hangs++
			}
			took := time.Since(began)
			longest = max(longest, took)
			if took >= 40*time.Millisecond {
				slow++
			}
		}
		t.Logf("server dial=%v: %d hangs, %d stops of 40ms or more, longest %v, in %d stops", dial, hangs, slow, longest, i)
	}
}
