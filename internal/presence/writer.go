package presence

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"time"

	"github.com/polter-dev/discord_terminal_presence/internal/detector"
)

var defaultRetryDelays = []time.Duration{
	time.Second,
	2 * time.Second,
	5 * time.Second,
	10 * time.Second,
	30 * time.Second,
}

const (
	defaultMinWriteInterval = 15 * time.Second
	defaultReapplyInterval  = 15 * time.Second
)

// Writer consumes activities and owns all Discord IPC client calls.
type Writer struct {
	client Client
	appID  string

	reconnects chan reconnectRequest
	shown      atomic.Pointer[Activity]

	options          DisplayOptions
	retryDelay       retryDelay
	minWriteInterval time.Duration
	reapplyInterval  time.Duration
	clock            writeClock
	debugf           func(string, ...any)
	debug            bool // debugf was set by WithDebugf
	connectionState  func(bool)
	publicationState func(error)
}

type reconnectRequest struct {
	ctx    context.Context
	force  bool
	result chan reconnectResult
}

type reconnectResult struct {
	alreadyConnected bool
	err              error
}

// WriterOption configures a Writer.
type WriterOption func(*Writer)

// WithDisplayOptions replaces the default display/privacy options used by Run.
func WithDisplayOptions(options DisplayOptions) WriterOption {
	return func(writer *Writer) {
		writer.options = options
	}
}

// WithRetryDelays replaces the reconnect backoff sequence.
func WithRetryDelays(delays ...time.Duration) WriterOption {
	return func(writer *Writer) {
		writer.retryDelay = newRetryDelay(delays)
	}
}

// WithMinWriteInterval replaces the minimum interval between SetActivity calls.
func WithMinWriteInterval(interval time.Duration) WriterOption {
	return func(writer *Writer) {
		writer.minWriteInterval = interval
	}
}

// WithDebugf enables optional diagnostic logging for connection and write state.
func WithDebugf(debugf func(string, ...any)) WriterOption {
	return func(writer *Writer) {
		if debugf != nil {
			writer.debugf = debugf
			writer.debug = true
		}
	}
}

// WithConnectionState registers a hook for Discord IPC connection transitions.
func WithConnectionState(connectionState func(bool)) WriterOption {
	return func(writer *Writer) {
		if connectionState != nil {
			writer.connectionState = connectionState
		}
	}
}

// WithPublicationState registers a hook for whether the current activity is
// permanently rejected, reported separately from connection health
// (WithConnectionState). It fires with the rejection error whenever Discord
// permanently rejects a payload (for example classic IPC code 4000), and
// with a nil error the moment that rejection clears — either because a
// later publish succeeds or because presence is cleared (nothing left to
// reject). It only fires on that rejected/not-rejected transition, never on
// every successful write (which would otherwise include every periodic
// reapply), so a caller persisting this to disk is not writing on every tick.
func WithPublicationState(publicationState func(error)) WriterOption {
	return func(writer *Writer) {
		if publicationState != nil {
			writer.publicationState = publicationState
		}
	}
}

func withWriteClock(clock writeClock) WriterOption {
	return func(writer *Writer) {
		if clock != nil {
			writer.clock = clock
		}
	}
}

func withReapplyInterval(interval time.Duration) WriterOption {
	return func(writer *Writer) {
		writer.reapplyInterval = interval
	}
}

// NewWriter creates a presence writer. An empty appID uses DefaultAppID.
func NewWriter(client Client, appID string, options ...WriterOption) (*Writer, error) {
	if client == nil {
		return nil, errors.New("presence: client is required")
	}
	if appID == "" {
		appID = DefaultAppID
	}

	writer := &Writer{
		client:           client,
		appID:            appID,
		reconnects:       make(chan reconnectRequest),
		options:          DefaultDisplayOptions(),
		retryDelay:       newRetryDelay(defaultRetryDelays),
		minWriteInterval: defaultMinWriteInterval,
		reapplyInterval:  defaultReapplyInterval,
		clock:            realWriteClock{},
		debugf:           func(string, ...any) {},
		connectionState:  func(bool) {},
		publicationState: func(error) {},
	}
	for _, option := range options {
		option(writer)
	}
	return writer, nil
}

// Shown returns the activity Discord shows or is being sent, exactly as it was
// handed to RunActivities, or nil. It can be older than the last one handed over.
func (w *Writer) Shown() *Activity {
	return w.shown.Load()
}

// Reconnect asks the writer goroutine that owns the Discord client to establish
// a connection immediately. It returns true without reconnecting when the
// client is already connected unless force is set.
func (w *Writer) Reconnect(ctx context.Context, force bool) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	result := make(chan reconnectResult, 1)
	request := reconnectRequest{ctx: ctx, force: force, result: result}
	select {
	case w.reconnects <- request:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	select {
	case outcome := <-result:
		return outcome.alreadyConnected, outcome.err
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// Run consumes detector events until ctx is cancelled or detections is closed,
// mapping each detection to an activity via the writer's DisplayOptions. For
// config-driven per-tool options (per-tool toggles, directory allowlist, button
// overrides), build activities yourself and use RunActivities instead.
func (w *Writer) Run(ctx context.Context, detections <-chan detector.Detection) {
	activities := make(chan *Activity)
	go func() {
		defer close(activities)
		for {
			select {
			case detection, ok := <-detections:
				if !ok {
					return
				}
				var next *Activity
				if activity, active, omissions := ActivityFromDetectionWithOmissions(detection, w.options); active {
					for _, omission := range omissions {
						w.debugf("%s", omission.Message())
					}
					next = &activity
				}
				select {
				case activities <- next:
				case <-ctx.Done():
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	w.RunActivities(ctx, activities)
}

// RunActivities applies pre-built activities to Discord until ctx is cancelled or
// the channel is closed. A nil activity clears presence. The writer makes one IPC
// client call at a time and reconnects with backoff when Discord is unavailable.
// After any wait on Discord it acts on the newest state it was handed (#975).
func (w *Writer) RunActivities(ctx context.Context, activities <-chan *Activity) {
	var (
		desired   *Activity
		connected bool
		retry     writeTimer
		retryC    <-chan time.Time
		write     writeTimer
		writeC    <-chan time.Time
		reapply   writeTimer
		reapplyC  <-chan time.Time
		lastWrite time.Time
		wrote     bool
		pending   bool
		rejected  *activityPayload

		// What arrived while the writer was busy and is not applied yet.
		newer    *Activity
		clearing bool
		stopped  bool

		// publicationRejected mirrors the default, unreported state: no
		// activity has ever been permanently rejected. reportPublication
		// only calls the hook when this actually changes, so a successful
		// write never fires it (avoiding a call on literally every write,
		// including each defaultReapplyInterval tick) — it only fires once
		// per genuine rejection and once per genuine recovery from one.
		publicationRejected bool
	)

	setConnected := func(next bool) {
		if connected == next {
			return
		}
		connected = next
		if !next {
			w.shown.Store(nil)
		}
		w.connectionState(next)
	}

	reportPublication := func(err error) {
		next := err != nil
		if next == publicationRejected {
			return
		}
		publicationRejected = next
		w.publicationState(err)
	}

	stopRetry := func() {
		if retry == nil {
			return
		}
		retry.Stop()
		retry = nil
		retryC = nil
	}

	stopReapply := func() {
		if reapply == nil {
			return
		}
		reapply.Stop()
		reapply = nil
		reapplyC = nil
	}

	scheduleReapply := func() {
		stopReapply()
		if w.reapplyInterval <= 0 || desired == nil {
			return
		}
		reapply = w.clock.NewTimer(w.reapplyInterval)
		reapplyC = reapply.C()
	}

	stopWrite := func() {
		if write == nil {
			return
		}
		write.Stop()
		write = nil
		writeC = nil
	}

	scheduleRetry := func() {
		stopRetry()
		stopWrite()
		stopReapply()
		delay := w.retryDelay.Next()
		w.debugf("presence reconnect scheduled in %s", delay)
		retry = w.clock.NewTimer(delay)
		retryC = retry.C()
	}

	scheduleWrite := func(delay time.Duration) {
		stopWrite()
		write = w.clock.NewTimer(delay)
		writeC = write.C()
	}

	receive := func(activity *Activity, ok bool) {
		if !ok {
			stopped, activities = true, nil
			return
		}
		newer = activity
		clearing = clearing || activity == nil
	}

	// wait makes one client call and keeps receiving meanwhile. The sender blocks
	// until it is received, so without this a second change (such as presence
	// going off) would stay unseen behind the first until after the next push.
	wait := func(call func() error) error {
		done := make(chan error, 1)
		go func() { done <- call() }()
		for {
			select {
			case activity, ok := <-activities:
				receive(activity, ok)
			case err := <-done:
				return err
			}
		}
	}

	// superseded reports whether desired is no longer the newest state.
	superseded := func() bool {
		for waiting := true; waiting; {
			select {
			case activity, ok := <-activities:
				receive(activity, ok)
			default:
				waiting = false
			}
		}
		stopped = stopped || ctx.Err() != nil
		return stopped || clearing || newer != nil
	}

	acceptNewer := func() {
		if rejected != nil && !activityPayloadEqual(*newer, *rejected) {
			rejected = nil
		}
		desired, newer = newer, nil
	}

	// refresh moves desired to the newest activity. It returns false when nothing
	// may be sent, because presence is to be cleared or the writer is stopping.
	refresh := func() bool {
		if !superseded() {
			return true
		}
		if stopped || clearing {
			return false
		}
		acceptNewer()
		return true
	}

	// push logs nothing about an activity that was superseded during the call.
	push := func() error {
		before := w.shown.Swap(desired)
		err := wait(func() error { return w.client.SetActivity(*desired) })
		if err != nil {
			w.shown.Store(before)
		}
		switch {
		case superseded():
		case err != nil:
			w.debugf("presence push failed: %v", err)
		default:
			w.logPush(desired)
		}
		return err
	}

	clear := func() {
		w.debugf("presence clear")
		clearing = false
		desired = nil
		rejected = nil
		pending = false
		stopWrite()
		stopRetry()
		stopReapply()
		w.retryDelay.Reset()
		if connected {
			_ = w.client.Logout()
			setConnected(false)
		}
		// Nothing left to reject. reportPublication is itself a no-op
		// unless a rejection was actually outstanding.
		reportPublication(nil)
	}

	applyDesired := func() error {
		if desired == nil || !refresh() {
			return nil
		}
		if rejected != nil && activityPayloadEqual(*desired, *rejected) {
			return nil
		}
		if !connected {
			w.debugf("presence connect attempt")
			if err := wait(func() error { return w.client.Login(w.appID) }); err != nil {
				w.debugf("presence connect failed: %v", err)
				scheduleRetry()
				return err
			}
			setConnected(true)
			if !refresh() {
				return nil
			}
		}
		if err := push(); err != nil {
			if isPermanentActivityError(err) {
				w.debugf("presence payload rejected permanently; waiting for activity change")
				rejectedPayload := activityPayloadFor(*desired)
				rejected = &rejectedPayload
				pending = false
				stopWrite()
				stopRetry()
				stopReapply()
				reportPublication(err)
				return err
			}
			if connected {
				_ = w.client.Logout()
				setConnected(false)
			}
			scheduleRetry()
			return err
		}
		rejected = nil
		lastWrite = w.clock.Now()
		wrote = true
		pending = false
		stopWrite()
		stopRetry()
		w.retryDelay.Reset()
		scheduleReapply()
		reportPublication(nil)
		return nil
	}

	requestApply := func() {
		if desired == nil {
			return
		}
		if retryC != nil {
			pending = true
			return
		}
		if w.minWriteInterval <= 0 || !wrote {
			_ = applyDesired()
			return
		}
		elapsed := w.clock.Now().Sub(lastWrite)
		if elapsed >= w.minWriteInterval {
			applyDesired()
			return
		}
		pending = true
		scheduleWrite(w.minWriteInterval - elapsed)
	}

	defer func() {
		stopRetry()
		stopWrite()
		stopReapply()
		if connected {
			_ = w.client.Logout()
			setConnected(false)
		}
	}()

	for {
		if clearing {
			clear()
		}
		if stopped {
			return
		}
		if newer != nil {
			acceptNewer()
			requestApply()
			continue
		}
		select {
		case activity, ok := <-activities:
			receive(activity, ok)
		case <-retryC:
			retry = nil
			retryC = nil
			_ = applyDesired()
		case <-writeC:
			write = nil
			writeC = nil
			if pending {
				_ = applyDesired()
			}
		case <-reapplyC:
			reapply = nil
			reapplyC = nil
			_ = applyDesired()
		case request := <-w.reconnects:
			if err := request.ctx.Err(); err != nil {
				request.result <- reconnectResult{err: err}
				continue
			}
			if connected && !request.force {
				request.result <- reconnectResult{alreadyConnected: true}
				continue
			}
			stopRetry()
			stopWrite()
			stopReapply()
			w.retryDelay.Reset()
			if connected {
				if err := w.client.Logout(); err != nil {
					w.debugf("presence disconnect before reconnect failed: %v", err)
				}
				setConnected(false)
			}
			w.debugf("presence connect requested")
			if err := wait(func() error { return w.client.Login(w.appID) }); err != nil {
				w.debugf("presence connect failed: %v", err)
				scheduleRetry()
				request.result <- reconnectResult{err: err}
				continue
			}
			setConnected(true)
			if desired != nil && refresh() && (rejected == nil || !activityPayloadEqual(*desired, *rejected)) {
				if err := push(); err != nil {
					if isPermanentActivityError(err) {
						w.debugf("presence payload rejected permanently; waiting for activity change")
						rejectedPayload := activityPayloadFor(*desired)
						rejected = &rejectedPayload
						pending = false
						reportPublication(err)
						request.result <- reconnectResult{err: err}
						continue
					}
					_ = w.client.Logout()
					setConnected(false)
					scheduleRetry()
					request.result <- reconnectResult{err: err}
					continue
				}
				rejected = nil
				lastWrite = w.clock.Now()
				wrote = true
				pending = false
				scheduleReapply()
				reportPublication(nil)
			}
			request.result <- reconnectResult{}
		case <-ctx.Done():
			return
		}
	}
}

// logPush records the text that was sent, not the text SetActivity was given.
func (w *Writer) logPush(activity *Activity) {
	if !w.debug {
		return
	}
	sent := PublishedActivity(activity)
	w.debugf("presence push: details=%q state=%q", sent.Details, sent.State)
}

func activityPayloadFor(activity Activity) activityPayload {
	return newSetActivityPayload(activity, 0, "").Args.Activity
}

func activityPayloadEqual(activity Activity, payload activityPayload) bool {
	return reflect.DeepEqual(activityPayloadFor(activity), payload)
}

type writeClock interface {
	Now() time.Time
	NewTimer(time.Duration) writeTimer
}

type writeTimer interface {
	C() <-chan time.Time
	Stop()
}

type realWriteClock struct{}

func (realWriteClock) Now() time.Time {
	return time.Now()
}

func (realWriteClock) NewTimer(delay time.Duration) writeTimer {
	if delay < 0 {
		delay = 0
	}
	return &realWriteTimer{timer: time.NewTimer(delay)}
}

type realWriteTimer struct {
	timer *time.Timer
}

func (t *realWriteTimer) C() <-chan time.Time {
	return t.timer.C
}

func (t *realWriteTimer) Stop() {
	if !t.timer.Stop() {
		select {
		case <-t.timer.C:
		default:
		}
	}
}

type retryDelay struct {
	delays []time.Duration
	next   int
}

func newRetryDelay(delays []time.Duration) retryDelay {
	copied := append([]time.Duration(nil), delays...)
	if len(copied) == 0 {
		copied = append([]time.Duration(nil), defaultRetryDelays...)
	}
	return retryDelay{delays: copied}
}

func (r *retryDelay) Next() time.Duration {
	delay := r.delays[r.next]
	if r.next < len(r.delays)-1 {
		r.next++
	}
	if delay < 0 {
		return 0
	}
	return delay
}

func (r *retryDelay) Reset() {
	r.next = 0
}
