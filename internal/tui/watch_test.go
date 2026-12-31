package tui

import (
	"reflect"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/polter-dev/discord_terminal_presence/internal/config"
	"github.com/polter-dev/discord_terminal_presence/internal/presence"
)

func TestAccentColorAppliesAcrossTUIScreens(t *testing.T) {
	cfg := config.Default()
	cfg.UI.AccentColor = "#12ABEF"
	want := lipgloss.AdaptiveColor{Light: "#12ABEF", Dark: "#12ABEF"}

	watch := NewWatchModelWithConfig(cfg, time.Now)
	if got := watch.styles.Title.GetForeground(); got != want {
		t.Fatalf("watch accent = %#v, want %#v", got, want)
	}

	settings := NewSettingsModel(cfg, nil, nil, nil, nil)
	if got := settings.styles.focusedBorder.GetForeground(); got != want {
		t.Fatalf("settings accent = %#v, want %#v", got, want)
	}

	setup := NewSetupModel(cfg, nil, nil, nil, nil)
	if got := setup.styles.title.GetForeground(); got != want {
		t.Fatalf("setup accent = %#v, want %#v", got, want)
	}
	if got := setup.applyConfirm.accent.GetForeground(); got != want {
		t.Fatalf("setup confirmation accent = %#v, want %#v", got, want)
	}
}

func TestWatchModelActivityAndConnection(t *testing.T) {
	now := time.Date(2026, 7, 7, 12, 0, 0, 0, time.UTC)
	model := NewWatchModelWithClock(func() time.Time { return now })
	activity := &presence.Activity{
		Details:    "Using nvim",
		LargeImage: presence.Image{Text: "Neovim", Key: "nvim"},
	}

	updated, _ := model.Update(ActivityMsg{Activity: activity, FeaturedName: "Neovim"})
	model = updated.(WatchModel)
	if !reflect.DeepEqual(model.CurrentActivity(), activity) {
		t.Fatal("activity was not stored")
	}
	if got := model.Recent(); len(got) != 1 || got[0].Name != "Neovim" || !got[0].At.Equal(now) {
		t.Fatalf("recent = %#v, want Neovim at %v", got, now)
	}

	updated, _ = model.Update(ConnMsg(true))
	model = updated.(WatchModel)
	if !model.Connected() {
		t.Fatal("connected = false, want true")
	}
	if view := model.View(); !strings.Contains(view, "termp watch - live Discord preview") || !strings.Contains(view, "Neovim") {
		t.Fatalf("view missing header or activity:\n%s", view)
	}
}

// Discord drops one-rune text and cuts text over 128 runes, so the preview does too (#889).
func TestWatchModelShowsPublishedText(t *testing.T) {
	updated, _ := NewWatchModelWithClock(time.Now).Update(ActivityMsg{Activity: &presence.Activity{
		Name:    "Neovim",
		State:   "🚀",
		Details: strings.Repeat("界", 129),
	}})
	view := updated.(WatchModel).View()
	if strings.Contains(view, "🚀") || !strings.Contains(view, strings.Repeat("界", 127)+"… ") {
		t.Fatalf("view does not show the published text:\n%s", view)
	}
}

func TestWatchModelSanitizesWarning(t *testing.T) {
	model := NewWatchModelWithClock(time.Now)
	model.SetWarning("bad\x1b[31m config")

	view := model.View()
	if strings.Contains(view, "\x1b[31m") {
		t.Fatalf("view contains warning control sequence: %q", view)
	}
	if !strings.Contains(view, "bad config") {
		t.Fatalf("view = %q, want sanitized warning", view)
	}
}

func TestWatchModelWarningMessageReplacesAndClearsBanner(t *testing.T) {
	model := NewWatchModelWithClock(time.Now)
	updated, _ := model.Update(WarningMsg("config reload failed"))
	model = updated.(WatchModel)
	if view := model.View(); !strings.Contains(view, "config reload failed") {
		t.Fatalf("view missing dynamic warning:\n%s", view)
	}
	updated, _ = model.Update(WarningMsg(""))
	model = updated.(WatchModel)
	if view := model.View(); strings.Contains(view, "config reload failed") {
		t.Fatalf("view retained cleared warning:\n%s", view)
	}
}

func TestWatchModelWarningNeverRendersRawNewline(t *testing.T) {
	model := NewWatchModelWithClock(time.Now)
	model.SetWarning("first line\nsecond line")

	view := model.View()
	if !strings.Contains(view, "first line ; second line") {
		t.Fatalf("view = %q, want the warning joined with a visible separator", view)
	}
}

func TestWatchModelRecentOnlyChangesOnFeaturedChange(t *testing.T) {
	now := time.Date(2026, 7, 7, 12, 0, 0, 0, time.UTC)
	model := NewWatchModelWithClock(func() time.Time { return now })

	for _, name := range []string{"nvim", "nvim", "lazygit"} {
		updated, _ := model.Update(ActivityMsg{
			Activity:     &presence.Activity{LargeImage: presence.Image{Text: name, Key: name}},
			FeaturedName: name,
		})
		model = updated.(WatchModel)
		now = now.Add(time.Second)
		model.now = now
	}

	got := model.Recent()
	if len(got) != 2 {
		t.Fatalf("recent len = %d, want 2: %#v", len(got), got)
	}
	if got[0].Name != "lazygit" || got[1].Name != "nvim" {
		t.Fatalf("recent order = %#v, want lazygit then nvim", got)
	}
}

func TestWatchModelRecentCapsAtFive(t *testing.T) {
	now := time.Date(2026, 7, 7, 12, 0, 0, 0, time.UTC)
	model := NewWatchModelWithClock(func() time.Time { return now })

	for _, name := range []string{"one", "two", "three", "four", "five", "six"} {
		model.now = now
		updated, _ := model.Update(ActivityMsg{
			Activity:     &presence.Activity{LargeImage: presence.Image{Text: name, Key: name}},
			FeaturedName: name,
		})
		model = updated.(WatchModel)
		now = now.Add(time.Second)
	}

	got := model.Recent()
	if len(got) != 5 {
		t.Fatalf("recent len = %d, want 5: %#v", len(got), got)
	}
	if got[0].Name != "six" || got[4].Name != "two" {
		t.Fatalf("recent = %#v, want newest six and oldest retained two", got)
	}
}

func TestWatchModelClearedActivityAllowsSameFeatureAgain(t *testing.T) {
	now := time.Date(2026, 7, 7, 12, 0, 0, 0, time.UTC)
	model := NewWatchModelWithClock(func() time.Time { return now })

	updated, _ := model.Update(ActivityMsg{Activity: &presence.Activity{LargeImage: presence.Image{Text: "nvim"}}, FeaturedName: "nvim"})
	model = updated.(WatchModel)
	updated, _ = model.Update(ActivityMsg{})
	model = updated.(WatchModel)
	updated, _ = model.Update(ActivityMsg{Activity: &presence.Activity{LargeImage: presence.Image{Text: "nvim"}}, FeaturedName: "nvim"})
	model = updated.(WatchModel)

	if got := model.Recent(); len(got) != 2 {
		t.Fatalf("recent len = %d, want 2 after clear and re-detect: %#v", len(got), got)
	}
}

func TestWatchModelTickAndQuit(t *testing.T) {
	model := NewWatchModelWithClock(func() time.Time {
		return time.Date(2026, 7, 7, 12, 0, 0, 0, time.UTC)
	})
	next := time.Date(2026, 7, 7, 12, 0, 1, 0, time.UTC)

	updated, cmd := model.Update(tickMsg(next))
	model = updated.(WatchModel)
	if !model.now.Equal(next) {
		t.Fatalf("now = %v, want %v", model.now, next)
	}
	if cmd == nil {
		t.Fatal("tick should reschedule")
	}

	updated, cmd = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
	model = updated.(WatchModel)
	if !model.Quitting() {
		t.Fatal("quitting = false, want true")
	}
	if cmd == nil {
		t.Fatal("quit should return tea.Quit")
	}
}

// Bubble Tea cuts a view at the right edge and drops its top lines, so whatever does not
// fit the terminal is lost without a sign (#777), at every size down to 1x1 (#878).
func TestWatchViewFitsTerminal(t *testing.T) {
	now := time.Date(2026, 7, 7, 12, 0, 0, 0, time.UTC)
	flat := strings.NewReplacer(" ", "", "\n", "", "│", "").Replace
	activity := func(name, details, state string) *presence.Activity {
		return &presence.Activity{
			LargeImage:     presence.Image{Text: name, Key: "logo"},
			SmallImage:     presence.Image{Text: "lazygit", Key: "lazygit"},
			Details:        details,
			State:          state,
			StartTimestamp: &now,
			Buttons:        []presence.Button{{Label: "What is this?", URL: "https://example.test"}},
		}
	}
	activities := map[string]*presence.Activity{
		"idle":  nil,
		"short": activity("Neovim", "Using nvim", "With lazygit"),
		"long": activity("Internal Deployment Console (staging)", "📁 projects/customer-billing-reconciliation-service",
			"customer billing service for prod - staging"),
		"wide": activity("社内デプロイ管理コンソール検証環境向けの長い名前のツール", "📁 projects/🚀🚀-請求書照合サービス-👩‍💻👩‍💻-本番環境のディレクトリ", "With 開発ツール"),
	}
	warnings := []string{
		"",
		`config reload failed; keeping last-good behavior: scan_interval: invalid duration "5": time: missing unit in duration "5"`,
		`config load failed; presence is off until the config is valid; run "termp status" for details: toml: line 2 (last key "pin"): expected value but found "vim" instead`,
	}
	const bannerCut = "… run termp status"
	cardCuts := []string{"… terminal too short for the whole card", "… terminal too short", "… too short", "…"}
	quits := []string{"press q to quit", "q quit", "q"}

	for name, activity := range activities {
		for _, warning := range warnings {
			t.Run(name+"/"+strings.Split(warning, ";")[0], func(t *testing.T) {
				model := NewWatchModelWithClock(func() time.Time { return now })
				for _, tool := range []string{"Vim", "aider", "Ollama", "Neovim", "Codex CLI"} {
					model.pushRecent(tool)
				}
				model.activity = activity
				model.connected = name == "short"
				status := map[bool]string{true: "● discord: connected", false: "○ discord: not running"}[model.connected]
				model.SetWarning(warning)
				card := strings.Split(RenderCard(CardState{Activity: activity, Connected: model.connected, Now: now}, model.styles), "\n")
				cardText := flat(strings.Join(card[1:len(card)-1], "\n"))

				// One model for the whole sweep, so every step is also a resize. Wide and tall
				// terminals are sampled to keep the test fast under -race.
				first := 1
				if warning == warnings[2] {
					first = 30 // the other warning covers the narrower ones
				}
				for width := first; width <= 200; width += 1 + width/40*4 + width/80*5 {
					fit := false
					cardCut, quit := fitHint(width, cardCuts...), fitHint(width, quits...)
					for height := 1; height <= 1000; height += 1 + height/10*height/6 {
						updated, _ := model.Update(tea.WindowSizeMsg{Width: width, Height: height})
						model = updated.(WatchModel)
						view := model.View()
						bad := func(problem string) {
							t.Helper()
							t.Fatalf("%dx%d: %s:\n%s", width, height, problem, view)
						}
						if got := lipgloss.Width(view); got > width {
							bad("wider than the terminal")
						}
						if got := lipgloss.Height(view); got > height {
							bad("taller than the terminal")
						}
						if !strings.HasSuffix(strings.TrimRight(view, " "), quit) && (height > 1 || warning == "") {
							bad("quit hint lost")
						}
						if width >= 40 && height >= 8 && !strings.Contains(view, status) {
							bad("Discord status lost")
						}
						text := flat(view)
						cut := strings.Contains(view, cardCut)
						// A row that holds only the banner and the quit hint has no room for the marker,
						// and one column has no room for a wide character.
						border := "╯"
						if width < 8 {
							border = ""
						}
						if !cut && height > 2 && width > 1 && (!strings.Contains(text, cardText) || !strings.Contains(view, border)) {
							bad("card text or border lost without a marker")
						}
						whole := strings.Contains(text, flat(warning))
						if !whole {
							mark, start := bannerCut, warning[:min(20, max(width-19, 0))]
							if !strings.Contains(view, bannerCut) {
								mark, start = "…", warning[:min(6, width-1)] // the first word
							}
							if width >= 30 && mark != bannerCut || !strings.HasPrefix(view, start) || !strings.Contains(view, mark) {
								bad("warning cut without a pointer")
							}
						}
						if fit && (cut || !whole) {
							bad("cut although a shorter terminal showed it all")
						}
						fit = whole && !cut && height > 2
						if strings.HasPrefix(view, "termp watch") {
							break // the whole view: more height changes nothing
						}
					}
					if !fit {
						t.Fatalf("still cut at %d columns and any height", width)
					}
				}
			})
		}
	}
}

// Lip Gloss writes spaces past the width before a hyphen or a lone zero-width character,
// and they made the whole card wider than the terminal (#932).
func TestWatchCardKeepsRightBorder(t *testing.T) {
	for _, details := range []string{
		"customer billing service for prod - staging",
		"界界 -a  --  é   -   🚀 – b — c",
		"foo  \u0301 bar baz   \u200d qux   \u200c \u0301 end",
		// No lone U+FE0F: after a space it can still make a row too wide (docs/context/tui.md).
	} {
		model := NewWatchModelWithClock(func() time.Time { return time.Unix(0, 0) })
		model.connected = true
		model.activity = &presence.Activity{Name: "Neovim", Details: details}
		whole := lipgloss.Width(RenderCard(CardState{Activity: model.activity, Connected: true}, model.styles))
		for width := 8; width < 80; width++ {
			updated, _ := model.Update(tea.WindowSizeMsg{Width: width, Height: 100})
			view := updated.(WatchModel).View()
			for _, row := range strings.Split(view, "\n") {
				if strings.TrimLeft(row, "╭│╰") == row {
					continue // not the card
				}
				if got, want := lipgloss.Width(row), min(width, whole); got != want || strings.TrimRight(row, "╮│╯") == row {
					t.Errorf("%d columns: row %q is %d wide, want %d and a right border", width, row, got, want)
				}
			}
			flat := strings.NewReplacer(" ", "", "\n", "", "│", "").Replace
			if !strings.Contains(flat(view), flat(details)) {
				t.Errorf("%d columns: card text is not %q:\n%s", width, details, view)
			}
		}
	}
}

// Lip Gloss drops the space before the stray U+FE0F, which then joins the é, and the width library
// measures the pair as two columns. No space at the end made this row too wide, so the one inside
// it must stay (#946).
func TestWrapCardTextKeepsSpacesInsideRow(t *testing.T) {
	if got, want := wrapCardText("a é \ufe0f", 3), "a é\ufe0f"; got != want {
		t.Errorf("got %+q, want %+q", got, want)
	}
}

// The sizes #878 names, and the last wording of each line.
func TestWatchTinyTerminal(t *testing.T) {
	const warning = "config reload failed: invalid duration"
	for _, test := range []struct {
		width, height int
		warning, want string
	}{
		{80, 1, warning, warning},
		{80, 2, warning, warning + "\npress q to quit"},
		{80, 3, warning, warning + "\n… terminal too short for the whole card\npress q to quit"},
		{80, 1, "", "press q to quit"},
		{38, 2, "", "… terminal too short\npress q to quit"},
		{30, 1, warning, "config relo … run termp status"},
		{18, 3, warning, "config reload…\n… too short\npress q to quit"},
		{14, 3, warning, "config reload…\n… too short\nq quit"},
		{5, 3, warning, "conf…\n…\nq"},
		{1, 1, warning, "…"},
	} {
		model := NewWatchModelWithClock(func() time.Time { return time.Unix(0, 0) })
		model.SetWarning(test.warning)
		updated, _ := model.Update(tea.WindowSizeMsg{Width: test.width, Height: test.height})
		if got := updated.(WatchModel).View(); got != test.want {
			t.Errorf("%dx%d:\n%s\nwant:\n%s", test.width, test.height, got, test.want)
		}
	}
	for width, want := range map[int]string{34: "termp watch - live Discord preview", 33: "termp watch", 10: "termp", 4: "term"} {
		updated, _ := NewWatchModelWithClock(time.Now).Update(tea.WindowSizeMsg{Width: width, Height: 100})
		if got, _, _ := strings.Cut(updated.(WatchModel).View(), "\n"); strings.TrimRight(got, " ") != want {
			t.Errorf("%d columns: title %q, want %q", width, got, want)
		}
	}
}

// The folder on the state line outlasts details above it, whatever the height (#903).
func TestWatchShortTerminalCutsDetailsBeforeState(t *testing.T) {
	model := NewWatchModelWithClock(func() time.Time { return time.Unix(0, 0) })
	model.connected = true // the longer "not running" status would wrap at this width
	model.activity = &presence.Activity{Name: "Neovim", Details: "also: lazygit, htop, btop, and ncdu", State: "📁 website"}
	for height, want := range map[int][]string{
		6: {"Neovim"},
		7: {"Neovim", "📁 website"},
		8: {"Neovim", "also: lazygit, htop,", "📁 website"},
		9: {"Neovim", "also: lazygit, htop,", "btop, and ncdu", "📁 website"},
	} {
		updated, _ := model.Update(tea.WindowSizeMsg{Width: 26, Height: height})
		var got []string
		for _, line := range strings.Split(updated.(WatchModel).View(), "\n") {
			if text, ok := strings.CutPrefix(line, "│"); ok {
				got = append(got, strings.TrimSpace(strings.TrimSuffix(text, "│")))
			}
		}
		if len(got) < len(want) || strings.Join(got[len(got)-len(want):], "\n") != strings.Join(want, "\n") {
			t.Errorf("height %d: card ends %q, want %q", height, got, want)
		}
	}
}

// The same without a frame, below 8 columns.
func TestWatchFramelessCardCutsDetailsBeforeState(t *testing.T) {
	model := NewWatchModelWithClock(func() time.Time { return time.Unix(0, 0) })
	model.connected = true
	model.activity = &presence.Activity{Name: "Neovim", Details: "one two three four", State: "📁 web"}
	for height, want := range map[int]string{
		9:  "Neovim \n…\nq quit",
		10: "Neovim \n📁 web \n…\nq quit",
		11: "Neovim \none two\n📁 web \n…\nq quit",
		12: "Neovim \none two\nthree  \nfour   \n📁 web \nq quit",
	} {
		updated, _ := model.Update(tea.WindowSizeMsg{Width: 7, Height: height})
		if got := updated.(WatchModel).View(); !strings.HasSuffix(got, want) {
			t.Errorf("height %d:\n%s\nwant the end:\n%s", height, got, want)
		}
	}
}

func TestWatchBannerShowsItsReason(t *testing.T) {
	const warning = `config reload failed; keeping last-good behavior: scan_interval: invalid duration "5": time: missing unit in duration "5"`
	for _, width := range []int{80, 60, 40} {
		model := NewWatchModelWithClock(func() time.Time { return time.Unix(0, 0) })
		model.SetWarning(warning)
		updated, _ := model.Update(tea.WindowSizeMsg{Width: width, Height: 24})
		screen := truncateBlock(updated.(WatchModel).View(), width) // the terminal edge
		if got := strings.Join(strings.Fields(screen), " "); !strings.Contains(got, warning) {
			t.Errorf("%d columns: banner lost its reason:\n%s", width, screen)
		}
	}
}

func TestWatchViewWithoutSizeIsUnwrapped(t *testing.T) {
	model := NewWatchModelWithClock(func() time.Time { return time.Unix(0, 0) })
	model.SetWarning(strings.Repeat("long warning ", 20) + "end")
	before := model.View()
	updated, _ := model.Update(tea.WindowSizeMsg{})
	if after := updated.(WatchModel).View(); after != before || !strings.Contains(before, model.warningText+"\n\n╭") {
		t.Fatalf("view without a size:\n%s\nafter a zero size:\n%s", before, after)
	}
}
