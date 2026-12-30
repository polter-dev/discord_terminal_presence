package presence

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// echoNonce adds the request's nonce to reply, as Discord does on every command response.
func echoNonce(request ipcFrame, reply map[string]any) map[string]any {
	var decoded setActivityPayload
	if err := json.Unmarshal(request.payload, &decoded); err != nil {
		panic(err)
	}
	reply["nonce"] = decoded.Nonce
	return reply
}

// unsolicitedEvent is a DISPATCH frame in the documented shape, which has no nonce.
func unsolicitedEvent() map[string]any {
	return map[string]any{"cmd": "DISPATCH", "evt": "ACTIVITY_JOIN", "data": map[string]any{"secret": "s"}}
}

func invalidActivityReply() map[string]any {
	return map[string]any{"cmd": "SET_ACTIVITY", "evt": "ERROR", "data": map[string]any{"code": 4000, "message": "invalid activity"}}
}

// answerByDetails rejects the activity whose details are "bad" and accepts the rest.
func answerByDetails(request ipcFrame) map[string]any {
	if strings.Contains(string(request.payload), `"details":"bad"`) {
		return echoNonce(request, invalidActivityReply())
	}
	return echoNonce(request, map[string]any{"cmd": "SET_ACTIVITY", "evt": nil, "data": map[string]any{}})
}

// startPeer returns a connection whose far end sends respond's frames for each
// request. Frames are queued, so an unread one never blocks the next request.
func startPeer(t *testing.T, respond func(request ipcFrame, send func(any))) net.Conn {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { clientConn.Close(); serverConn.Close() })
	frames := make(chan any, 256)
	go func() {
		for frame := range frames {
			var err error
			if raw, ok := frame.(rawJSON); ok {
				err = writeRawFrame(serverConn, opcodeFrame, []byte(raw))
			} else {
				err = writeJSONFrame(serverConn, opcodeFrame, frame)
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		defer close(frames)
		for {
			request, err := readFrame(serverConn)
			if err != nil {
				return
			}
			respond(request, func(frame any) { frames <- frame })
		}
	}()
	return clientConn
}

// peerClient is a RichClient whose Login opens a fresh in-memory peer.
type peerClient struct {
	RichClient
	connect func() net.Conn
	mu      sync.Mutex
	logins  int
	results []error
}

func (c *peerClient) Login(string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.logins++
	c.conn = c.connect()
	return nil
}

func (c *peerClient) SetActivity(activity Activity) error {
	err := c.RichClient.SetActivity(activity)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.results = append(c.results, err)
	return err
}

func (c *peerClient) snapshot() (int, []error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.logins, append([]error(nil), c.results...)
}

func runWriter(t *testing.T, client Client, options ...WriterOption) (context.Context, chan *Activity) {
	t.Helper()
	writer, err := NewWriter(client, "app-id", append([]WriterOption{WithMinWriteInterval(0)}, options...)...)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	activities := make(chan *Activity)
	done := make(chan struct{})
	go func() {
		defer close(done)
		writer.RunActivities(ctx, activities)
	}()
	t.Cleanup(func() { cancel(); <-done })
	return ctx, activities
}

// TestSetActivityAttributesErrorToItsOwnRequest is the #836 regression test.
func TestSetActivityAttributesErrorToItsOwnRequest(t *testing.T) {
	client := &RichClient{ioTimeout: time.Second, conn: startPeer(t, func(request ipcFrame, send func(any)) {
		send(unsolicitedEvent())
		send(answerByDetails(request))
	})}

	if err := client.SetActivity(Activity{Details: "bad"}); err == nil || !isPermanentActivityError(err) {
		t.Errorf("SetActivity(bad) error = %v, want its own 4000 rejection", err)
	}
	if err := client.SetActivity(Activity{Details: "good"}); err != nil {
		t.Errorf("SetActivity(good) error = %v (permanent = %t), want nil", err, isPermanentActivityError(err))
	}
	if client.conn == nil {
		t.Error("client dropped a connection whose replies all matched")
	}
}

func TestWriterPublishesThroughUnsolicitedFramesWithoutReconnecting(t *testing.T) {
	client := &peerClient{RichClient: RichClient{ioTimeout: time.Second}, connect: func() net.Conn {
		return startPeer(t, func(request ipcFrame, send func(any)) {
			send(unsolicitedEvent())
			send(answerByDetails(request))
		})
	}}
	var published []error
	ctx, activities := runWriter(t, client, WithPublicationState(func(err error) { published = append(published, err) }))

	for _, details := range []string{"good one", "bad", "good two", "good three", "good four"} {
		sendActivity(t, ctx, activities, &Activity{Details: details})
	}
	sendActivity(t, ctx, activities, nil) // accepted only once the previous publish finished

	logins, results := client.snapshot()
	if len(results) != 5 {
		t.Fatalf("publish results = %v, want 5", results)
	}
	for i, err := range results {
		if isBad := i == 1; isBad != (err != nil) || isBad != isPermanentActivityError(err) {
			t.Errorf("publish %d error = %v, want only the bad activity rejected", i, err)
		}
	}
	if logins != 1 {
		t.Errorf("logins = %d, want 1 (no reconnect)", logins)
	}
	sendActivity(t, ctx, activities, nil) // the first clear has finished, so published is settled
	if len(published) != 2 || !isPermanentActivityError(published[0]) || published[1] != nil {
		t.Errorf("publication states = %v, want one rejection and its recovery", published)
	}
}

func TestSetActivityDropsConnectionWithoutBlamingActivity(t *testing.T) {
	foreignError := invalidActivityReply()
	foreignError["nonce"] = "another-request"
	// Here data.message is an object, not the string an error carries.
	messageEvent := map[string]any{"cmd": "DISPATCH", "evt": "MESSAGE_CREATE", "data": map[string]any{"message": map[string]any{"id": "1"}}}
	repeat := func(frame any, count int) []any {
		frames := make([]any, count)
		for i := range frames {
			frames[i] = frame
		}
		return frames
	}
	tests := []struct {
		name    string
		frames  []any
		wantErr string // empty means the deadline
	}{
		{name: "error for another nonce then silence", frames: []any{foreignError}},
		{name: "error without a nonce then silence", frames: []any{invalidActivityReply()}},
		{name: "event flood", frames: repeat(messageEvent, 100), wantErr: `no SET_ACTIVITY response in 16 frames (last cmd "DISPATCH")`},
		{name: "wrong nonce flood", frames: repeat(foreignError, 100), wantErr: "no SET_ACTIVITY response in 16 frames"},
		{name: "malformed frame after event", frames: []any{unsolicitedEvent(), rawJSON("{")}, wantErr: "decode SET_ACTIVITY response"},
		{name: "oversized frame after event", frames: []any{unsolicitedEvent(), rawJSON(strings.Repeat(" ", maxPayload+1))}, wantErr: "refusing frame"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			timeout := time.Second
			if tt.wantErr == "" {
				timeout = 25 * time.Millisecond
			}
			client := &RichClient{ioTimeout: timeout, conn: startPeer(t, func(_ ipcFrame, send func(any)) {
				for _, frame := range tt.frames {
					send(frame)
				}
			})}
			err := client.SetActivity(Activity{Details: "good"})
			if err == nil || isPermanentActivityError(err) {
				t.Fatalf("error = %v (permanent = %t), want a non-permanent error", err, isPermanentActivityError(err))
			}
			if tt.wantErr == "" && !isTimeoutError(err) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want %q (empty means timeout)", err, tt.wantErr)
			}
			if client.conn != nil {
				t.Fatal("client retained a connection it cannot trust")
			}
		})
	}
}

// TestSetActivityDeadlineCoversSkippedFrames sends each event well within the
// timeout, so a deadline renewed per frame would never fire.
func TestSetActivityDeadlineCoversSkippedFrames(t *testing.T) {
	client := &RichClient{ioTimeout: 100 * time.Millisecond, conn: startPeer(t, func(_ ipcFrame, send func(any)) {
		for range 2 * maxReplyFrames {
			time.Sleep(20 * time.Millisecond)
			send(unsolicitedEvent())
		}
	})}
	if err := client.SetActivity(Activity{Details: "good"}); !isTimeoutError(err) {
		t.Fatalf("error = %v, want the call's one deadline to expire", err)
	}
}

func TestWriterBacksOffWhenPeerAnswersWithWrongNonce(t *testing.T) {
	client := &peerClient{RichClient: RichClient{ioTimeout: 10 * time.Millisecond}, connect: func() net.Conn {
		return startPeer(t, func(_ ipcFrame, send func(any)) {
			reply := invalidActivityReply()
			reply["nonce"] = "another-request"
			send(reply)
		})
	}}
	clock := newFakeWriteClock(time.Date(2026, 7, 4, 13, 0, 0, 0, time.UTC))
	ctx, activities := runWriter(t, client, withWriteClock(clock), WithPublicationState(func(err error) {
		t.Errorf("publication state = %v, want none reported", err)
	}))
	sendActivity(t, ctx, activities, &Activity{Details: "good"})

	want := append(append([]time.Duration(nil), defaultRetryDelays...), 30*time.Second)
	var got []time.Duration
	for attempt := range want {
		clock.waitForTimerCount(t, attempt+1)
		clock.mu.Lock()
		delay := clock.timers[attempt].deadline.Sub(clock.now)
		clock.mu.Unlock()
		got = append(got, delay)
		logins, results := client.snapshot()
		if logins != attempt+1 || len(results) != attempt+1 {
			t.Fatalf("after %d attempts: logins = %d, publishes = %d", attempt+1, logins, len(results))
		}
		var ipcErr *discordIPCError
		if errors.As(results[attempt], &ipcErr) {
			t.Fatalf("attempt %d blamed the activity: %v", attempt+1, ipcErr)
		}
		clock.Advance(delay)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("reconnect delays = %v, want %v", got, want)
	}
}
