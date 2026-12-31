//go:build !windows

package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/polter-dev/discord_terminal_presence/internal/config"
	"github.com/polter-dev/discord_terminal_presence/internal/detector"
	"github.com/polter-dev/discord_terminal_presence/internal/presence"
	"github.com/polter-dev/discord_terminal_presence/internal/registry"
	"github.com/polter-dev/discord_terminal_presence/internal/tui"
)

type wireActivity struct {
	Name    string `json:"name"`
	Details string `json:"details"`
	State   string `json:"state"`
	Assets  struct {
		LargeImage string `json:"large_image"`
		LargeText  string `json:"large_text"`
		SmallImage string `json:"small_image"`
		SmallText  string `json:"small_text"`
	} `json:"assets"`
	Buttons []struct {
		Label string `json:"label"`
	} `json:"buttons"`
}

// fakeDiscord points DISCORD_IPC_PATH at a peer that accepts everything, and
// returns a function that publishes an activity and reports what the peer got.
func fakeDiscord(t *testing.T) func(presence.Activity) wireActivity {
	t.Helper()
	// Two levels down and not named discord-ipc-*, so no discovery can find it.
	socket := filepath.Join(t.TempDir(), "a", "b", "s")
	if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	t.Setenv("DISCORD_IPC_PATH", socket)

	received := make(chan wireActivity, 1)
	serve := func(conn net.Conn) {
		defer conn.Close()
		for {
			header := make([]byte, 8)
			if _, err := io.ReadFull(conn, header); err != nil {
				return
			}
			body := make([]byte, binary.LittleEndian.Uint32(header[4:]))
			if _, err := io.ReadFull(conn, body); err != nil {
				return
			}
			var request struct {
				Nonce string `json:"nonce"`
				Args  struct {
					Activity wireActivity `json:"activity"`
				} `json:"args"`
			}
			if err := json.Unmarshal(body, &request); err != nil {
				t.Errorf("decode frame: %v", err)
				return
			}
			reply := `{"evt":"READY","data":{}}`
			if request.Nonce != "" {
				received <- request.Args.Activity
				reply = fmt.Sprintf(`{"cmd":"SET_ACTIVITY","data":{},"nonce":%q}`, request.Nonce)
			}
			frame := binary.LittleEndian.AppendUint32(nil, 1)
			frame = binary.LittleEndian.AppendUint32(frame, uint32(len(reply)))
			if _, err := conn.Write(append(frame, reply...)); err != nil {
				return
			}
		}
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serve(conn)
		}
	}()

	client := &presence.RichClient{}
	if err := client.Login(presence.DefaultAppID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Logout() })
	return func(activity presence.Activity) wireActivity {
		t.Helper()
		if err := client.SetActivity(activity); err != nil {
			t.Fatalf("SetActivity() = %v", err)
		}
		return <-received
	}
}

// cardFields returns the activity lines of an unwrapped card.
func cardFields(card string) []string {
	var lines []string
	for _, line := range strings.Split(card, "\n") {
		if text, ok := strings.CutPrefix(line, "│"); ok {
			lines = append(lines, strings.TrimSpace(strings.TrimSuffix(text, "│")))
		}
	}
	lines = lines[3:] // padding, connection status, blank
	for i, line := range lines {
		if line == "" {
			return lines[:i]
		}
	}
	return lines
}

// sentFields is what the card must show for the payload the peer received.
func sentFields(sent wireActivity) []string {
	lines := []string{sent.Name}
	if sent.Assets.LargeText != "" {
		lines[0] = sent.Assets.LargeText
	}
	if sent.Assets.LargeImage != "" {
		lines = append(lines, "[image: "+sent.Assets.LargeImage+"]")
	}
	for _, text := range []string{sent.State, sent.Details} {
		if text != "" {
			lines = append(lines, text)
		}
	}
	if sent.Assets.SmallImage != "" {
		text := sent.Assets.SmallText
		if text == "" {
			text = sent.Assets.SmallImage
		}
		lines = append(lines, "small image: [image: "+text+"]")
	}
	var labels []string
	for _, button := range sent.Buttons {
		labels = append(labels, button.Label)
	}
	if len(labels) > 0 {
		lines = append(lines, "buttons: "+strings.Join(labels, " | "))
	}
	return lines
}

func watchCard(activity *presence.Activity) string {
	model, _ := tui.NewWatchModelWithClock(time.Now).Update(tui.ActivityMsg{Activity: activity})
	return model.View()
}

func assertCardShowsSent(t *testing.T, card string, sent wireActivity) {
	t.Helper()
	got, want := cardFields(card), sentFields(sent)
	for i := range want {
		want[i] = strings.TrimSpace(want[i]) // the card pads, so an outer space cannot be seen
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("card shows text that was not sent\ncard: %q\nsent: %q", got, want)
	}
}

// Discord gets text bounded to 2-128 runes, so the preview must show that text and
// not the unbounded activity (#889).
func TestWatchShowsSentText(t *testing.T) {
	publish := fakeDiscord(t)
	long := func(n int) string { return strings.Repeat("x", n) }
	tests := map[string]struct {
		configure func(*config.Config)
		dir       string
		name      string
		others    []string
	}{
		"short":                 {},
		"one-rune fallback":     {configure: func(c *config.Config) { c.FallbackMessages = []string{"🚀"} }},
		"one-rune details":      {configure: func(c *config.Config) { c.DetailsFormat = "🚀" }},
		"long folder":           {dir: strings.Repeat("folder-", 20) + "END"},
		"long two-part folder":  {dir: long(70) + "/" + long(70), configure: func(c *config.Config) { c.Privacy.DirectoryBasenameOnly = false }},
		"long details":          {dir: "website-END", configure: func(c *config.Config) { c.DetailsFormat = long(120) + "{dir}" }},
		"long tool in details":  {name: long(120), configure: func(c *config.Config) { c.DetailsFormat = "Working in {tool}" }},
		"long other tools":      {others: []string{long(120), "y" + long(119)}},
		"CJK folder at limit":   {dir: strings.Repeat("界", 126)},
		"CJK folder over limit": {dir: strings.Repeat("界", 127)},
		"emoji cut in a joiner": {dir: strings.Repeat("👩‍💻", 43)},
		"line break in folder":  {dir: "one\ntwo"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := config.Default()
			cfg.FallbackMessages = []string{"Working on something"}
			if tt.configure != nil {
				tt.configure(&cfg)
			}
			detection := detector.Detection{Tool: registry.Tool{ID: "scout", DisplayName: "Scout Tool", ImageKey: "logo"}}
			if tt.name != "" {
				detection.Tool.DisplayName = tt.name
			}
			if tt.dir != "" {
				cfg.Privacy.ShowDirectory = true
				detection.Cwd = "/work/" + tt.dir
			}
			for i, other := range tt.others {
				detection.Others = append(detection.Others, registry.Tool{ID: fmt.Sprint("other", i), DisplayName: other, ImageKey: "small"})
			}
			activity := buildActivity(cfg, detection, cfg.FallbackMessages[0])
			assertCardShowsSent(t, watchCard(activity), publish(*activity))
		})
	}

	t.Run("once", func(t *testing.T) {
		configHome := withTermpConfigHome(t)
		if err := os.MkdirAll(filepath.Join(configHome, "termp"), 0o700); err != nil {
			t.Fatal(err)
		}
		settings := "fallback_messages = [\"🚀\"]\n"
		if err := os.WriteFile(filepath.Join(configHome, "termp", "config.toml"), []byte(settings), 0o600); err != nil {
			t.Fatal(err)
		}
		restore := newOneShotLister
		newOneShotLister = func() detector.ProcessLister {
			return watchTestLister{processes: []detector.Process{
				{Pid: 101, Name: "htop", CreateTime: time.Now(), Owned: true, TTY: detector.TTYInfo{State: detector.TTYResolved, Path: "/dev/ttys001"}},
			}}
		}
		t.Cleanup(func() { newOneShotLister = restore })
		card, _, err := watchSnapshot(time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(card, "htop") || !strings.Contains(card, "What is this?") || strings.Contains(card, "🚀") {
			t.Errorf("watch --once must show htop without the message Discord never gets:\n%s", card)
		}
	})
}

// TestWatchEverySetting (short name: the socket path is limited to 104 bytes) covers
// every text at every length around the limits, in every display setting that
// changes which fields are shown.
func TestWatchEverySetting(t *testing.T) {
	publish := fakeDiscord(t)
	alphabets := map[string]string{
		"ascii":     "termp_preview-",
		"cjk":       "界面開発",
		"joiners":   "👩‍💻👨‍👩‍👧🏳️‍🌈",
		"combining": "e\u0301a\u0308n\u0303",
		"control":   "ab\ncd\x1b[31me\u202ef\u200bg",
	}
	for alphabet, runes := range alphabets {
		t.Run(alphabet, func(t *testing.T) {
			source := []rune(runes)
			for _, length := range []int{1, 2, 3, 31, 32, 33, 125, 126, 127, 128, 129, 200} {
				text := func(shift int) string {
					out := make([]rune, length)
					for i := range out {
						out[i] = source[(i+shift)%len(source)]
					}
					return string(out)
				}
				for settings := range 1 << 7 {
					on := func(bit int) bool { return settings&(1<<bit) != 0 }
					cfg := config.Default()
					cfg.Display.ToolName = on(0)
					cfg.Display.Collection = on(1)
					cfg.Display.SmallImage = on(2)
					cfg.Display.Buttons = on(3)
					cfg.Privacy.ShowDirectory = on(4)
					cfg.Privacy.DirectoryBasenameOnly = on(5)
					if on(6) {
						cfg.DetailsFormat = text(0) + "{dir}{tool}"
					}
					activity := buildActivity(cfg, detector.Detection{
						Tool: registry.Tool{ID: "scout", DisplayName: text(1), ImageKey: "logo", Buttons: []registry.Button{
							{Label: text(2), URL: "https://example.test/a"}, {Label: text(3), URL: "https://example.test/b"},
						}},
						Cwd:    "/work/" + text(4) + "/" + text(5),
						Others: []registry.Tool{{ID: "one", DisplayName: text(6), ImageKey: "small"}, {ID: "two", DisplayName: text(7)}},
					}, text(8))
					sent := publish(*activity)
					for _, field := range []string{sent.Details, sent.State, sent.Assets.LargeText, sent.Assets.SmallText} {
						if n := utf8.RuneCountInString(field); n == 1 || n > 128 {
							t.Fatalf("sent %d runes: %q", n, field)
						}
					}
					assertCardShowsSent(t, watchCard(activity), sent)
					if t.Failed() {
						t.Fatalf("length %d, settings %07b", length, settings)
					}
				}
			}
		})
	}
}
