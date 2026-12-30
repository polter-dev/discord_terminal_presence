package presence

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"sync"
	"time"
)

const (
	opcodeHandshake  uint32 = 0
	opcodeFrame      uint32 = 1
	maxPayload              = 16 << 20
	defaultIOTimeout        = 5 * time.Second
	statusIOTimeout         = 2 * time.Second
	// maxReplyFrames bounds how many frames one request reads to find its reply.
	maxReplyFrames = 16
)

// Client is the Discord IPC boundary. Tests should inject a fake implementation.
type Client interface {
	Login(appID string) error
	SetActivity(Activity) error
	Logout() error
}

// RichClient sends Rich Presence activities over Discord's local IPC transport.
// Its zero value is ready to use.
type RichClient struct {
	mu        sync.Mutex
	conn      net.Conn
	ioTimeout time.Duration
	ctx       context.Context
}

var _ Client = (*RichClient)(nil)

var (
	ErrDiscordIPCNotFound         = errors.New("presence: Discord IPC endpoint not found")
	ErrDiscordIPCUnreachable      = errors.New("presence: Discord IPC endpoint unreachable")
	ErrDiscordIPCHandshakeTimeout = errors.New("presence: Discord IPC handshake timed out")
	ErrDiscordIPCOverrideInvalid  = errors.New("presence: DISCORD_IPC_PATH override is not an absolute path")
)

// Login connects to Discord IPC using the public application ID and waits for READY.
func (c *RichClient) Login(appID string) error {
	if appID == "" {
		return errors.New("presence: Discord application ID is required")
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}

	ctx := c.context()
	if err := ctx.Err(); err != nil {
		return err
	}
	conn, err := dialDiscordIPC(ctx)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	closeOnError := true
	defer func() {
		if closeOnError {
			_ = conn.Close()
		}
	}()

	handshake := handshakePayload{
		Version:  1,
		ClientID: appID,
	}
	if err := c.writeFrame(conn, opcodeHandshake, handshake); err != nil {
		return fmt.Errorf("presence: send Discord IPC handshake: %w", err)
	}

	frame, err := c.readFrame(conn)
	if err != nil {
		if isTimeoutError(err) {
			return fmt.Errorf("%w: %w", ErrDiscordIPCHandshakeTimeout, err)
		}
		return fmt.Errorf("presence: read Discord IPC handshake: %w", err)
	}
	if frame.opcode != opcodeFrame {
		return fmt.Errorf("presence: unexpected Discord IPC handshake opcode %d", frame.opcode)
	}
	response, err := parseResponse(frame.payload)
	if err != nil {
		return fmt.Errorf("presence: decode Discord IPC handshake: %w", err)
	}
	if err := response.discordError(); err != nil {
		return err
	}
	if response.Event != "READY" {
		return fmt.Errorf("presence: unexpected Discord IPC handshake event %q", response.Event)
	}

	c.conn = conn
	closeOnError = false
	return nil
}

// SetActivity pushes one activity payload to Discord and waits for its response.
//
// normalizeActivity (activity.go) sanitizes and then bounds every Discord-facing
// text field in one place, before the activity is validated or turned into a
// wire payload. Sanitizing up front means validateActivity's length checks run
// against the same bytes that reach Discord (#422); bounding after sanitizing
// means those checks are satisfied by construction, so a value whose length
// only crosses a Discord limit during substitution is trimmed to fit instead of
// suppressing the whole update (#436). newSetActivityPayload therefore needs no
// per-field sanitize or bound call of its own — the per-field call site is
// exactly the enumeration that let both image keys reach the wire unsanitized in
// an earlier version of the #419 fix (caught in #422 review).
func (c *RichClient) SetActivity(activity Activity) error {
	activity = normalizeActivity(activity)
	if err := validateActivity(activity); err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn == nil {
		return errors.New("presence: Discord IPC is not connected")
	}
	retainConnection := false
	defer func() {
		if !retainConnection {
			_ = c.conn.Close()
			c.conn = nil
		}
	}()

	nonce, err := newUUID()
	if err != nil {
		return fmt.Errorf("presence: generate SET_ACTIVITY nonce: %w", err)
	}
	payload := newSetActivityPayload(activity, os.Getpid(), nonce)
	if err := c.writeFrame(c.conn, opcodeFrame, payload); err != nil {
		return fmt.Errorf("presence: send SET_ACTIVITY: %w", err)
	}

	response, err := c.readReply(c.conn, nonce)
	if err != nil {
		return err
	}
	if err := response.discordError(); err != nil {
		retainConnection = isPermanentActivityError(err)
		return err
	}
	retainConnection = true
	return nil
}

func (c *RichClient) timeout() time.Duration {
	if c.ioTimeout > 0 {
		return c.ioTimeout
	}
	return defaultIOTimeout
}

func (c *RichClient) context() context.Context {
	if c.ctx != nil {
		return c.ctx
	}
	return context.Background()
}

func (c *RichClient) writeFrame(conn net.Conn, opcode uint32, value any) error {
	stopDeadline, err := c.armDeadline(conn.SetWriteDeadline)
	if err != nil {
		return fmt.Errorf("set write deadline: %w", err)
	}
	if err := writeJSONFrame(conn, opcode, value); err != nil {
		_ = stopDeadline()
		if ctxErr := c.context().Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	if err := stopDeadline(); err != nil {
		return fmt.Errorf("clear write deadline: %w", err)
	}
	return nil
}

func (c *RichClient) readFrame(conn net.Conn) (ipcFrame, error) {
	stopDeadline, err := c.armDeadline(conn.SetReadDeadline)
	if err != nil {
		return ipcFrame{}, fmt.Errorf("set read deadline: %w", err)
	}
	defer func() { _ = stopDeadline() }()
	frame, err := readFrame(conn)
	if err != nil {
		if ctxErr := c.context().Err(); ctxErr != nil {
			return ipcFrame{}, ctxErr
		}
		return ipcFrame{}, err
	}
	return frame, nil
}

// readReply reads the SET_ACTIVITY reply that echoes nonce, skipping other frames.
// Discord puts a nonce only on command responses, never on subscribed events, so
// anything else says nothing about this activity. One deadline covers every frame.
func (c *RichClient) readReply(conn net.Conn, nonce string) (ipcResponse, error) {
	stopDeadline, err := c.armDeadline(conn.SetReadDeadline)
	if err != nil {
		return ipcResponse{}, fmt.Errorf("presence: read SET_ACTIVITY response: set read deadline: %w", err)
	}
	defer func() { _ = stopDeadline() }()

	// Decoded apart from ipcResponse so a skipped event's data can have any shape.
	var envelope struct {
		Command string `json:"cmd"`
		Nonce   string `json:"nonce"`
	}
	for range maxReplyFrames {
		frame, err := readFrame(conn)
		if err != nil {
			if ctxErr := c.context().Err(); ctxErr != nil {
				err = ctxErr
			}
			return ipcResponse{}, fmt.Errorf("presence: read SET_ACTIVITY response: %w", err)
		}
		if frame.opcode != opcodeFrame {
			return ipcResponse{}, fmt.Errorf("presence: unexpected SET_ACTIVITY response opcode %d", frame.opcode)
		}
		envelope.Command, envelope.Nonce = "", ""
		if err := json.Unmarshal(frame.payload, &envelope); err != nil {
			return ipcResponse{}, fmt.Errorf("presence: decode SET_ACTIVITY response: %w", err)
		}
		if envelope.Nonce != nonce {
			continue
		}
		response, err := parseResponse(frame.payload)
		if err != nil {
			return ipcResponse{}, fmt.Errorf("presence: decode SET_ACTIVITY response: %w", err)
		}
		return response, nil
	}
	return ipcResponse{}, fmt.Errorf("presence: no SET_ACTIVITY response in %d frames (last cmd %.32q)", maxReplyFrames, envelope.Command)
}

func (c *RichClient) armDeadline(setDeadline func(time.Time) error) (func() error, error) {
	ctx := c.context()
	deadline := time.Now().Add(c.timeout())
	if err := setDeadline(deadline); err != nil {
		return nil, err
	}

	if ctx.Done() == nil {
		return func() error { return setDeadline(time.Time{}) }, nil
	}
	stop := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-ctx.Done():
			_ = setDeadline(time.Now())
		case <-stop:
		}
	}()
	return func() error {
		close(stop)
		<-stopped
		return setDeadline(time.Time{})
	}, nil
}

// Logout closes the Discord IPC connection. It is safe when not connected.
func (c *RichClient) Logout() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn == nil {
		return nil
	}
	err := c.conn.Close()
	c.conn = nil
	return err
}

// Probe checks whether Discord IPC is reachable without setting an activity.
func Probe(appID string) error {
	return probeWith(&RichClient{}, appID)
}

// StatusProbe performs the lightweight CLI connectivity check with a short
// handshake timeout. The daemon's normal client keeps the full I/O timeout.
func StatusProbe(ctx context.Context, appID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return probeWith(newStatusClient(ctx), appID)
}

func newStatusClient(ctx context.Context) *RichClient {
	return &RichClient{ioTimeout: statusIOTimeout, ctx: ctx}
}

func probeWith(client Client, appID string) error {
	if appID == "" {
		appID = DefaultAppID
	}
	if err := client.Login(appID); err != nil {
		return err
	}
	return client.Logout()
}

type handshakePayload struct {
	Version  int    `json:"v"`
	ClientID string `json:"client_id"`
}

type setActivityPayload struct {
	Command string          `json:"cmd"`
	Nonce   string          `json:"nonce"`
	Args    setActivityArgs `json:"args"`
}

type setActivityArgs struct {
	PID      int             `json:"pid"`
	Activity activityPayload `json:"activity"`
}

type activityPayload struct {
	Name       string             `json:"name,omitempty"`
	Type       int                `json:"type"`
	Details    string             `json:"details,omitempty"`
	State      string             `json:"state,omitempty"`
	Timestamps *timestampsPayload `json:"timestamps,omitempty"`
	Assets     *assetsPayload     `json:"assets,omitempty"`
	Buttons    []buttonPayload    `json:"buttons,omitempty"`
}

type timestampsPayload struct {
	Start int64 `json:"start"`
}

type assetsPayload struct {
	LargeImage string `json:"large_image,omitempty"`
	LargeText  string `json:"large_text,omitempty"`
	SmallImage string `json:"small_image,omitempty"`
	SmallText  string `json:"small_text,omitempty"`
}

type buttonPayload struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

// newSetActivityPayload builds the wire payload sent to Discord over IPC.
// Callers are expected to pass an already-normalized activity: SetActivity
// calls normalizeActivity before this function runs, precisely so this
// constructor is a plain field-by-field copy with nothing left to sanitize
// here — a per-field sanitize call site in this function is exactly the
// enumeration that let large_image/small_image reach the wire unsanitized in
// an earlier version of this fix (#419, caught in #422 review). If a field is
// ever added here without going through normalizeActivity first,
// TestSetActivityWireHasNoRawControlOrBidiRunes and
// TestSetActivityWireStringsAreBounded walk the marshaled JSON and are the
// backstops that catch it.
func newSetActivityPayload(activity Activity, pid int, nonce string) setActivityPayload {
	payload := setActivityPayload{
		Command: "SET_ACTIVITY",
		Nonce:   nonce,
		Args: setActivityArgs{
			PID: pid,
			Activity: activityPayload{
				Name:    activity.Name,
				Type:    0,
				Details: activity.Details,
				State:   activity.State,
			},
		},
	}

	if activity.StartTimestamp != nil {
		payload.Args.Activity.Timestamps = &timestampsPayload{
			Start: activity.StartTimestamp.UnixMilli(),
		}
	}

	largeImage := imageValue(activity.LargeImage)
	smallImage := imageValue(activity.SmallImage)
	if largeImage != "" || smallImage != "" {
		assets := &assetsPayload{
			LargeImage: largeImage,
			SmallImage: smallImage,
		}
		if largeImage != "" {
			assets.LargeText = activity.LargeImage.Text
		}
		if smallImage != "" {
			assets.SmallText = activity.SmallImage.Text
		}
		payload.Args.Activity.Assets = assets
	}

	if len(activity.Buttons) > 0 {
		payload.Args.Activity.Buttons = make([]buttonPayload, 0, len(activity.Buttons))
		for _, button := range activity.Buttons {
			payload.Args.Activity.Buttons = append(payload.Args.Activity.Buttons, buttonPayload(button))
		}
	}

	return payload
}

func imageValue(image Image) string {
	if image.URL != "" {
		return image.URL
	}
	return image.Key
}

type ipcResponse struct {
	Event string `json:"evt"`
	Data  struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"data"`
}

type discordIPCError struct {
	code    int
	message string
}

func (e *discordIPCError) Error() string {
	return fmt.Sprintf("presence: Discord IPC error %d: %s", e.code, e.message)
}

func isPermanentActivityError(err error) bool {
	var validationErr *activityValidationError
	if errors.As(err, &validationErr) {
		return true
	}
	var ipcErr *discordIPCError
	return errors.As(err, &ipcErr) && ipcErr.code == 4000
}

func parseResponse(payload []byte) (ipcResponse, error) {
	var response ipcResponse
	if err := json.Unmarshal(payload, &response); err != nil {
		return ipcResponse{}, err
	}
	return response, nil
}

func (r ipcResponse) discordError() error {
	if r.Event != "ERROR" {
		return nil
	}
	return &discordIPCError{code: r.Data.Code, message: r.Data.Message}
}

type ipcFrame struct {
	opcode  uint32
	payload []byte
}

func writeJSONFrame(writer io.Writer, opcode uint32, value any) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode JSON: %w", err)
	}
	if uint64(len(payload)) > math.MaxUint32 {
		return fmt.Errorf("JSON payload is too large: %d bytes", len(payload))
	}

	frame := make([]byte, 8+len(payload))
	binary.LittleEndian.PutUint32(frame[0:4], opcode)
	binary.LittleEndian.PutUint32(frame[4:8], uint32(len(payload)))
	copy(frame[8:], payload)
	for len(frame) > 0 {
		written, err := writer.Write(frame)
		if err != nil {
			return fmt.Errorf("write frame: %w", err)
		}
		if written == 0 {
			return fmt.Errorf("write frame: %w", io.ErrShortWrite)
		}
		frame = frame[written:]
	}
	return nil
}

func readFrame(reader io.Reader) (ipcFrame, error) {
	header := make([]byte, 8)
	if _, err := io.ReadFull(reader, header); err != nil {
		return ipcFrame{}, fmt.Errorf("read frame header: %w", err)
	}

	opcode := binary.LittleEndian.Uint32(header[0:4])
	length := binary.LittleEndian.Uint32(header[4:8])
	if length > maxPayload {
		return ipcFrame{}, fmt.Errorf("refusing frame with %d-byte payload (limit %d)", length, maxPayload)
	}
	payload := make([]byte, int(length))
	if _, err := io.ReadFull(reader, payload); err != nil {
		return ipcFrame{}, fmt.Errorf("read %d-byte frame payload: %w", length, err)
	}
	return ipcFrame{opcode: opcode, payload: payload}, nil
}

func isTimeoutError(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func newUUID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	id[6] = (id[6] & 0x0f) | 0x40
	id[8] = (id[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[0:4], id[4:6], id[6:8], id[8:10], id[10:16]), nil
}
