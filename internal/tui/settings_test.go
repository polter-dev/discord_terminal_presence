package tui

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/polter-dev/discord_terminal_presence/internal/config"
	"github.com/polter-dev/discord_terminal_presence/internal/registry"
)

func TestOrderToolsByUsage(t *testing.T) {
	tools := []registry.Tool{
		{ID: "claude-code", DisplayName: "Claude Code"},
		{ID: "codex-cli", DisplayName: "Codex CLI"},
		{ID: "gemini-cli", DisplayName: "Gemini CLI"},
	}
	gotTools := OrderToolsByUsage(tools, []string{"gemini-cli", "missing"})
	got := []string{gotTools[0].ID, gotTools[1].ID, gotTools[2].ID}
	want := []string{"gemini-cli", "claude-code", "codex-cli"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("OrderToolsByUsage ids = %#v, want %#v", got, want)
	}
}

func TestModelTogglePinAndSave(t *testing.T) {
	var saved config.Config
	model := NewSettingsModel(config.Default(), []registry.Tool{
		{ID: "claude-code", DisplayName: "Claude Code"},
		{ID: "codex-cli", DisplayName: "Codex CLI"},
	}, []string{"codex-cli"}, func(cfg config.Config) error {
		saved = cfg
		return nil
	}, nil)

	model = openCategory(t, model, "Global")
	updated, _ := model.Update(key(" "))
	model = updated.(Model)
	if model.Config().Enabled {
		t.Fatal("enabled should toggle off")
	}

	updated, _ = model.Update(key("left"))
	model = updated.(Model)
	model = openCategory(t, model, "Pin Specific Tool")
	updated, _ = model.Update(key("enter"))
	model = updated.(Model)
	if got := len(model.columns); got != 3 {
		t.Fatalf("pin drill-down columns = %d, want 3", got)
	}
	updated, _ = model.Update(key("enter"))
	model = updated.(Model)
	if model.Config().Pin != "codex-cli" {
		t.Fatalf("pin = %q, want codex-cli", model.Config().Pin)
	}

	updated, _ = model.Update(key("esc"))
	model = updated.(Model)
	updated, cmd := model.Update(key("s"))
	model = updated.(Model)
	if cmd == nil {
		t.Fatal("save shortcut should return a command")
	}
	updated, _ = model.Update(cmd())
	model = updated.(Model)
	if !model.Saved() {
		t.Fatal("model should report saved")
	}
	if saved.Enabled || saved.Pin != "codex-cli" {
		t.Fatalf("saved config = %#v", saved)
	}
}

func TestSettingsViewSanitizesExternallyDerivedRowsAndStatus(t *testing.T) {
	const (
		osc52 = "\x1b]52;c;Y2xpcGJvYXJk\x07"
		erase = "\x1b[2J"
	)
	model := NewSettingsModel(config.Default(), []registry.Tool{
		{ID: "custom-tool", DisplayName: "Custom" + osc52 + " Tool"},
		{ID: "fallback-" + erase + "tool"},
	}, nil, nil, nil)
	model = openCategory(t, model, "Pin Specific Tool")
	updated, _ := model.Update(key("enter"))
	model = updated.(Model)

	view := model.View()
	for _, control := range []string{osc52, erase} {
		if strings.Contains(view, control) {
			t.Fatalf("settings row emitted terminal control sequence %q:\n%s", control, view)
		}
	}
	for _, want := range []string{"Custom Tool", "fallback-tool"} {
		if !strings.Contains(view, want) {
			t.Fatalf("settings row missing sanitized label %q:\n%s", want, view)
		}
	}

	model.err = errors.New("disk " + osc52 + "full")
	view = model.View()
	if strings.Contains(view, osc52) || !strings.Contains(view, "save failed: disk full") {
		t.Fatalf("settings error was not sanitized:\n%s", view)
	}

	model.err = nil
	model.status = "Feedback: https://example.test/" + erase + "report"
	view = model.View()
	if strings.Contains(view, erase) || !strings.Contains(view, "https://example.test/report") {
		t.Fatalf("settings status was not sanitized:\n%s", view)
	}
}

func TestModelAutomaticUpdateDefaultsOffAndTogglesOn(t *testing.T) {
	model := NewSettingsModel(config.Default(), nil, nil, nil, nil)
	if model.Config().AutoUpdate {
		t.Fatal("automatic updates should default off")
	}
	model = openCategory(t, model, "Global")
	model.columns[1].cursor = findColumnRow(t, model, 1, rowToggle, "Automatic updates")
	updated, _ := model.Update(key(" "))
	model = updated.(Model)
	if !model.Config().AutoUpdate {
		t.Fatal("automatic updates should toggle on")
	}
}

func TestModelTextEdit(t *testing.T) {
	model := NewSettingsModel(config.Default(), nil, nil, nil, nil)
	model = openCategory(t, model, "Global")
	model.columns[1].cursor = findColumnRow(t, model, 1, rowText, "Scan interval")

	updated, _ := model.Update(key("enter"))
	model = updated.(Model)
	if !strings.Contains(model.View(), "type to edit  •  enter apply  •  esc cancel") {
		t.Fatalf("editing key hints not shown:\n%s", model.View())
	}
	for _, r := range "12s" {
		updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		model = updated.(Model)
	}
	updated, _ = model.Update(key("enter"))
	model = updated.(Model)

	if model.Config().ScanInterval != "3s12s" {
		t.Fatalf("scan_interval = %q, want 3s12s", model.Config().ScanInterval)
	}
}

func TestModelRejectsInvalidDurationEditInPlace(t *testing.T) {
	// #475: typing an unparseable duration (e.g. "5" with no unit) into a
	// duration field must be rejected at commit time -- the value is not
	// applied, the editor stays open with the offending text, and an error
	// is shown -- instead of being written and locking the user out on the
	// next load.
	model := NewSettingsModel(config.Default(), nil, nil, nil, nil)
	original := model.Config().ScanInterval
	model = openCategory(t, model, "Global")
	model.columns[1].cursor = findColumnRow(t, model, 1, rowText, "Scan interval")

	updated, _ := model.Update(key("enter"))
	model = updated.(Model)
	// Clear the pre-filled value, then type the invalid "5".
	for range original {
		updated, _ = model.Update(key("backspace"))
		model = updated.(Model)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'5'}})
	model = updated.(Model)

	updated, _ = model.Update(key("enter"))
	model = updated.(Model)

	if got := model.Config().ScanInterval; got != original {
		t.Fatalf("invalid duration was applied: scan_interval = %q, want unchanged %q", got, original)
	}
	if model.editing < 0 {
		t.Fatalf("editor closed after rejecting invalid value; it must stay open for correction")
	}
	if model.editErr == nil {
		t.Fatalf("no edit error recorded for rejected value")
	}
	view := model.View()
	if !strings.Contains(view, "scan_interval") || !strings.Contains(view, "invalid duration") {
		t.Fatalf("rejection error not surfaced in view:\n%s", view)
	}
	if !strings.Contains(view, "type to edit  •  enter apply  •  esc cancel") {
		t.Fatalf("editor hints not shown; editor did not stay open:\n%s", view)
	}
}

func TestModelAcceptsValidDurationEdit(t *testing.T) {
	// The validation guard must not reject a legitimate value.
	model := NewSettingsModel(config.Default(), nil, nil, nil, nil)
	model = openCategory(t, model, "Global")
	model.columns[1].cursor = findColumnRow(t, model, 1, rowText, "Scan interval")
	updated, _ := model.Update(key("enter"))
	model = updated.(Model)
	for range model.Config().ScanInterval {
		updated, _ = model.Update(key("backspace"))
		model = updated.(Model)
	}
	for _, r := range "10s" {
		updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		model = updated.(Model)
	}
	updated, _ = model.Update(key("enter"))
	model = updated.(Model)
	if got := model.Config().ScanInterval; got != "10s" {
		t.Fatalf("valid duration not applied: scan_interval = %q, want 10s", got)
	}
	if model.editing >= 0 || model.editErr != nil {
		t.Fatalf("editor stayed open or errored on a valid value: editing=%d err=%v", model.editing, model.editErr)
	}
}

func TestModelCtrlCQuitsWhileEditingTextField(t *testing.T) {
	// #694: ctrl+c must force-quit from every text field, dropping both the
	// half-typed value and earlier unsaved changes without a save or a prompt.
	saveCalls := 0
	model := NewSettingsModel(config.Default(), nil, nil, func(config.Config) error {
		saveCalls++
		return nil
	}, nil)
	model.cfg.Enabled = !model.cfg.Enabled // unsaved change made before the edit
	before := model.Config()

	fields := 0
	for i, category := range model.columns[0].rows {
		if category.kind != rowCategory {
			continue
		}
		start := model
		start.columns = append([]settingsColumn(nil), model.columns...)
		start.columns[0].cursor = i
		updated, _ := start.Update(key("enter"))
		opened := updated.(Model)
		for j, field := range opened.columns[len(opened.columns)-1].rows {
			if field.kind != rowText {
				continue
			}
			fields++
			t.Run(category.label+"/"+field.label, func(t *testing.T) {
				editing := opened
				editing.columns = append([]settingsColumn(nil), opened.columns...)
				editing.columns[len(editing.columns)-1].cursor = j
				updated, _ := editing.Update(key("enter"))
				updated, _ = updated.(Model).Update(key("9"))
				editing = updated.(Model)
				if editing.editing < 0 {
					t.Fatal("text field did not open for editing")
				}

				updated, cmd := editing.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
				got := updated.(Model)
				if !got.quitting || cmd == nil {
					t.Fatalf("ctrl+c while editing: quitting=%v, cmd==nil?=%v, editing=%d; want an immediate quit", got.quitting, cmd == nil, got.editing)
				}
				if _, ok := cmd().(tea.QuitMsg); !ok {
					t.Fatal("ctrl+c while editing did not return tea.Quit")
				}
				if got.confirm != nil || saveCalls != 0 || !reflect.DeepEqual(got.Config(), before) {
					t.Fatalf("ctrl+c while editing prompted, saved, or applied the edit: confirm=%v saves=%d", got.confirm != nil, saveCalls)
				}
			})
		}
	}
	if fields == 0 {
		t.Fatal("no text fields found")
	}
}

func TestModelNavigationStaysInFocusedColumnAndBackClosesIt(t *testing.T) {
	model := NewSettingsModel(config.Default(), nil, nil, nil, nil)
	model = openCategory(t, model, "Global")

	updated, _ := model.Update(key("down"))
	model = updated.(Model)

	if got := model.columns[1].rows[model.columns[1].cursor]; got.kind != rowText || got.label != "Scan interval" {
		t.Fatalf("focused detail selection = %#v, want Scan interval", got)
	}
	if got := model.columns[0].rows[model.columns[0].cursor].label; got != "Global" {
		t.Fatalf("menu selection changed to %q while detail had focus", got)
	}

	updated, _ = model.Update(key("left"))
	model = updated.(Model)
	if got := len(model.columns); got != 1 {
		t.Fatalf("columns after left = %d, want 1", got)
	}
	if got := model.columns[0].rows[model.columns[0].cursor].label; got != "Global" {
		t.Fatalf("menu did not retain selected path: %q", got)
	}
}

func TestModelViewRendersMasterDetailColumnsAndFriendlyLabels(t *testing.T) {
	model := NewSettingsModel(config.Default(), []registry.Tool{
		{ID: "codex-cli", DisplayName: "Codex CLI"},
	}, nil, nil, nil)
	menuView := model.View()

	for _, want := range []string{
		"Categories & actions",
		"Global", "Display", "Privacy", "Headliner", "Pin Specific Tool",
		"Leave feedback", "Save & quit", "Quit without saving",
		"enter/space/right open or activate", "s save", "q/esc quit (asks if unsaved)", "ctrl+c force quit",
	} {
		if !strings.Contains(menuView, want) {
			t.Errorf("menu View() missing %q:\n%s", want, menuView)
		}
	}
	if strings.Contains(menuView, "Presence enabled") {
		t.Fatalf("menu View() should not render unopened details:\n%s", menuView)
	}

	model = openCategory(t, model, "Global")
	view := model.View()
	for _, want := range []string{"Global", "State / Value", "Presence enabled", "Automatic updates", "Scan interval", "› Presence enabled", "esc/left back"} {
		if !strings.Contains(view, want) {
			t.Errorf("Global detail View() missing %q:\n%s", want, view)
		}
	}
	for _, rawKey := range []string{"scan_interval", "directory_basename_only", "headliner_idle_timeout"} {
		if strings.Contains(view, rawKey) {
			t.Errorf("View() contains raw config key %q:\n%s", rawKey, view)
		}
	}
	presenceLine := lineContaining(t, view, "Presence enabled")
	scanLine := lineContaining(t, view, "Scan interval")
	if got, want := visibleColumn(presenceLine, "Presence enabled"), visibleColumn(scanLine, "Scan interval"); got != want {
		t.Errorf("setting columns are not aligned: Presence enabled at %d, Scan interval at %d", got, want)
	}
	if got, want := visibleColumn(presenceLine, "● On"), visibleColumn(scanLine, model.Config().ScanInterval); got != want {
		t.Errorf("value columns are not aligned: ● On at %d, scan interval at %d", got, want)
	}

	for category, labels := range map[string][]string{
		"Display":   {"Tool name", "Collection label"},
		"Privacy":   {"Show folder", "Folder: name only"},
		"Headliner": {"Activity switching", "Spotlight idle timeout"},
	} {
		categoryModel := NewSettingsModel(config.Default(), nil, nil, nil, nil)
		categoryModel = openCategory(t, categoryModel, category)
		categoryView := categoryModel.View()
		for _, label := range labels {
			if !strings.Contains(categoryView, label) {
				t.Errorf("%s detail View() missing %q:\n%s", category, label, categoryView)
			}
		}
	}
}

func TestModelColumnsScrollIndependentlyAndKeepFooterVisible(t *testing.T) {
	model := NewSettingsModel(config.Default(), []registry.Tool{
		{ID: "claude-code", DisplayName: "Claude Code"},
		{ID: "codex-cli", DisplayName: "Codex CLI"},
		{ID: "gemini-cli", DisplayName: "Gemini CLI"},
		{ID: "opencode", DisplayName: "OpenCode"},
	}, nil, nil, nil)

	updated, _ := model.Update(tea.WindowSizeMsg{Width: 80, Height: 12})
	model = updated.(Model)
	view := model.View()
	for _, want := range []string{"termp settings", "› Global", "s save", "q/esc quit (asks if unsaved)", "ctrl+c force quit"} {
		if !strings.Contains(view, want) {
			t.Errorf("initial View() missing %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "Quit without saving") {
		t.Errorf("initial View() should not contain the last row in a small window:\n%s", view)
	}
	if got := lipgloss.Height(view); got > 12 {
		t.Errorf("initial View() height = %d, want at most 12:\n%s", got, view)
	}

	for model.columns[0].cursor != len(model.columns[0].rows)-1 {
		updated, _ = model.Update(key("down"))
		model = updated.(Model)
	}
	view = model.View()
	for _, want := range []string{"› Quit without saving", "s save", "q/esc quit (asks if unsaved)", "ctrl+c force quit"} {
		if !strings.Contains(view, want) {
			t.Errorf("scrolled View() missing %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "Global") {
		t.Errorf("scrolled menu View() should not contain the first row:\n%s", view)
	}
	if got := lipgloss.Height(view); got > 12 {
		t.Errorf("scrolled View() height = %d, want at most 12:\n%s", got, view)
	}

	model = NewSettingsModel(model.Config(), []registry.Tool{
		{ID: "claude-code", DisplayName: "Claude Code"},
		{ID: "codex-cli", DisplayName: "Codex CLI"},
		{ID: "gemini-cli", DisplayName: "Gemini CLI"},
		{ID: "opencode", DisplayName: "OpenCode"},
	}, nil, nil, nil)
	updated, _ = model.Update(tea.WindowSizeMsg{Width: 80, Height: 12})
	model = updated.(Model)
	model = openCategory(t, model, "Pin Specific Tool")
	updated, _ = model.Update(key("enter"))
	model = updated.(Model)
	for model.columns[2].cursor != len(model.columns[2].rows)-1 {
		updated, _ = model.Update(key("down"))
		model = updated.(Model)
	}
	if model.columns[2].offset == 0 {
		t.Fatal("pin choices did not scroll independently")
	}
	if model.columns[1].offset != 0 {
		t.Fatalf("parent detail offset = %d, want 0", model.columns[1].offset)
	}
	view = model.View()
	for _, want := range []string{"› OpenCode", "Search", "esc/left back", "ctrl+c quit"} {
		if !strings.Contains(view, want) {
			t.Errorf("pin choice View() missing %q:\n%s", want, view)
		}
	}
	if got := lipgloss.Height(view); got > 12 {
		t.Errorf("pin choice View() height = %d, want at most 12:\n%s", got, view)
	}
}

func TestModelPinDrillDownAccumulatesAndBackClosesColumns(t *testing.T) {
	model := NewSettingsModel(config.Default(), []registry.Tool{
		{ID: "codex-cli", DisplayName: "Codex CLI"},
	}, nil, nil, nil)
	model = openCategory(t, model, "Pin Specific Tool")

	view := model.View()
	for _, want := range []string{"Categories & actions", "Pin Specific Tool", "Pinned tool", "None"} {
		if !strings.Contains(view, want) {
			t.Errorf("two-column pin View() missing %q:\n%s", want, view)
		}
	}
	updated, _ := model.Update(key("right"))
	model = updated.(Model)
	if got := len(model.columns); got != 3 {
		t.Fatalf("columns after pin drill-down = %d, want 3", got)
	}
	view = model.View()
	for _, want := range []string{"Categories & actions", "› Pin Specific Tool", "› Pinned tool", "Choose a tool", "Search", "type to search tools…", "› Codex CLI"} {
		if !strings.Contains(view, want) {
			t.Errorf("three-column pin View() missing %q:\n%s", want, view)
		}
	}

	updated, _ = model.Update(key("esc"))
	model = updated.(Model)
	if got := len(model.columns); got != 2 {
		t.Fatalf("columns after esc = %d, want 2", got)
	}
	updated, _ = model.Update(key("left"))
	model = updated.(Model)
	if got := len(model.columns); got != 1 {
		t.Fatalf("columns after left = %d, want 1", got)
	}
}

func TestModelEmptyPinChoicesHaveExplicitStateAndAccurateFooter(t *testing.T) {
	model := NewSettingsModel(config.Default(), nil, nil, nil, nil)
	model = openCategory(t, model, "Pin Specific Tool")
	updated, _ := model.Update(key("enter"))
	model = updated.(Model)

	view := model.View()
	for _, want := range []string{"no tools available", "type to search", "esc/left back", "ctrl+c quit"} {
		if !strings.Contains(view, want) {
			t.Fatalf("empty pin choice View() missing %q:\n%s", want, view)
		}
	}
}

func TestModelPinSearchIsBoundedFuzzyAndAliasAware(t *testing.T) {
	tools := []registry.Tool{
		{ID: "claude-code", DisplayName: "Claude Code", Match: registry.MatchSpec{Name: "claude"}},
		{ID: "codex-cli", DisplayName: "Codex CLI", Match: registry.MatchSpec{Name: "codex"}},
		{ID: "gemini-cli", DisplayName: "Gemini CLI", Match: registry.MatchSpec{Name: "gemini"}},
		{ID: "helix", DisplayName: "Helix", Match: registry.MatchSpec{Name: "hx"}},
		{ID: "lazygit", DisplayName: "lazygit", Match: registry.MatchSpec{Name: "lazygit"}},
		{ID: "neovim", DisplayName: "Neovim", Match: registry.MatchSpec{Name: "nvim"}},
		{ID: "ollama", DisplayName: "Ollama", Match: registry.MatchSpec{Name: "ollama"}},
		{ID: "tmux", DisplayName: "tmux", Match: registry.MatchSpec{Name: "tmux"}},
	}

	openSearch := func() Model {
		model := NewSettingsModel(config.Default(), tools, []string{"tmux", "claude-code"}, nil, nil)
		model = openCategory(t, model, "Pin Specific Tool")
		updated, _ := model.Update(key("enter"))
		return updated.(Model)
	}

	model := openSearch()
	if got := len(model.columns[2].rows); got != maxPinResults {
		t.Fatalf("default pin results = %d, want bounded %d", got, maxPinResults)
	}
	if got := model.columns[2].rows[0].id; got != "tmux" {
		t.Fatalf("first default result = %q, want usage-ranked tmux", got)
	}
	if strings.Contains(model.View(), "Neovim") || strings.Contains(model.View(), "Ollama") {
		t.Fatalf("default search rendered more than the bounded result set:\n%s", model.View())
	}

	model = typeSearch(t, openSearch(), "cluade")
	if got := resultIDs(model); !reflect.DeepEqual(got, []string{"claude-code"}) {
		t.Fatalf("typo-tolerant results = %#v, want Claude Code", got)
	}
	updated, _ := model.Update(key("enter"))
	model = updated.(Model)
	if got := model.Config().Pin; got != "claude-code" {
		t.Fatalf("pin after fuzzy result selection = %q, want claude-code", got)
	}

	model = typeSearch(t, openSearch(), "hx")
	if got := resultIDs(model); !reflect.DeepEqual(got, []string{"helix"}) {
		t.Fatalf("process-alias results = %#v, want helix", got)
	}

	model = typeSearch(t, openSearch(), "zzzzzz")
	if got := len(model.columns[2].rows); got != 0 {
		t.Fatalf("no-match results = %d, want 0", got)
	}
	if want := `no tools match "zzzzzz"`; !strings.Contains(model.View(), want) {
		t.Fatalf("no-match View() missing %q:\n%s", want, model.View())
	}
}

// #697: typo matches outranked subsequence matches, and the six "* CLI" tools then
// filled every result row.
func TestModelPinSearchRanksMatchTiers(t *testing.T) {
	builtins, err := registry.New()
	if err != nil {
		t.Fatal(err)
	}
	tiers := []registry.Tool{ // worst tier first, so list order cannot produce the ranking
		{ID: "typo", DisplayName: "nvum"},
		{ID: "subsequence", DisplayName: "nxvxixmxx"},
		{ID: "substring", DisplayName: "xnvim"},
		{ID: "prefix", DisplayName: "nvimabcdefghijklmnop"},
		{ID: "exact", DisplayName: "nvim"},
	}
	ties := []registry.Tool{
		{ID: "a", DisplayName: "nvima"},
		{ID: "b", DisplayName: "nvimb"},
	}
	open := func(tools []registry.Tool, usage []string, query string) Model {
		model := NewSettingsModel(config.Default(), tools, usage, nil, nil)
		model = openCategory(t, model, "Pin Specific Tool")
		updated, _ := model.Update(key("enter"))
		return typeSearch(t, updated.(Model), query)
	}

	for _, tc := range []struct {
		name, query, label, pin string
	}{
		{"subsequence pgcli", "pcli", "pgcli", "pgcli"},
		{"subsequence mycli", "mcli", "mycli", "mycli"},
		{"exact name", "tmux", "tmux", "tmux"},
		{"prefix", "neov", "Neovim", "nvim"},
		{"mid-word", "eovi", "Neovim", "nvim"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := open(builtins.Tools(), nil, tc.query)
			if view := model.View(); !strings.Contains(view, "› "+tc.label) {
				t.Fatalf("search %q results = %v, want %q highlighted:\n%s", tc.query, resultIDs(model), tc.label, view)
			}
			updated, _ := model.Update(key("enter"))
			if got := updated.(Model).Config().Pin; got != tc.pin {
				t.Fatalf("enter pinned %q, want highlighted %q", got, tc.pin)
			}
		})
	}

	t.Run("every tier in order", func(t *testing.T) {
		want := []string{"exact", "prefix", "substring", "subsequence", "typo"}
		if got := resultIDs(open(tiers, nil, "nvim")); !reflect.DeepEqual(got, want) {
			t.Fatalf("results = %v, want %v", got, want)
		}
	})

	t.Run("long prefix beats substring", func(t *testing.T) {
		tools := []registry.Tool{{ID: "neovim", DisplayName: "neovim"}, {ID: "elasticsearch", DisplayName: "elasticsearch"}}
		want := []string{"elasticsearch", "neovim"}
		if got := resultIDs(open(tools, nil, "e")); !reflect.DeepEqual(got, want) {
			t.Fatalf("results = %v, want %v", got, want)
		}
	})

	t.Run("equal scores keep usage order", func(t *testing.T) {
		want := []string{"b", "a"}
		if got := resultIDs(open(ties, []string{"b"}, "nvim")); !reflect.DeepEqual(got, want) {
			t.Fatalf("results = %v, want %v", got, want)
		}
	})

	t.Run("punctuation only matches nothing", func(t *testing.T) {
		model := open(builtins.Tools(), nil, "---")
		if got := resultIDs(model); len(got) != 0 || !strings.Contains(model.View(), `no tools match "---"`) {
			t.Fatalf("results = %v, want the no-match row:\n%s", got, model.View())
		}
		updated, _ := model.Update(key("enter"))
		if got := updated.(Model).Config().Pin; got != "" {
			t.Fatalf("enter on no match pinned %q", got)
		}
	})
}

// #739: the typo limit counted UTF-8 bytes, so a two-character query was allowed enough
// edits to match any short name.
func TestModelPinSearchTypoLimitCountsCharacters(t *testing.T) {
	builtins, err := registry.New()
	if err != nil {
		t.Fatal(err)
	}
	tools := append(builtins.Tools(), registry.Tool{ID: "custom", DisplayName: "日本語"})

	for _, tc := range []struct {
		name, query string
		want        []string
	}{
		{"two characters, no match", "設定", []string{}},
		{"three characters, exact", "日本語", []string{"custom"}},
		{"three characters, one typo", "日本吾", []string{"custom"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := NewSettingsModel(config.Default(), tools, nil, nil, nil)
			model = openCategory(t, model, "Pin Specific Tool")
			updated, _ := model.Update(key("enter"))
			model = typeSearch(t, updated.(Model), tc.query)
			if got := resultIDs(model); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("search %q results = %v, want %v", tc.query, got, tc.want)
			}
		})
	}
}

func TestModelViewNeverExceedsNarrowTerminalWidth(t *testing.T) {
	tools := []registry.Tool{
		{ID: "claude-code", DisplayName: "Claude Code", Match: registry.MatchSpec{Name: "claude"}},
		{ID: "codex-cli", DisplayName: "Codex CLI", Match: registry.MatchSpec{Name: "codex"}},
	}
	for _, width := range []int{40, 60} {
		t.Run(fmt.Sprintf("width_%d", width), func(t *testing.T) {
			models := []Model{NewSettingsModel(config.Default(), tools, nil, nil, nil)}
			settings := openCategory(t, NewSettingsModel(config.Default(), tools, nil, nil, nil), "Global")
			models = append(models, settings)
			search := openCategory(t, NewSettingsModel(config.Default(), tools, nil, nil, nil), "Pin Specific Tool")
			updated, _ := search.Update(key("enter"))
			search = typeSearch(t, updated.(Model), "zzzzzz")
			models = append(models, search)

			for _, model := range models {
				updated, _ := model.Update(tea.WindowSizeMsg{Width: width, Height: 24})
				view := updated.(Model).View()
				for lineNumber, line := range strings.Split(view, "\n") {
					if got := lipgloss.Width(line); got > width {
						t.Fatalf("line %d width = %d, terminal width = %d:\n%s", lineNumber+1, got, width, view)
					}
				}
			}
		})
	}
}

func TestModelMenuSaveAndQuitActions(t *testing.T) {
	t.Run("save opens yes-defaulted confirmation and yes saves and quits", func(t *testing.T) {
		saveCalls := 0
		model := NewSettingsModel(config.Default(), nil, nil, func(config.Config) error {
			saveCalls++
			return nil
		}, nil)
		model.columns[0].cursor = findColumnRow(t, model, 0, rowSave, "Save & quit")

		updated, cmd := model.Update(key("enter"))
		model = updated.(Model)
		if cmd != nil || model.quitting || saveCalls != 0 {
			t.Fatal("selecting save should open confirmation without acting")
		}
		if model.confirm == nil || model.confirm.Highlighted() != ConfirmYes {
			t.Fatal("save confirmation should default to YES")
		}
		if !strings.Contains(model.View(), "Save changes and quit?") {
			t.Fatalf("save confirmation not rendered:\n%s", model.View())
		}

		updated, cmd = model.Update(key("enter"))
		model = updated.(Model)
		if cmd == nil || model.quitting || saveCalls != 0 || model.Saved() {
			t.Fatal("confirming save should start an asynchronous save")
		}
		updated, quitCmd := model.Update(cmd())
		model = updated.(Model)
		if quitCmd == nil || !model.quitting || saveCalls != 1 || !model.Saved() {
			t.Fatal("successful save result should mark saved and quit")
		}
	})

	t.Run("save no and back return without saving", func(t *testing.T) {
		for _, dismiss := range []string{"no", "backspace", "esc"} {
			t.Run(dismiss, func(t *testing.T) {
				saveCalls := 0
				model := NewSettingsModel(config.Default(), nil, nil, func(config.Config) error {
					saveCalls++
					return nil
				}, nil)
				model.columns[0].cursor = findColumnRow(t, model, 0, rowSave, "Save & quit")
				updated, _ := model.Update(key("enter"))
				model = updated.(Model)

				if dismiss == "no" {
					updated, _ = model.Update(key("right"))
					model = updated.(Model)
					updated, _ = model.Update(key("enter"))
				} else {
					updated, _ = model.Update(key("backspace"))
				}
				model = updated.(Model)
				if model.confirm != nil || model.quitting || saveCalls != 0 {
					t.Fatal("dismissing save confirmation should return without acting")
				}
			})
		}
	})

	t.Run("save failure remains open after confirmation", func(t *testing.T) {
		model := NewSettingsModel(config.Default(), nil, nil, func(config.Config) error {
			return errors.New("disk full")
		}, nil)
		model.columns[0].cursor = findColumnRow(t, model, 0, rowSave, "Save & quit")

		updated, _ := model.Update(key("enter"))
		model = updated.(Model)
		updated, cmd := model.Update(key("enter"))
		model = updated.(Model)
		if cmd == nil || model.quitting {
			t.Fatal("confirmed save should return a command without quitting yet")
		}
		updated, quitCmd := model.Update(cmd())
		model = updated.(Model)
		if quitCmd != nil || model.quitting {
			t.Fatal("failed save result should not quit")
		}
		if model.Err() == nil || !strings.Contains(model.View(), "save failed: disk full") {
			t.Fatalf("failed save did not remain visible:\n%s", model.View())
		}
	})

	t.Run("discard opens no-defaulted confirmation and yes quits without saving", func(t *testing.T) {
		saved := false
		model := NewSettingsModel(config.Default(), nil, nil, func(config.Config) error {
			saved = true
			return nil
		}, nil)
		model.columns[0].cursor = findColumnRow(t, model, 0, rowQuit, "Quit without saving")

		updated, cmd := model.Update(key("enter"))
		model = updated.(Model)
		if cmd != nil || model.quitting || saved {
			t.Fatal("selecting discard should open confirmation without acting")
		}
		if model.confirm == nil || model.confirm.Highlighted() != ConfirmNo {
			t.Fatal("discard confirmation should default to NO")
		}
		if !strings.Contains(model.View(), "Discard changes and quit?") {
			t.Fatalf("discard confirmation not rendered:\n%s", model.View())
		}

		updated, _ = model.Update(key("left"))
		model = updated.(Model)
		updated, cmd = model.Update(key("enter"))
		model = updated.(Model)
		if cmd == nil || !model.quitting {
			t.Fatal("confirming discard should quit")
		}
		if saved {
			t.Fatal("quit without saving called save")
		}
	})

	t.Run("discard no and back return without quitting", func(t *testing.T) {
		for _, dismiss := range []string{"no", "backspace", "esc"} {
			t.Run(dismiss, func(t *testing.T) {
				model := NewSettingsModel(config.Default(), nil, nil, nil, nil)
				model.columns[0].cursor = findColumnRow(t, model, 0, rowQuit, "Quit without saving")
				updated, _ := model.Update(key("enter"))
				model = updated.(Model)

				if dismiss == "no" {
					updated, _ = model.Update(key("enter"))
				} else {
					updated, _ = model.Update(key("backspace"))
				}
				model = updated.(Model)
				if model.confirm != nil || model.quitting {
					t.Fatal("dismissing discard confirmation should return without quitting")
				}
			})
		}
	})
}

func TestModelKeyboardQuitProtectsUnsavedChanges(t *testing.T) {
	dirtyModel := func(t *testing.T, save SaveFunc) Model {
		t.Helper()
		model := NewSettingsModel(config.Default(), nil, nil, save, nil)
		model = openCategory(t, model, "Global")
		model.columns[1].cursor = findColumnRow(t, model, 1, rowToggle, "Presence enabled")
		updated, _ := model.Update(key(" "))
		model = updated.(Model)
		if !model.dirty() {
			t.Fatal("changed model should be dirty")
		}
		updated, _ = model.Update(key("esc"))
		model = updated.(Model)
		if len(model.columns) != 1 || model.confirm != nil || model.quitting {
			t.Fatal("Esc on a dirty sub-column should close it without confirming or quitting")
		}
		return model
	}

	for _, quitKey := range []string{"q", "esc"} {
		t.Run("dirty "+quitKey+" offers save discard and cancel", func(t *testing.T) {
			saveCalls := 0
			model := dirtyModel(t, func(config.Config) error {
				saveCalls++
				return nil
			})

			updated, cmd := model.Update(key(quitKey))
			model = updated.(Model)
			if cmd != nil || model.quitting || model.confirm == nil {
				t.Fatalf("dirty %s should open a confirmation without quitting", quitKey)
			}
			if model.confirmAction != rowDirtyQuit || model.confirm.Highlighted() != ConfirmYes {
				t.Fatalf("dirty %s confirmation = action %v, highlight %v; want dirty quit, YES", quitKey, model.confirmAction, model.confirm.Highlighted())
			}
			if !strings.Contains(model.View(), "Save changes before quitting?") {
				t.Fatalf("dirty %s confirmation not rendered:\n%s", quitKey, model.View())
			}

			updated, _ = model.Update(key("esc"))
			model = updated.(Model)
			if model.confirm != nil || model.quitting || saveCalls != 0 {
				t.Fatalf("canceling dirty %s should return without saving or quitting", quitKey)
			}

			updated, _ = model.Update(key(quitKey))
			model = updated.(Model)
			updated, _ = model.Update(key("right"))
			model = updated.(Model)
			updated, cmd = model.Update(key("enter"))
			model = updated.(Model)
			if cmd != nil || model.quitting || model.confirm == nil {
				t.Fatalf("declining save after dirty %s should offer discard without quitting", quitKey)
			}
			if model.confirmAction != rowQuit || model.confirm.Highlighted() != ConfirmNo {
				t.Fatalf("dirty %s discard confirmation = action %v, highlight %v; want quit, NO", quitKey, model.confirmAction, model.confirm.Highlighted())
			}
			if !strings.Contains(model.View(), "Discard changes and quit?") {
				t.Fatalf("dirty %s discard confirmation not rendered:\n%s", quitKey, model.View())
			}
			updated, _ = model.Update(key("left"))
			model = updated.(Model)
			updated, cmd = model.Update(key("enter"))
			model = updated.(Model)
			if cmd == nil || !model.quitting || saveCalls != 0 {
				t.Fatalf("discarding after dirty %s should quit without saving", quitKey)
			}
		})
	}

	t.Run("save persists before quitting", func(t *testing.T) {
		saveCalls := 0
		model := dirtyModel(t, func(config.Config) error {
			saveCalls++
			return nil
		})
		updated, _ := model.Update(key("q"))
		model = updated.(Model)
		updated, saveCmd := model.Update(key("enter"))
		model = updated.(Model)
		if saveCmd == nil || model.quitting || saveCalls != 0 {
			t.Fatal("choosing save should start an asynchronous save before quitting")
		}
		updated, quitCmd := model.Update(saveCmd())
		model = updated.(Model)
		if quitCmd == nil || !model.quitting || saveCalls != 1 || model.dirty() {
			t.Fatal("successful guarded save should clear dirty state and quit")
		}
	})

	t.Run("ctrl+c remains unconditional", func(t *testing.T) {
		model := dirtyModel(t, nil)
		updated, cmd := model.Update(key("ctrl+c"))
		model = updated.(Model)
		if cmd == nil || !model.quitting || model.confirm != nil {
			t.Fatal("ctrl+c should quit a dirty model immediately without confirmation")
		}
	})

	for _, quitKey := range []string{"q", "esc"} {
		t.Run("clean "+quitKey+" quits immediately", func(t *testing.T) {
			model := NewSettingsModel(config.Default(), nil, nil, nil, nil)
			updated, cmd := model.Update(key(quitKey))
			model = updated.(Model)
			if cmd == nil || !model.quitting || model.confirm != nil {
				t.Fatalf("clean %s should quit immediately without confirmation", quitKey)
			}
		})
	}
}

func TestModelNarrowWidthDropsWholeLeftColumnsAndStaysGlyphSafe(t *testing.T) {
	model := NewSettingsModel(config.Default(), []registry.Tool{
		{ID: "wide", DisplayName: "界界界 Tool"},
	}, nil, nil, nil)
	model = openCategory(t, model, "Pin Specific Tool")
	updated, _ := model.Update(key("enter"))
	model = updated.(Model)

	parentAndFocusedWidth := lipgloss.Width(model.settingsTable(1)) + 1 + lipgloss.Width(model.settingsTable(2))
	model.width = parentAndFocusedWidth
	view := model.columnsView()
	if strings.Contains(view, "Categories & actions") {
		t.Fatalf("narrow View() retained the leftmost column:\n%s", view)
	}
	for _, want := range []string{"Pin Specific Tool", "Choose a tool"} {
		if !strings.Contains(view, want) {
			t.Errorf("narrow View() missing %q:\n%s", want, view)
		}
	}
	if got := lipgloss.Width(view); got > model.width {
		t.Fatalf("narrow columns width = %d, terminal width = %d:\n%s", got, model.width, view)
	}

	model.width = 7
	view = model.columnsView()
	if strings.Contains(view, "Pin Specific Tool") {
		t.Fatalf("very narrow View() retained the parent column:\n%s", view)
	}
	if got := lipgloss.Width(view); got > model.width {
		t.Fatalf("very narrow column width = %d, terminal width = %d:\n%s", got, model.width, view)
	}
	if !utf8.ValidString(view) || strings.ContainsRune(view, utf8.RuneError) {
		t.Fatalf("very narrow View() split a glyph: %q", view)
	}
}

func TestModelLeaveFeedbackOpensConfiguredURL(t *testing.T) {
	cfg := config.Default()
	cfg.FeedbackURL = "https://example.test/feedback-form"
	var opened string
	model := NewSettingsModel(cfg, nil, nil, nil, func(url string) error {
		opened = url
		return nil
	})
	model.columns[0].cursor = findColumnRow(t, model, 0, rowLink, "Leave feedback")

	updated, cmd := model.Update(key("enter"))
	model = updated.(Model)
	if cmd == nil {
		t.Fatal("feedback action should return a command")
	}
	updated, _ = model.Update(cmd())
	model = updated.(Model)

	if opened != cfg.FeedbackURL {
		t.Fatalf("opened URL = %q, want %q", opened, cfg.FeedbackURL)
	}
	if !strings.Contains(model.View(), "Opened feedback in your browser") {
		t.Fatalf("view did not show success status:\n%s", model.View())
	}
}

func TestModelLeaveFeedbackRejectsUnsafeURLBeforeOpener(t *testing.T) {
	cfg := config.Default()
	cfg.FeedbackURL = "file:///Applications/Malicious.app"
	called := false
	model := NewSettingsModel(cfg, nil, nil, nil, func(string) error {
		called = true
		return nil
	})
	model.columns[0].cursor = findColumnRow(t, model, 0, rowLink, "Leave feedback")

	updated, cmd := model.Update(key("enter"))
	model = updated.(Model)
	if cmd == nil {
		t.Fatal("feedback action should return a command")
	}
	updated, _ = model.Update(cmd())
	model = updated.(Model)

	if called {
		t.Fatal("unsafe feedback URL reached platform opener")
	}
	if !strings.Contains(model.status, cfg.FeedbackURL) {
		t.Fatalf("feedback status = %q, want rejected URL", model.status)
	}
}

func TestModelLeaveFeedbackFailureShowsURL(t *testing.T) {
	cfg := config.Default()
	cfg.FeedbackURL = ""
	model := NewSettingsModel(cfg, nil, nil, nil, func(url string) error {
		return errors.New("no opener")
	})
	model.columns[0].cursor = findColumnRow(t, model, 0, rowLink, "Leave feedback")

	updated, cmd := model.Update(key("enter"))
	model = updated.(Model)
	if cmd == nil {
		t.Fatal("feedback action should return a command")
	}
	updated, _ = model.Update(cmd())
	model = updated.(Model)

	want := "Feedback: " + config.DefaultFeedbackURL
	if !strings.Contains(model.View(), want) {
		t.Fatalf("view did not show fallback URL %q:\n%s", want, model.View())
	}
}

func TestModelSlowCallbacksRunInCommandsAndResultsDriveState(t *testing.T) {
	t.Run("save", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		model := NewSettingsModel(config.Default(), nil, nil, func(config.Config) error {
			close(started)
			<-release
			return nil
		}, nil)

		before := time.Now()
		updated, cmd := model.Update(key("s"))
		model = updated.(Model)
		if cmd == nil || time.Since(before) > time.Second {
			t.Fatal("save Update blocked instead of returning a command")
		}
		select {
		case <-started:
			t.Fatal("save callback ran during Update")
		default:
		}
		if !model.saving || !strings.Contains(model.View(), "Saving…") {
			t.Fatalf("save in-flight state not rendered:\n%s", model.View())
		}
		if _, duplicate := model.Update(key("s")); duplicate != nil {
			t.Fatal("duplicate save should be disabled while saving")
		}

		result := make(chan tea.Msg, 1)
		go func() { result <- cmd() }()
		<-started
		close(release)
		updated, _ = model.Update(<-result)
		model = updated.(Model)
		if model.saving || !model.Saved() || model.Err() != nil {
			t.Fatalf("save result state = saving:%t saved:%t err:%v", model.saving, model.Saved(), model.Err())
		}
	})

	t.Run("open URL", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		model := NewSettingsModel(config.Default(), nil, nil, nil, func(string) error {
			close(started)
			<-release
			return nil
		})
		model.columns[0].cursor = findColumnRow(t, model, 0, rowLink, "Leave feedback")

		updated, cmd := model.Update(key("enter"))
		model = updated.(Model)
		if cmd == nil {
			t.Fatal("open URL Update did not return a command")
		}
		select {
		case <-started:
			t.Fatal("open URL callback ran during Update")
		default:
		}
		if !model.openingURL || !strings.Contains(model.View(), "Opening…") {
			t.Fatalf("open URL in-flight state not rendered:\n%s", model.View())
		}
		if _, duplicate := model.Update(key("enter")); duplicate != nil {
			t.Fatal("duplicate open URL should be disabled while opening")
		}

		result := make(chan tea.Msg, 1)
		go func() { result <- cmd() }()
		<-started
		close(release)
		updated, _ = model.Update(<-result)
		model = updated.(Model)
		if model.openingURL || !strings.Contains(model.View(), "Opened feedback in your browser") {
			t.Fatalf("open URL result not reflected:\n%s", model.View())
		}
	})
}

func TestModelSaveResultTracksSavedSnapshot(t *testing.T) {
	t.Run("edit during save remains unsaved", func(t *testing.T) {
		model := NewSettingsModel(config.Default(), nil, nil, func(config.Config) error {
			return nil
		}, nil)
		updated, cmd := model.startSave(false)
		model = updated.(Model)
		result := cmd().(settingsSaveResultMsg)

		model = openCategory(t, model, "Global")
		model.columns[1].cursor = findColumnRow(t, model, 1, rowToggle, "Automatic updates")
		updated, _ = model.Update(key(" "))
		model = updated.(Model)

		updated, _ = model.Update(result)
		model = updated.(Model)
		if model.Saved() {
			t.Fatal("model should not report a concurrent edit as saved")
		}
		if model.saving {
			t.Fatal("model should leave saving state after the save result")
		}
	})

	t.Run("unchanged config is saved", func(t *testing.T) {
		model := NewSettingsModel(config.Default(), nil, nil, func(config.Config) error {
			return nil
		}, nil)
		updated, cmd := model.startSave(false)
		model = updated.(Model)

		updated, _ = model.Update(cmd())
		model = updated.(Model)
		if !model.Saved() {
			t.Fatal("model should report an unchanged config as saved")
		}
	})

	t.Run("quit resaves a concurrent edit", func(t *testing.T) {
		var saved []config.Config
		model := NewSettingsModel(config.Default(), nil, nil, func(cfg config.Config) error {
			saved = append(saved, cfg)
			return nil
		}, nil)
		updated, cmd := model.startSave(true)
		model = updated.(Model)
		result := cmd()

		model = openCategory(t, model, "Global")
		model.columns[1].cursor = findColumnRow(t, model, 1, rowToggle, "Automatic updates")
		updated, _ = model.Update(key(" "))
		model = updated.(Model)

		updated, resave := model.Update(result)
		model = updated.(Model)
		if resave == nil || model.quitting || !model.saving || model.Saved() {
			t.Fatal("quit with a concurrent edit should start another save before quitting")
		}
		if len(saved) != 1 || saved[0].AutoUpdate {
			t.Fatalf("first saved snapshots = %#v, want original config only", saved)
		}

		updated, quit := model.Update(resave())
		model = updated.(Model)
		if quit == nil || !model.quitting || !model.Saved() {
			t.Fatal("quit should proceed after the current config is saved")
		}
		if len(saved) != 2 || !saved[1].AutoUpdate {
			t.Fatalf("saved snapshots = %#v, want concurrent edit in second save", saved)
		}
	})
}

func TestSetupModelEnablingAutostartInstalls(t *testing.T) {
	var saved config.Config
	var installedExe string
	cfg := config.Default()
	cfg.StartAtLogin = false
	model := NewSetupModel(cfg, func(cfg config.Config) (string, error) {
		saved = cfg
		return "/tmp/config.toml", nil
	}, func(exe string) error {
		installedExe = exe
		return nil
	}, nil, func() (string, error) {
		return "/usr/local/bin/termp", nil
	})

	if model.step != 0 || !strings.Contains(model.View(), "Question") || strings.Contains(model.View(), "Pick the defaults") {
		t.Fatalf("setup should open directly on choices:\n%s", model.View())
	}
	if strings.Contains(model.View(), "What is this?") {
		t.Fatalf("setup choices still expose CTA setting:\n%s", model.View())
	}
	updated, _ := model.Update(key(" "))
	model = updated.(SetupModel)
	updated, _ = model.Update(key("enter"))
	model = updated.(SetupModel)
	if model.step != 1 || model.Applied() {
		t.Fatalf("enter should open confirmation without applying: step=%d applied=%t", model.step, model.Applied())
	}
	updated, cmd := model.Update(key("enter"))
	model = updated.(SetupModel)
	if cmd == nil {
		t.Fatal("confirmed setup should return a command")
	}
	updated, _ = model.Update(cmd())
	model = updated.(SetupModel)

	if !model.Applied() {
		t.Fatal("setup should be applied")
	}
	if installedExe != "/usr/local/bin/termp" {
		t.Fatalf("installed exe = %q", installedExe)
	}
	if saved.Privacy.ShowDirectory {
		t.Fatal("default setup should keep directory display disabled")
	}
	if saved.AutoUpdate {
		t.Fatal("default setup should keep automatic updates disabled")
	}
	if !saved.CTA.Enabled {
		t.Fatal("default setup should keep CTA enabled")
	}
	if !strings.Contains(model.View(), "Setup applied") {
		t.Fatalf("summary not shown:\n%s", model.View())
	}
}

func TestSetupModelAutostartOptOutSkipsInstallAndSavesChoices(t *testing.T) {
	var saved config.Config
	installed := false
	model := NewSetupModel(config.Default(), func(cfg config.Config) (string, error) {
		saved = cfg
		return "/tmp/config.toml", nil
	}, func(exe string) error {
		installed = true
		return nil
	}, nil, func() (string, error) {
		return "/usr/local/bin/termp", nil
	})

	updated, _ := model.Update(key(" "))
	model = updated.(SetupModel)
	updated, _ = model.Update(key("down"))
	model = updated.(SetupModel)
	updated, _ = model.Update(key("down"))
	model = updated.(SetupModel)
	updated, _ = model.Update(key(" "))
	model = updated.(SetupModel)
	updated, _ = model.Update(key("down"))
	model = updated.(SetupModel)
	if !model.setupActionFocused() {
		t.Fatal("Apply button should be focused after moving past all choices")
	}
	if !strings.Contains(model.View(), "› Apply") {
		t.Fatalf("focused Apply button is not visibly selected:\n%s", model.View())
	}
	updated, _ = model.Update(key(" "))
	model = updated.(SetupModel)
	if model.step != 1 {
		t.Fatalf("space on Apply moved to step %d, want 1", model.step)
	}
	updated, cmd := model.Update(key("enter"))
	model = updated.(SetupModel)
	if cmd == nil {
		t.Fatal("confirmed setup should return a command")
	}
	updated, _ = model.Update(cmd())
	model = updated.(SetupModel)

	if installed {
		t.Fatal("install should be skipped when autostart is disabled")
	}
	if !saved.Privacy.ShowDirectory {
		t.Fatal("show_directory choice should be saved")
	}
	if !saved.CTA.Enabled {
		t.Fatal("setup should preserve the default CTA setting")
	}
}

func TestSetupModelDisablingExistingAutostartUninstallsAndReportsResult(t *testing.T) {
	cfg := config.Default()
	cfg.StartAtLogin = true
	installCalls := 0
	uninstallCalls := 0
	var saved config.Config
	model := NewSetupModel(cfg, func(next config.Config) (string, error) {
		saved = next
		return "/tmp/config.toml", nil
	}, func(string) error {
		installCalls++
		return nil
	}, func() error {
		uninstallCalls++
		return nil
	}, func() (string, error) {
		t.Fatal("executable resolution should not run when disabling autostart")
		return "", nil
	})

	updated, _ := model.Update(key(" "))
	model = updated.(SetupModel)
	updated, _ = model.Update(key("enter"))
	model = updated.(SetupModel)
	updated, cmd := model.Update(key("enter"))
	model = updated.(SetupModel)
	if cmd == nil || installCalls != 0 || uninstallCalls != 0 {
		t.Fatal("confirmed setup should return a command without reconciling inline")
	}
	updated, _ = model.Update(cmd())
	model = updated.(SetupModel)

	if installCalls != 0 || uninstallCalls != 1 {
		t.Fatalf("reconcile calls = install:%d uninstall:%d, want 0/1", installCalls, uninstallCalls)
	}
	if saved.StartAtLogin || model.SetupConfig().StartAtLogin || !model.Applied() {
		t.Fatalf("applied config = saved:%t model:%t applied:%t", saved.StartAtLogin, model.SetupConfig().StartAtLogin, model.Applied())
	}
	if !strings.Contains(model.View(), "Autostart: removed") {
		t.Fatalf("summary did not report removal:\n%s", model.View())
	}
}

func TestSetupModelFailedInstallRollsBackPersistedConfig(t *testing.T) {
	original := config.Default()
	original.StartAtLogin = false
	persisted := original
	saveCalls := 0
	model := NewSetupModel(original, func(next config.Config) (string, error) {
		saveCalls++
		persisted = next
		return "/tmp/config.toml", nil
	}, func(string) error {
		return errors.New("install failed")
	}, nil, func() (string, error) {
		return "/usr/local/bin/termp", nil
	})

	updated, _ := model.Update(key(" "))
	model = updated.(SetupModel)
	updated, _ = model.Update(key("enter"))
	model = updated.(SetupModel)
	updated, cmd := model.Update(key("enter"))
	model = updated.(SetupModel)
	if cmd == nil {
		t.Fatal("confirmed setup should return a command")
	}
	updated, _ = model.Update(cmd())
	model = updated.(SetupModel)

	if saveCalls != 2 {
		t.Fatalf("save calls = %d, want desired save plus rollback", saveCalls)
	}
	if persisted.StartAtLogin || model.SetupConfig().StartAtLogin {
		t.Fatalf("failed install left inconsistent config = persisted:%t model:%t", persisted.StartAtLogin, model.SetupConfig().StartAtLogin)
	}
	if model.Applied() || model.Err() == nil || !strings.Contains(model.View(), "install failed") {
		t.Fatalf("failed install not surfaced correctly: applied:%t err:%v\n%s", model.Applied(), model.Err(), model.View())
	}
}

func TestSetupModelSlowApplyRunsInCommand(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	model := NewSetupModel(config.Default(), func(config.Config) (string, error) {
		close(started)
		<-release
		return "/tmp/config.toml", nil
	}, nil, nil, nil)

	updated, _ := model.Update(key("enter"))
	model = updated.(SetupModel)
	before := time.Now()
	updated, cmd := model.Update(key("enter"))
	model = updated.(SetupModel)
	if cmd == nil || time.Since(before) > time.Second {
		t.Fatal("setup Update blocked instead of returning a command")
	}
	select {
	case <-started:
		t.Fatal("setup callback ran during Update")
	default:
	}
	if !model.applying || !strings.Contains(model.View(), "Applying…") {
		t.Fatalf("setup in-flight state not rendered:\n%s", model.View())
	}
	if _, duplicate := model.Update(key("enter")); duplicate != nil {
		t.Fatal("duplicate apply should be disabled while applying")
	}

	result := make(chan tea.Msg, 1)
	go func() { result <- cmd() }()
	<-started
	close(release)
	updated, _ = model.Update(<-result)
	model = updated.(SetupModel)
	if model.applying || !model.Applied() || model.Err() != nil {
		t.Fatalf("apply result state = applying:%t applied:%t err:%v", model.applying, model.Applied(), model.Err())
	}
}

func TestSetupModelApplyPersistsEveryToggleCombination(t *testing.T) {
	for _, tt := range []struct {
		name          string
		startAtLogin  bool
		autoUpdate    bool
		showDirectory bool
	}{
		{name: "all_on", startAtLogin: true, autoUpdate: true, showDirectory: true},
		{name: "all_off", startAtLogin: false, autoUpdate: false, showDirectory: false},
		{name: "mixed", startAtLogin: true, autoUpdate: false, showDirectory: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var saved config.Config
			var updated tea.Model
			saveCalls := 0
			model := NewSetupModel(config.Default(), func(cfg config.Config) (string, error) {
				saveCalls++
				saved = cfg
				return "/tmp/config.toml", nil
			}, func(string) error { return nil }, nil, func() (string, error) { return "/usr/local/bin/termp", nil })

			if model.choices[0].value != tt.startAtLogin {
				updated, _ = model.Update(key(" "))
				model = updated.(SetupModel)
			}
			updated, _ = model.Update(key("down"))
			model = updated.(SetupModel)
			if model.choices[1].value != tt.autoUpdate {
				updated, _ = model.Update(key(" "))
				model = updated.(SetupModel)
			}
			updated, _ = model.Update(key("down"))
			model = updated.(SetupModel)
			if model.choices[2].value != tt.showDirectory {
				updated, _ = model.Update(key(" "))
				model = updated.(SetupModel)
			}
			updated, _ = model.Update(key("enter"))
			model = updated.(SetupModel)
			updated, cmd := model.Update(key("enter"))
			model = updated.(SetupModel)
			if cmd == nil {
				t.Fatal("confirmed setup should return a command")
			}
			updated, _ = model.Update(cmd())
			model = updated.(SetupModel)

			if saveCalls != 1 {
				t.Fatalf("save calls = %d, want 1", saveCalls)
			}
			if saved.StartAtLogin != tt.startAtLogin || saved.AutoUpdate != tt.autoUpdate || saved.Privacy.ShowDirectory != tt.showDirectory {
				t.Fatalf("saved toggles = start_at_login:%t auto_update:%t show_directory:%t, want start_at_login:%t auto_update:%t show_directory:%t",
					saved.StartAtLogin, saved.AutoUpdate, saved.Privacy.ShowDirectory, tt.startAtLogin, tt.autoUpdate, tt.showDirectory)
			}
		})
	}
}

func TestSetupModelSeedsChoicesFromExistingConfig(t *testing.T) {
	cfg := config.Default()
	cfg.StartAtLogin = false
	cfg.AutoUpdate = true
	cfg.Privacy.ShowDirectory = true
	model := NewSetupModel(cfg, nil, nil, nil, nil)

	want := []bool{false, true, true}
	for i, choice := range model.choices {
		if choice.value != want[i] {
			t.Errorf("choice %q = %t, want %t", choice.label, choice.value, want[i])
		}
	}
	for _, label := range []string{"Start termp", "Automatically install updates", "working directory"} {
		line := lineContaining(t, model.View(), label)
		wantState := "● On"
		if strings.Contains(label, "Start termp") {
			wantState = "○ Off"
		}
		if !strings.Contains(line, wantState) {
			t.Errorf("%q line missing current state %q: %s", label, wantState, line)
		}
	}
}

func TestSetupModelApplyPreservesUnexposedConfig(t *testing.T) {
	enabled := false
	cfg := config.Default()
	cfg.Enabled = false
	cfg.ScanInterval = "9s"
	cfg.Display = config.Display{ToolName: false, ElapsedTimer: false, Collection: false}
	cfg.Privacy.DirectoryAllowlist = []string{"/work/private"}
	cfg.CTA = config.CTA{Enabled: false, Label: "Custom", URL: "https://example.test"}
	cfg.Tools = map[string]config.ToolOverride{"codex-cli": {Enabled: &enabled}}
	cfg.CustomTools = []registry.CustomTool{{
		ID: "custom", DisplayName: "Custom", Match: registry.CustomMatch{Name: "custom"}, ImageKey: "custom",
	}}
	var saved config.Config
	model := NewSetupModel(cfg, func(got config.Config) (string, error) {
		saved = got
		return "/tmp/config.toml", nil
	}, nil, nil, nil)

	updated, _ := model.Update(key("enter"))
	model = updated.(SetupModel)
	updated, cmd := model.Update(key("enter"))
	model = updated.(SetupModel)
	if cmd == nil {
		t.Fatal("confirmed setup should return a command")
	}
	updated, _ = model.Update(cmd())
	model = updated.(SetupModel)
	if !model.Applied() {
		t.Fatal("setup was not applied")
	}
	if saved.Enabled != cfg.Enabled || saved.ScanInterval != cfg.ScanInterval ||
		!reflect.DeepEqual(saved.Display, cfg.Display) ||
		!reflect.DeepEqual(saved.Privacy.DirectoryAllowlist, cfg.Privacy.DirectoryAllowlist) ||
		!reflect.DeepEqual(saved.CTA, cfg.CTA) ||
		!reflect.DeepEqual(saved.Tools, cfg.Tools) ||
		!reflect.DeepEqual(saved.CustomTools, cfg.CustomTools) {
		t.Fatalf("unexposed config changed:\n got: %#v\nwant: %#v", saved, cfg)
	}
}

func TestSetupModelQuitDoesNotSave(t *testing.T) {
	for _, quitKey := range []string{"q", "esc"} {
		t.Run(quitKey, func(t *testing.T) {
			saveCalls := 0
			model := NewSetupModel(config.Default(), func(config.Config) (string, error) {
				saveCalls++
				return "/tmp/config.toml", nil
			}, nil, nil, nil)

			updated, _ := model.Update(key(" "))
			model = updated.(SetupModel)
			updated, cmd := model.Update(key(quitKey))
			model = updated.(SetupModel)
			if cmd != nil {
				t.Fatal("guarded quit key should not quit before confirmation")
			}
			if model.exitConfirm == nil {
				t.Fatal("guarded quit key should open the exit dialog")
			}

			if saveCalls != 0 {
				t.Fatalf("save calls = %d, want 0", saveCalls)
			}
			if model.Applied() {
				t.Fatal("quit should not apply setup")
			}
		})
	}
}

func TestSetupModelViewsRenderTableButtonsAndFitTerminal(t *testing.T) {
	type viewCase struct {
		name string
		view string
		want []string
	}
	for _, width := range []int{80, 40} {
		t.Run(fmt.Sprintf("width_%d", width), func(t *testing.T) {
			model := NewSetupModel(config.Default(), nil, nil, nil, nil)
			updated, _ := model.Update(tea.WindowSizeMsg{Width: width, Height: 12})
			model = updated.(SetupModel)

			updateLabel := "Automatically install updates?"
			if width == 40 {
				updateLabel = "Install updates?"
			}
			steps := []viewCase{{
				name: "choices", view: model.View(), want: []string{"termp setup", "Question", "State", updateLabel, "Apply"},
			}}

			choicesView := model.View()
			startLine := lineContaining(t, choicesView, "Start")
			directoryLine := lineContaining(t, choicesView, "directory")
			if got, want := visibleColumn(startLine, "● On"), visibleColumn(directoryLine, "○ Off"); got != want {
				t.Errorf("setup state columns are not aligned: ● On at %d, ○ Off at %d\n%s", got, want, choicesView)
			}

			updated, _ = model.Update(key("enter"))
			model = updated.(SetupModel)
			steps = append(steps, viewCase{
				name: "confirm",
				view: model.View(),
				want: []string{"Apply these settings?", "YES", "NO"},
			})

			for _, step := range steps {
				for _, want := range step.want {
					if !strings.Contains(step.view, want) {
						t.Errorf("%s View() missing %q:\n%s", step.name, want, step.view)
					}
				}
				if strings.Contains(step.view, "What is this?") {
					t.Errorf("%s View() exposes removed CTA choice:\n%s", step.name, step.view)
				}
				for lineNumber, line := range strings.Split(step.view, "\n") {
					if got := lipgloss.Width(line); got > width {
						t.Errorf("%s View() line %d width = %d, want <= %d:\n%s", step.name, lineNumber+1, got, width, step.view)
					}
				}
				if got := lipgloss.Height(step.view); got > 12 {
					t.Errorf("%s View() height = %d, want <= 12:\n%s", step.name, got, step.view)
				}
			}
		})
	}
}

func TestSetupModelShowsExplicitKeyHints(t *testing.T) {
	model := NewSetupModel(config.Default(), nil, nil, nil, nil)
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 80, Height: 20})
	view := updated.(SetupModel).View()
	if want := "↑/↓ move · space toggle · enter to apply · q quit"; !strings.Contains(view, want) {
		t.Fatalf("setup hints missing %q:\n%s", want, view)
	}
}

func key(value string) tea.KeyMsg {
	switch value {
	case " ":
		return tea.KeyMsg{Type: tea.KeySpace}
	case "enter":
		return tea.KeyMsg{Type: tea.KeyEnter}
	case "s":
		return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("s")}
	case "down":
		return tea.KeyMsg{Type: tea.KeyDown}
	case "left":
		return tea.KeyMsg{Type: tea.KeyLeft}
	case "right":
		return tea.KeyMsg{Type: tea.KeyRight}
	case "backspace":
		return tea.KeyMsg{Type: tea.KeyBackspace}
	case "esc":
		return tea.KeyMsg{Type: tea.KeyEsc}
	default:
		return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(value)}
	}
}

func findColumnRow(t *testing.T, model Model, columnIndex int, kind rowKind, idOrLabel string) int {
	t.Helper()
	for i, row := range model.columns[columnIndex].rows {
		if row.kind == kind && (row.id == idOrLabel || row.label == idOrLabel) {
			return i
		}
	}
	t.Fatalf("row %v %q not found", kind, idOrLabel)
	return -1
}

func openCategory(t *testing.T, model Model, label string) Model {
	t.Helper()
	model.columns[0].cursor = findColumnRow(t, model, 0, rowCategory, label)
	updated, _ := model.Update(key("enter"))
	return updated.(Model)
}

func typeSearch(t *testing.T, model Model, query string) Model {
	t.Helper()
	for _, r := range query {
		updated, _ := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		model = updated.(Model)
	}
	return model
}

func resultIDs(model Model) []string {
	rows := model.columns[len(model.columns)-1].rows
	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i] = row.id
	}
	return ids
}

func lineContaining(t *testing.T, text, needle string) string {
	t.Helper()
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, needle) {
			return line
		}
	}
	t.Fatalf("line containing %q not found", needle)
	return ""
}

func visibleColumn(line, needle string) int {
	index := strings.Index(line, needle)
	if index < 0 {
		return -1
	}
	return lipgloss.Width(line[:index])
}

func TestModelRecoveryNoticeAndErrorsWrapWithinTerminal(t *testing.T) {
	const notice = "Could not load your config, so safe defaults are shown (presence is off until it is valid): " +
		"scan_interval: invalid \x1b[31mduration\x1b[0m\r\u202e \"5\": missing unit in duration \"5\". " +
		"Fix the value and save to write a valid config; this overwrites the current file."
	const wantNotice = "Could not load your config, so safe defaults are shown (presence is off until it is valid): " +
		"scan_interval: invalid duration \"5\": missing unit in duration \"5\". " +
		"Fix the value and save to write a valid config; this overwrites the current file."
	const failure = "open /home/someone/.config/termp/config.toml: permission denied while replacing the file"

	// The short heights leave room for only a few rows once the notice wraps.
	for _, size := range []struct{ width, height int }{{40, 24}, {80, 24}, {80, 17}, {120, 24}, {120, 15}} {
		for _, state := range []struct {
			name  string
			apply func(*Model)
			want  []string
		}{
			{"notice", func(*Model) {}, []string{wantNotice}},
			{"save error", func(m *Model) { m.notice, m.err = "", errors.New(failure) }, []string{"save failed: " + failure}},
			{"edit error", func(m *Model) { m.notice, m.editErr = "", errors.New(failure) }, []string{failure}},
		} {
			t.Run(fmt.Sprintf("%s %dx%d", state.name, size.width, size.height), func(t *testing.T) {
				model := NewSettingsModel(config.Default(), nil, nil, nil, nil).WithNotice(notice)
				state.apply(&model)
				updated, _ := model.Update(tea.WindowSizeMsg{Width: size.width, Height: size.height})
				model = updated.(Model)

				// Walk every row, so scrolling is checked with the notice on screen.
				for i, row := range model.columns[0].rows {
					view := model.View()
					if got := lipgloss.Height(view); got > size.height {
						t.Fatalf("row %d: view height = %d, terminal height = %d:\n%s", i, got, size.height, view)
					}
					if got := lipgloss.Width(view); got > size.width {
						t.Fatalf("row %d: view width = %d, terminal width = %d:\n%s", i, got, size.width, view)
					}
					if strings.ContainsAny(view, "\x1b\r\u202e") {
						t.Fatalf("view contains unsafe terminal text: %q", view)
					}
					joined := strings.Join(strings.Fields(view), " ")
					for _, want := range append([]string{"termp settings", "› " + row.label, "ctrl+c force quit"}, state.want...) {
						if !strings.Contains(joined, want) {
							t.Fatalf("row %d: view missing %q:\n%s", i, want, view)
						}
					}
					updated, _ = model.Update(key("down"))
					model = updated.(Model)
				}
			})
		}
	}
}

// The fallback URL is there to be copied, so a wrapped one must have no padding or
// missing characters inside it (#738).
func TestModelFeedbackURLWrapsWithinTerminal(t *testing.T) {
	const long = "https://github.com/polter-dev/discord_terminal_presence/issues/new?template=bug_report.yml&labels=from-settings"
	for _, tt := range []struct {
		url   string
		width int
		want  string
	}{
		{config.DefaultFeedbackURL, 40, "Feedback:\nhttps://termp.polter.sh/#feedback-turnst\nile"},
		{config.DefaultFeedbackURL, 45, "Feedback:\n" + config.DefaultFeedbackURL},
		{config.DefaultFeedbackURL, 80, "Feedback: " + config.DefaultFeedbackURL},
		{long, 80, "Feedback:\n" + long[:80] + "\n" + long[80:]},
		{long, 125, "Feedback: " + long},
	} {
		t.Run(fmt.Sprintf("%d of %d", len(tt.url), tt.width), func(t *testing.T) {
			model := NewSettingsModel(config.Default(), nil, nil, nil, nil)
			updated, _ := model.Update(tea.WindowSizeMsg{Width: tt.width, Height: 24})
			updated, _ = updated.Update(settingsOpenURLResultMsg{url: tt.url, err: errors.New("no opener")})
			view := updated.View()
			if got := lipgloss.Width(view); got > tt.width {
				t.Fatalf("view width = %d, terminal width = %d:\n%s", got, tt.width, view)
			}
			if got := lipgloss.Height(view); got > 24 {
				t.Fatalf("view height = %d, want <= 24:\n%s", got, view)
			}
			lines := strings.Split(view, "\n")
			for i := range lines {
				lines[i] = strings.TrimRight(lines[i], " ")
			}
			if !strings.Contains(strings.Join(lines, "\n"), "\n"+tt.want+"\n") {
				t.Fatalf("view missing:\n%s\ngot:\n%s", tt.want, view)
			}
		})
	}
}

// A cut hint loses its end, which is where the way back is (#775).
func TestModelHintsFitWithinTerminal(t *testing.T) {
	menu := NewSettingsModel(config.Default(), nil, nil, nil, nil)
	submenu := openCategory(t, menu, "Global")
	submenu.columns[1].cursor = findColumnRow(t, submenu, 1, rowText, "Scan interval")
	updated, _ := submenu.Update(key("enter"))
	editing := updated.(Model)
	updated, _ = openCategory(t, menu, "Pin Specific Tool").Update(key("enter"))
	search := updated.(Model)

	for _, tt := range []struct {
		name  string
		model Model
		back  string
	}{
		{"menu", menu, "s save • q/esc quit"},
		{"submenu", submenu, " back"},
		{"editing", editing, "esc cancel"},
		{"pin search", search, " back"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for width := 40; width <= 200; width++ {
				updated, _ := tt.model.Update(tea.WindowSizeMsg{Width: width, Height: 24})
				model := updated.(Model)
				if hints := model.belowColumnsView(); lipgloss.Width(hints) > width {
					t.Errorf("hint is cut at %d columns:%s", width, hints)
				}
				if view := model.View(); !strings.Contains(view, tt.back) {
					t.Errorf("no %q at %d columns:\n%s", tt.back, width, view)
				}
			}
		})
	}

	for width, want := range map[int]string{
		60: "↑/↓ move  •  enter change  •  esc back\n",
		80: "↑/k ↓/j move  •  enter/space/right change  •  esc/left back\n",
		88: "↑/k ↓/j navigate  •  enter/space/right activate, toggle, edit, or open  •  esc/left back\n",
	} {
		submenu.width = width
		if got := submenu.belowColumnsView(); !strings.Contains(got, want) {
			t.Errorf("submenu hint at %d columns = %q, want %q", width, got, want)
		}
	}
}
