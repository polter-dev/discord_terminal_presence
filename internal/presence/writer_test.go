package presence

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/detector"
	"github.com/polter-dev/discord_terminal_presence/internal/registry"
)

func TestWriterNoneDetectionClearsPresence(t *testing.T) {
	client := newFakeClient(nil)
	writer, err := NewWriter(client, "app-id", WithRetryDelays(0))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	detections := make(chan detector.Detection, 2)
	done := make(chan struct{})
	go func() {
		defer close(done)
		writer.Run(ctx, detections)
	}()

	detections <- activeDetection(time.Now())
	client.waitForSet(t, 1)
	detections <- detector.Detection{None: true}
	client.waitForLogout(t, 1)

	cancel()
	<-done
}

func TestWriterRoutesTextOmissionsThroughDebugf(t *testing.T) {
	client := newFakeClient(nil)
	options := DefaultDisplayOptions()
	options.DetailsFormat = "x"
	diagnostics := make(chan string, 1)
	writer, err := NewWriter(client, "app-id",
		WithDisplayOptions(options),
		WithDebugf(func(format string, args ...any) {
			message := fmt.Sprintf(format, args...)
			if strings.Contains(message, "omitting details") {
				diagnostics <- message
			}
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	detections := make(chan detector.Detection, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		writer.Run(ctx, detections)
	}()

	detections <- activeDetection(time.Now())
	select {
	case got := <-diagnostics:
		want := "presence: omitting details: rendered value contains 1 character; minimum is 2"
		if got != want {
			t.Fatalf("debug diagnostic = %q, want %q", got, want)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for omission diagnostic")
	}

	cancel()
	<-done
}

func TestWriterReconnectsAndReappliesActivity(t *testing.T) {
	client := newFakeClient([]error{errors.New("discord unavailable"), nil})
	writer, err := NewWriter(client, "", WithRetryDelays(0))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	detections := make(chan detector.Detection, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		writer.Run(ctx, detections)
	}()

	startedAt := time.Date(2026, 7, 4, 13, 0, 0, 0, time.UTC)
	detections <- activeDetection(startedAt)
	client.waitForSet(t, 1)

	if got := client.loginCount(); got < 2 {
		t.Fatalf("login count = %d, want at least 2", got)
	}
	if got := client.loginAppIDs(); len(got) != 2 || got[0] != DefaultAppID || got[1] != DefaultAppID {
		t.Fatalf("login app IDs = %#v, want two placeholder logins", got)
	}
	activities := client.activities()
	if len(activities) != 1 {
		t.Fatalf("set activities len = %d, want 1", len(activities))
	}
	if activities[0].Details != "Working on something" {
		t.Fatalf("details = %q, want Claude activity", activities[0].Details)
	}
	if activities[0].StartTimestamp == nil || !activities[0].StartTimestamp.Equal(startedAt) {
		t.Fatalf("start timestamp = %v, want %v", activities[0].StartTimestamp, startedAt)
	}

	cancel()
	<-done
}

func TestWriterPermanentRejectionWaitsForChangedActivity(t *testing.T) {
	client := newFakeClient(nil)
	client.setSetErrors(&discordIPCError{code: 4000, message: "validation failed"}, nil)
	clock := newFakeWriteClock(time.Date(2026, 7, 4, 13, 0, 0, 0, time.UTC))
	writer, err := NewWriter(client, "app-id",
		WithRetryDelays(0),
		WithMinWriteInterval(0),
		withReapplyInterval(time.Second),
		withWriteClock(clock),
	)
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

	rejected := &Activity{Details: "rejected"}
	sendActivity(t, ctx, activities, rejected)
	client.waitForSet(t, 1)

	sendActivity(t, ctx, activities, &Activity{Details: "rejected"})
	alreadyConnected, err := writer.Reconnect(context.Background(), false)
	if err != nil || !alreadyConnected {
		t.Fatalf("Reconnect() = %t, %v; want healthy existing connection", alreadyConnected, err)
	}
	if got := len(client.activities()); got != 1 {
		t.Fatalf("unchanged rejected payload attempts = %d, want 1", got)
	}
	if got := client.loginCount(); got != 1 {
		t.Fatalf("login count after permanent rejection = %d, want 1", got)
	}

	sendActivity(t, ctx, activities, &Activity{Details: "changed"})
	client.waitForSet(t, 2)
	if got := client.activities()[1].Details; got != "changed" {
		t.Fatalf("new payload details = %q, want changed", got)
	}

	cancel()
	<-done
}

func TestWriterReconnectRequestIsOwnedByRunLoop(t *testing.T) {
	client := newFakeClient(nil)
	writer, err := NewWriter(client, "app-id", WithMinWriteInterval(0))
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

	already, err := writer.Reconnect(context.Background(), false)
	if err != nil || already {
		t.Fatalf("first reconnect = %t, %v; want false, nil", already, err)
	}
	already, err = writer.Reconnect(context.Background(), false)
	if err != nil || !already {
		t.Fatalf("second reconnect = %t, %v; want true, nil", already, err)
	}
	already, err = writer.Reconnect(context.Background(), true)
	if err != nil || already {
		t.Fatalf("forced reconnect = %t, %v; want false, nil", already, err)
	}
	if got := client.loginCount(); got != 2 {
		t.Fatalf("login count = %d, want 2", got)
	}
	client.waitForLogout(t, 1)

	cancel()
	<-done
}

func TestWriterReconnectRequestSurfacesLoginFailure(t *testing.T) {
	loginErr := errors.New("Discord unavailable")
	client := newFakeClient([]error{loginErr})
	writer, err := NewWriter(client, "app-id", WithRetryDelays(time.Hour))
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

	if _, err := writer.Reconnect(context.Background(), false); !errors.Is(err, loginErr) {
		t.Fatalf("reconnect error = %v, want %v", err, loginErr)
	}
	cancel()
	<-done
}

func TestWriterConnectionStateHookTracksTransitions(t *testing.T) {
	client := newFakeClient([]error{errors.New("discord unavailable"), nil})
	client.setSetErrors(errors.New("socket reset"), nil)
	clock := newFakeWriteClock(time.Date(2026, 7, 4, 13, 0, 0, 0, time.UTC))
	var statesMu sync.Mutex
	var states []bool
	writer, err := NewWriter(client, "app-id",
		WithRetryDelays(0),
		WithMinWriteInterval(0),
		withReapplyInterval(0),
		withWriteClock(clock),
		WithConnectionState(func(connected bool) {
			statesMu.Lock()
			defer statesMu.Unlock()
			states = append(states, connected)
		}),
	)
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

	sendActivity(t, ctx, activities, &Activity{Details: "first"})
	clock.waitForTimerCount(t, 1)
	assertConnectionStates(t, &statesMu, &states, []bool{})

	clock.Advance(0)
	client.waitForLogout(t, 1)
	assertConnectionStates(t, &statesMu, &states, []bool{true, false})

	clock.waitForTimerCount(t, 2) // the writer arms the retry only after Logout and the hook
	clock.Advance(0)
	client.waitForSet(t, 2)
	assertConnectionStates(t, &statesMu, &states, []bool{true, false, true})

	sendActivity(t, ctx, activities, nil)
	client.waitForLogout(t, 2)
	assertConnectionStates(t, &statesMu, &states, []bool{true, false, true, false})

	cancel()
	<-done
}

func assertConnectionStates(t *testing.T, mu *sync.Mutex, got *[]bool, want []bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	var copied []bool
	for {
		mu.Lock()
		copied = make([]bool, len(*got))
		copy(copied, *got)
		mu.Unlock()

		if len(copied) >= len(want) {
			if !reflect.DeepEqual(copied, want) {
				t.Fatalf("connection states = %#v, want %#v", copied, want)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for connection states = %#v, want %#v", copied, want)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestWriterPublicationStateHookReportsRejectionAndChangedActivityClearsIt(t *testing.T) {
	client := newFakeClient(nil)
	client.setSetErrors(&discordIPCError{code: 4000, message: "validation failed"}, nil)
	clock := newFakeWriteClock(time.Date(2026, 7, 4, 13, 0, 0, 0, time.UTC))
	var mu sync.Mutex
	var results []error
	writer, err := NewWriter(client, "app-id",
		WithRetryDelays(0),
		WithMinWriteInterval(0),
		withReapplyInterval(time.Second),
		withWriteClock(clock),
		WithPublicationState(func(pubErr error) {
			mu.Lock()
			defer mu.Unlock()
			results = append(results, pubErr)
		}),
	)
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

	// Connection health (WithConnectionState) stays healthy across a
	// permanent per-payload rejection — status must be able to tell that
	// apart from whether the activity was actually published (issue #404).
	sendActivity(t, ctx, activities, &Activity{Details: "rejected"})
	client.waitForSet(t, 1)
	waitForPublicationResults(t, &mu, &results, 1)
	mu.Lock()
	if results[0] == nil {
		mu.Unlock()
		t.Fatal("publication hook did not report the permanent rejection")
	}
	mu.Unlock()

	// A later successful publish (a changed activity) is what clears a
	// reported rejection — never merely the passage of time.
	sendActivity(t, ctx, activities, &Activity{Details: "changed"})
	client.waitForSet(t, 2)
	waitForPublicationResults(t, &mu, &results, 2)
	mu.Lock()
	if results[1] != nil {
		t.Fatalf("publication hook left rejection reported after a successful publish: %v", results[1])
	}
	mu.Unlock()

	cancel()
	<-done
}

func TestWriterPublicationStateHookClearsOnPresenceCleared(t *testing.T) {
	client := newFakeClient(nil)
	client.setSetErrors(&discordIPCError{code: 4000, message: "validation failed"}, nil)
	clock := newFakeWriteClock(time.Date(2026, 7, 4, 13, 0, 0, 0, time.UTC))
	var mu sync.Mutex
	var results []error
	writer, err := NewWriter(client, "app-id",
		WithRetryDelays(0),
		WithMinWriteInterval(0),
		withReapplyInterval(time.Second),
		withWriteClock(clock),
		WithPublicationState(func(pubErr error) {
			mu.Lock()
			defer mu.Unlock()
			results = append(results, pubErr)
		}),
	)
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

	sendActivity(t, ctx, activities, &Activity{Details: "rejected"})
	client.waitForSet(t, 1)
	waitForPublicationResults(t, &mu, &results, 1)

	// Clearing presence entirely (detector reports "none") leaves nothing to
	// reject; the rejection record must clear here too, not just on a later
	// successful publish with new content.
	sendActivity(t, ctx, activities, nil)
	client.waitForLogout(t, 1)
	waitForPublicationResults(t, &mu, &results, 2)
	mu.Lock()
	if results[1] != nil {
		t.Fatalf("publication hook left rejection reported after presence was cleared: %v", results[1])
	}
	mu.Unlock()

	cancel()
	<-done
}

func TestWriterPublicationStateHookIgnoresRepeatedSuccessfulReapply(t *testing.T) {
	client := newFakeClient(nil)
	clock := newFakeWriteClock(time.Date(2026, 7, 4, 13, 0, 0, 0, time.UTC))
	var mu sync.Mutex
	var results []error
	writer, err := NewWriter(client, "app-id",
		WithRetryDelays(0),
		WithMinWriteInterval(0),
		withReapplyInterval(15*time.Second),
		withWriteClock(clock),
		WithPublicationState(func(pubErr error) {
			mu.Lock()
			defer mu.Unlock()
			results = append(results, pubErr)
		}),
	)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	activities := make(chan *Activity)
	done := make(chan struct{})
	go func() {
		defer close(done)
		writer.RunActivities(ctx, activities)
	}()

	sendActivity(t, ctx, activities, &Activity{Details: "steady"})
	client.waitForSet(t, 1)
	clock.waitForTimerCount(t, 1) // reapply scheduled

	// Two more successful writes via the periodic reapply timer, with no
	// rejection ever recorded. A caller persisting every publicationState
	// call to disk (as cmd/termp does) would otherwise write on every one
	// of these ticks for no reason: nothing about "is the last publish
	// rejected" ever changed.
	clock.Advance(15 * time.Second)
	client.waitForSet(t, 2)
	clock.waitForTimerCount(t, 2) // next reapply scheduled
	clock.Advance(15 * time.Second)
	client.waitForSet(t, 3)

	mu.Lock()
	if len(results) != 0 {
		t.Fatalf("publication hook fired %d times across 3 successful writes with no rejection ever recorded: %v", len(results), results)
	}
	mu.Unlock()

	cancel()
	<-done
}

func waitForPublicationResults(t *testing.T, mu *sync.Mutex, got *[]error, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := len(*got)
		mu.Unlock()
		if n >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d publication results, got %d", want, n)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestWriterReappliesActivityAfterRemoteClose(t *testing.T) {
	client := newFakeClient(nil)
	clock := newFakeWriteClock(time.Date(2026, 7, 4, 13, 0, 0, 0, time.UTC))
	writer, err := NewWriter(client, "app-id",
		WithRetryDelays(0),
		WithMinWriteInterval(0),
		withWriteClock(clock),
	)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	activities := make(chan *Activity)
	done := make(chan struct{})
	go func() {
		defer close(done)
		writer.RunActivities(ctx, activities)
	}()

	sendActivity(t, ctx, activities, &Activity{Details: "unchanged"})
	client.waitForSet(t, 1)
	clock.waitForTimerCount(t, 1)

	client.simulateRemoteClose()
	clock.Advance(defaultReapplyInterval)
	client.waitForSet(t, 2)
	client.waitForLogout(t, 1)
	clock.waitForTimerCount(t, 2)

	clock.Advance(0)
	client.waitForSet(t, 3)
	if got := client.loginCount(); got != 2 {
		t.Fatalf("login count after remote close = %d, want 2", got)
	}
	if got := client.activities()[2].Details; got != "unchanged" {
		t.Fatalf("reapplied details = %q, want unchanged", got)
	}

	cancel()
	<-done
}

func TestWriterThrottlesAndCoalescesActivityUpdates(t *testing.T) {
	client := newFakeClient(nil)
	clock := newFakeWriteClock(time.Date(2026, 7, 4, 13, 0, 0, 0, time.UTC))
	writer, err := NewWriter(client, "app-id",
		WithRetryDelays(0),
		WithMinWriteInterval(15*time.Second),
		withReapplyInterval(0),
		withWriteClock(clock),
	)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	activities := make(chan *Activity)
	done := make(chan struct{})
	go func() {
		defer close(done)
		writer.RunActivities(ctx, activities)
	}()

	sendActivity(t, ctx, activities, &Activity{Details: "first"})
	client.waitForSet(t, 1)
	sendActivity(t, ctx, activities, &Activity{Details: "second"})
	clock.waitForTimerCount(t, 1)
	sendActivity(t, ctx, activities, &Activity{Details: "third"})
	clock.waitForTimerCount(t, 2)

	if got := len(client.activities()); got != 1 {
		t.Fatalf("set count before interval = %d, want 1", got)
	}

	clock.Advance(15 * time.Second)
	client.waitForSet(t, 2)
	sets := client.activities()
	if sets[1].Details != "third" {
		t.Fatalf("coalesced details = %q, want third", sets[1].Details)
	}

	cancel()
	<-done
}

func TestWriterHeartbeatFailureDefersPendingWriteUntilRetry(t *testing.T) {
	client := newFakeClient(nil)
	clock := newFakeWriteClock(time.Date(2026, 7, 4, 13, 0, 0, 0, time.UTC))
	writer, err := NewWriter(client, "app-id",
		WithRetryDelays(5*time.Second),
		WithMinWriteInterval(15*time.Second),
		withReapplyInterval(15*time.Second),
		withWriteClock(clock),
	)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	activities := make(chan *Activity)
	done := make(chan struct{})
	go func() {
		defer close(done)
		writer.RunActivities(ctx, activities)
	}()

	sendActivity(t, ctx, activities, &Activity{Details: "first"})
	client.waitForSet(t, 1)
	clock.waitForTimerCount(t, 1) // reapply at t=15s

	client.setSetErrors(errors.New("heartbeat failed"), nil)
	sendActivity(t, ctx, activities, &Activity{Details: "pending"})
	clock.waitForTimerCount(t, 2) // throttled write also at t=15s

	clock.AdvanceTimer(t, 0, 15*time.Second)
	client.waitForSet(t, 2)
	client.waitForLogout(t, 1)
	clock.waitForTimerCount(t, 3) // retry at t=20s

	if !clock.timerStopped(t, 1) {
		t.Fatal("due throttled-write timer remains active after heartbeat failure")
	}
	clock.Advance(5*time.Second - time.Nanosecond)
	if got := client.loginCount(); got != 1 {
		t.Fatalf("login count before retry = %d, want 1", got)
	}
	if got := len(client.activities()); got != 2 {
		t.Fatalf("set attempts before retry = %d, want 2", got)
	}

	clock.Advance(time.Nanosecond)
	client.waitForSet(t, 3)
	if got := client.loginCount(); got != 2 {
		t.Fatalf("login count after retry = %d, want 2", got)
	}
	if got := client.activities()[2].Details; got != "pending" {
		t.Fatalf("activity after retry = %q, want pending", got)
	}

	cancel()
	<-done
}

func TestWriterClearsPromptlyWhileUpdateIsThrottled(t *testing.T) {
	client := newFakeClient(nil)
	clock := newFakeWriteClock(time.Date(2026, 7, 4, 13, 0, 0, 0, time.UTC))
	writer, err := NewWriter(client, "app-id",
		WithRetryDelays(0),
		WithMinWriteInterval(15*time.Second),
		withReapplyInterval(0),
		withWriteClock(clock),
	)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	activities := make(chan *Activity)
	done := make(chan struct{})
	go func() {
		defer close(done)
		writer.RunActivities(ctx, activities)
	}()

	sendActivity(t, ctx, activities, &Activity{Details: "first"})
	client.waitForSet(t, 1)
	sendActivity(t, ctx, activities, &Activity{Details: "pending"})
	clock.waitForTimerCount(t, 1)
	sendActivity(t, ctx, activities, nil)
	client.waitForLogout(t, 1)

	clock.Advance(15 * time.Second)
	if got := len(client.activities()); got != 1 {
		t.Fatalf("set count after clear = %d, want 1", got)
	}

	cancel()
	<-done
}

func TestWriterRunActivitiesReconnectsCoalescesClearsAndShutsDown(t *testing.T) {
	client := newFakeClient([]error{errors.New("discord unavailable"), nil, nil})
	client.setSetErrors(errors.New("socket reset"), nil, nil)
	clock := newFakeWriteClock(time.Date(2026, 7, 4, 13, 0, 0, 0, time.UTC))
	writer, err := NewWriter(client, "app-id",
		WithRetryDelays(0),
		WithMinWriteInterval(15*time.Second),
		withReapplyInterval(0),
		withWriteClock(clock),
	)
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

	sendActivity(t, ctx, activities, &Activity{Details: "first"})
	clock.waitForTimerCount(t, 1)
	if got := client.loginCount(); got != 1 {
		t.Fatalf("login count after first attempt = %d, want 1", got)
	}

	clock.Advance(0)
	clock.waitForTimerCount(t, 2)
	if got := len(client.activities()); got != 1 {
		t.Fatalf("set attempts after reconnect = %d, want 1", got)
	}

	clock.Advance(0)
	client.waitForSet(t, 2)
	if got := client.loginCount(); got != 3 {
		t.Fatalf("login count after set failure reconnect = %d, want 3", got)
	}
	if got := client.activities()[1].Details; got != "first" {
		t.Fatalf("reapplied details = %q, want first", got)
	}

	sendActivity(t, ctx, activities, &Activity{Details: "second"})
	clock.waitForTimerCount(t, 3)
	sendActivity(t, ctx, activities, &Activity{Details: "third"})
	clock.waitForTimerCount(t, 4)
	if got := len(client.activities()); got != 2 {
		t.Fatalf("set attempts before throttle interval = %d, want 2", got)
	}

	clock.Advance(15 * time.Second)
	client.waitForSet(t, 3)
	if got := client.activities()[2].Details; got != "third" {
		t.Fatalf("coalesced details = %q, want third", got)
	}

	sendActivity(t, ctx, activities, nil)
	client.waitForLogout(t, 1)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("writer did not shut down after context cancellation")
	}
}

// slowClient holds the calls named by slow open until the test releases them.
type slowClient struct {
	*fakeClient
	slow    string
	entered chan struct{}
	release chan struct{}
}

func (c *slowClient) hold(call string) {
	if call == c.slow {
		c.entered <- struct{}{}
		<-c.release
	}
}

func (c *slowClient) Login(appID string) error {
	c.hold("login")
	return c.fakeClient.Login(appID)
}

func (c *slowClient) SetActivity(activity Activity) error {
	c.hold("set")
	return c.fakeClient.SetActivity(activity)
}

// runSlowClient hands the writer "old", sends newer while the slow call is open
// and releases it. It returns the details sent to Discord and the log, once the
// writer has handled everything. With stop, the writer is stopped after newer.
func runSlowClient(t *testing.T, client *slowClient, reconnect, stop bool, newer []*Activity) (sent []string, logged string) {
	t.Helper()
	client.entered, client.release = make(chan struct{}), make(chan struct{})
	var log strings.Builder // written by the writer goroutine, read after it ends
	writer, err := NewWriter(client, "app-id",
		WithRetryDelays(time.Hour),
		withReapplyInterval(0),
		WithMinWriteInterval(0),
		WithDebugf(func(format string, args ...any) { fmt.Fprintf(&log, format+"\n", args...) }),
	)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	activities := make(chan *Activity)
	done := make(chan struct{})
	go func() {
		defer close(done)
		writer.RunActivities(ctx, activities)
	}()

	hold := client.slow
	if reconnect {
		client.slow = ""
	}
	sendActivity(t, ctx, activities, &Activity{Details: "old"})
	if reconnect {
		// The first request returns once "old" is out; the second one is slow.
		if _, err := writer.Reconnect(ctx, false); err != nil {
			t.Fatal(err)
		}
		client.slow = hold
		go func() { _, _ = writer.Reconnect(ctx, true) }()
	}
	<-client.entered

	taken := make(chan struct{})
	go func() {
		defer close(taken)
		for _, activity := range newer {
			activities <- activity
		}
	}()
	select {
	case <-taken:
	case <-time.After(time.Second):
		// This writer receives nothing during the call. The change is waiting.
	}
	if stop {
		cancel()
	}
	client.slow = ""
	close(client.release)
	<-taken
	if !stop {
		// Answered only when the writer is idle again.
		_, _ = writer.Reconnect(ctx, false)
	}
	cancel()
	<-done
	for _, activity := range client.activities() {
		sent = append(sent, activity.Details)
	}
	return sent, log.String()
}

// TestWriterSendsNewestStateAfterSlowConnect: what arrives while the writer
// connects replaces the update it was connecting for (#975).
func TestWriterSendsNewestStateAfterSlowConnect(t *testing.T) {
	hidden, last := &Activity{Details: "hidden"}, &Activity{Details: "last"}
	for _, reconnect := range []bool{false, true} {
		for _, tc := range []struct {
			name  string
			newer []*Activity
			stop  bool
			want  []string
		}{
			{name: "nothing new", want: []string{"old"}},
			{name: "cleared", newer: []*Activity{nil}},
			{name: "replaced", newer: []*Activity{hidden}, want: []string{"hidden"}},
			{name: "replaced twice", newer: []*Activity{hidden, last}, want: []string{"last"}},
			{name: "replaced then cleared", newer: []*Activity{hidden, nil}},
			{name: "cleared then replaced", newer: []*Activity{nil, last}, want: []string{"last"}},
			{name: "stopped", stop: true},
		} {
			t.Run(fmt.Sprintf("%s/reconnect=%t", tc.name, reconnect), func(t *testing.T) {
				client := &slowClient{fakeClient: newFakeClient(nil), slow: "login"}
				want := tc.want
				if reconnect {
					want = append([]string{"old"}, want...) // sent before the slow call
				}
				sent, logged := runSlowClient(t, client, reconnect, tc.stop, tc.newer)
				if !reflect.DeepEqual(sent, want) {
					t.Errorf("sent %q, want %q; log:\n%s", sent, want, logged)
				}
				if got := strings.Count(logged, "presence push:"); got != len(want) {
					t.Errorf("%d pushes logged, want %d:\n%s", got, len(want), logged)
				}
				cleared := 0
				for _, activity := range tc.newer {
					if activity == nil {
						cleared = 1
					}
				}
				if got := strings.Count(logged, "presence clear"); got != cleared {
					t.Errorf("%d clears logged, want %d:\n%s", got, cleared, logged)
				}
			})
		}
	}
}

// secondNowClock runs second when the writer reads the clock again, which it does
// between taking an activity and applying it, and lets the write interval pass.
type secondNowClock struct {
	*fakeWriteClock
	reads  int
	second func()
}

func (c *secondNowClock) Now() time.Time {
	if c.reads++; c.reads == 2 {
		c.second()
		c.Advance(time.Hour)
	}
	return c.fakeWriteClock.Now()
}

// TestWriterSendsNewestStateOnOpenConnection: with no connect to wait for, the
// check just before the write still sees a clear or a stop, also by channel
// close (#975).
func TestWriterSendsNewestStateOnOpenConnection(t *testing.T) {
	for name, change := range map[string]func(chan *Activity, context.CancelFunc){
		"cleared":   func(activities chan *Activity, _ context.CancelFunc) { activities <- nil },
		"cancelled": func(_ chan *Activity, cancel context.CancelFunc) { cancel() },
		"closed":    func(activities chan *Activity, _ context.CancelFunc) { close(activities) },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			activities := make(chan *Activity, 1)
			client := newFakeClient(nil)
			changed := make(chan struct{})
			clock := &secondNowClock{fakeWriteClock: newFakeWriteClock(time.Now()), second: func() {
				change(activities, cancel)
				close(changed)
			}}
			writer, err := NewWriter(client, "app-id", withWriteClock(clock), withReapplyInterval(0))
			if err != nil {
				t.Fatal(err)
			}
			done, idle := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(done)
				writer.RunActivities(ctx, activities)
			}()
			sendActivity(t, ctx, activities, &Activity{Details: "old"})
			client.waitForSet(t, 1)
			sendActivity(t, ctx, activities, &Activity{Details: "hidden"})
			<-changed
			go func() {
				defer close(idle)
				_, _ = writer.Reconnect(ctx, false) // answered when the writer is idle
			}()
			select {
			case <-done:
			case <-idle:
			}
			cancel()
			<-done
			if sent := client.activities(); len(sent) != 1 || sent[0].Details != "old" {
				t.Errorf("sent %+v, want only old", sent)
			}
		})
	}
}

// TestWriterShown: when Discord refuses an activity for good it still shows the
// one before, and after a disconnect it shows nothing (#981).
func TestWriterShown(t *testing.T) {
	client := newFakeClient(nil)
	client.setSetErrors(nil, &discordIPCError{code: 4000, message: "refused"})
	var mu sync.Mutex
	var results []error
	writer, err := NewWriter(client, "app-id", WithMinWriteInterval(0), withReapplyInterval(0),
		WithPublicationState(func(err error) {
			mu.Lock()
			defer mu.Unlock()
			results = append(results, err)
		}))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	activities := make(chan *Activity)
	go writer.RunActivities(ctx, activities)

	old := &Activity{Details: "old"}
	sendActivity(t, ctx, activities, old)
	client.waitForSet(t, 1)
	sendActivity(t, ctx, activities, &Activity{Details: "refused"})
	waitForPublicationResults(t, &mu, &results, 1) // reported after the refused call
	if got := writer.Shown(); got != old {
		t.Errorf("after a refused write Shown() = %+v, want the activity before it", got)
	}
	sendActivity(t, ctx, activities, nil)
	waitForPublicationResults(t, &mu, &results, 2) // reported after the disconnect
	if got := writer.Shown(); got != nil {
		t.Errorf("after the disconnect Shown() = %+v, want nil", got)
	}
}

// TestWriterLogsNothingAboutSupersededWrite: a payload that already left cannot
// be recalled, but its late log line would name what the user has hidden (#975).
func TestWriterLogsNothingAboutSupersededWrite(t *testing.T) {
	for _, failure := range []error{nil, errors.New("old refused"), &discordIPCError{code: 4000, message: "old refused"}} {
		for _, newer := range []*Activity{nil, {Details: "hidden"}} {
			t.Run(fmt.Sprintf("error=%v/cleared=%t", failure, newer == nil), func(t *testing.T) {
				client := &slowClient{fakeClient: newFakeClient(nil), slow: "set"}
				client.setSetErrors(failure)
				sent, logged := runSlowClient(t, client, false, false, []*Activity{newer})
				if len(sent) == 0 || sent[0] != "old" {
					t.Fatalf("precondition: sent %q, want old first", sent)
				}
				if strings.Contains(logged, "old") {
					t.Errorf("the log names the superseded activity:\n%s", logged)
				}
				if cleared := strings.Contains(logged, "presence clear"); cleared != (newer == nil) {
					t.Errorf("cleared = %t, want %t:\n%s", cleared, newer == nil, logged)
				}
			})
		}
	}
}

func sendActivity(t *testing.T, ctx context.Context, ch chan<- *Activity, activity *Activity) {
	t.Helper()
	select {
	case ch <- activity:
	case <-ctx.Done():
		t.Fatal("context ended while sending activity")
	case <-time.After(time.Second):
		t.Fatal("timed out sending activity")
	}
}

func activeDetection(startedAt time.Time) detector.Detection {
	return detector.Detection{
		Tool: registry.Tool{
			ID:          "claude-code",
			DisplayName: "Claude Code",
			ImageKey:    "claude-code",
		},
		Cwd:       "/tmp/project",
		StartedAt: startedAt,
	}
}

type fakeWriteClock struct {
	mu      sync.Mutex
	now     time.Time
	timers  []*fakeWriteTimer
	changed chan struct{}
}

func newFakeWriteClock(now time.Time) *fakeWriteClock {
	return &fakeWriteClock{
		now:     now,
		changed: make(chan struct{}),
	}
}

func (f *fakeWriteClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeWriteClock) NewTimer(delay time.Duration) writeTimer {
	f.mu.Lock()
	defer f.mu.Unlock()
	timer := &fakeWriteTimer{
		deadline: f.now.Add(delay),
		ch:       make(chan time.Time, 1),
	}
	f.timers = append(f.timers, timer)
	f.notifyLocked()
	return timer
}

func (f *fakeWriteClock) Advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	now := f.now
	timers := append([]*fakeWriteTimer(nil), f.timers...)
	f.mu.Unlock()

	for _, timer := range timers {
		timer.fire(now)
	}
}

func (f *fakeWriteClock) AdvanceTimer(t *testing.T, index int, d time.Duration) {
	t.Helper()
	f.mu.Lock()
	f.now = f.now.Add(d)
	now := f.now
	if index < 0 || index >= len(f.timers) {
		f.mu.Unlock()
		t.Fatalf("timer index %d out of range [0, %d)", index, len(f.timers))
	}
	timer := f.timers[index]
	f.mu.Unlock()
	timer.fire(now)
}

func (f *fakeWriteClock) timerStopped(t *testing.T, index int) bool {
	t.Helper()
	f.mu.Lock()
	if index < 0 || index >= len(f.timers) {
		f.mu.Unlock()
		t.Fatalf("timer index %d out of range [0, %d)", index, len(f.timers))
	}
	timer := f.timers[index]
	f.mu.Unlock()

	timer.mu.Lock()
	defer timer.mu.Unlock()
	return timer.stopped
}

func (f *fakeWriteClock) waitForTimerCount(t *testing.T, count int) {
	t.Helper()
	f.waitFor(t, func() bool {
		return len(f.timers) >= count
	})
}

func (f *fakeWriteClock) waitFor(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.After(time.Second)
	for {
		f.mu.Lock()
		if ready() {
			f.mu.Unlock()
			return
		}
		ch := f.changed
		f.mu.Unlock()

		select {
		case <-ch:
		case <-deadline:
			t.Fatal("timed out waiting for fake clock")
		}
	}
}

func (f *fakeWriteClock) notifyLocked() {
	close(f.changed)
	f.changed = make(chan struct{})
}

type fakeWriteTimer struct {
	mu       sync.Mutex
	deadline time.Time
	stopped  bool
	fired    bool
	ch       chan time.Time
}

func (f *fakeWriteTimer) C() <-chan time.Time {
	return f.ch
}

func (f *fakeWriteTimer) Stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = true
}

func (f *fakeWriteTimer) fire(now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopped || f.fired || now.Before(f.deadline) {
		return
	}
	f.fired = true
	f.ch <- now
}

type fakeClient struct {
	mu sync.Mutex

	loginErrs []error
	appIDs    []string
	setErrs   []error

	setActivities []Activity
	logoutCalls   int

	setChanged    chan struct{}
	logoutChanged chan struct{}
}

func newFakeClient(loginErrs []error) *fakeClient {
	return &fakeClient{
		loginErrs:     append([]error(nil), loginErrs...),
		setChanged:    make(chan struct{}),
		logoutChanged: make(chan struct{}),
	}
}

func (f *fakeClient) setSetErrors(errs ...error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setErrs = append([]error(nil), errs...)
}

func (f *fakeClient) simulateRemoteClose() {
	f.setSetErrors(errors.New("remote IPC connection closed"))
}

func (f *fakeClient) Login(appID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.appIDs = append(f.appIDs, appID)
	if len(f.loginErrs) == 0 {
		return nil
	}
	err := f.loginErrs[0]
	f.loginErrs = f.loginErrs[1:]
	return err
}

func (f *fakeClient) SetActivity(activity Activity) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.setActivities = append(f.setActivities, activity)
	close(f.setChanged)
	f.setChanged = make(chan struct{})
	if len(f.setErrs) == 0 {
		return nil
	}
	err := f.setErrs[0]
	f.setErrs = f.setErrs[1:]
	if err != nil {
		return err
	}
	return nil
}

func (f *fakeClient) Logout() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.logoutCalls++
	close(f.logoutChanged)
	f.logoutChanged = make(chan struct{})
	return nil
}

func (f *fakeClient) waitForSet(t *testing.T, want int) {
	t.Helper()
	f.waitFor(t, func() bool {
		return len(f.setActivities) >= want
	}, func() <-chan struct{} {
		return f.setChanged
	})
}

func (f *fakeClient) waitForLogout(t *testing.T, want int) {
	t.Helper()
	f.waitFor(t, func() bool {
		return f.logoutCalls >= want
	}, func() <-chan struct{} {
		return f.logoutChanged
	})
}

func (f *fakeClient) waitFor(t *testing.T, ready func() bool, changed func() <-chan struct{}) {
	t.Helper()
	deadline := time.After(time.Second)
	for {
		f.mu.Lock()
		if ready() {
			f.mu.Unlock()
			return
		}
		ch := changed()
		f.mu.Unlock()

		select {
		case <-ch:
		case <-deadline:
			t.Fatal("timed out waiting for fake client call")
		}
	}
}

func (f *fakeClient) loginCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.appIDs)
}

func (f *fakeClient) loginAppIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.appIDs...)
}

func (f *fakeClient) activities() []Activity {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Activity(nil), f.setActivities...)
}
