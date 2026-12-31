package tui

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/polter-dev/discord_terminal_presence/internal/config"
)

func TestApplySetupReconcilesAutostartState(t *testing.T) {
	tests := []struct {
		name           string
		original       bool
		desired        bool
		installed      bool
		statusErr      error
		wantInstall    int
		wantUninstall  int
		wantExecutable int
		wantAutostart  string
	}{
		{
			name: "unchanged enabled installs when missing", original: true, desired: true,
			wantInstall: 1, wantExecutable: 1, wantAutostart: "installed",
		},
		{
			name: "unchanged enabled reapplies installed service", original: true, desired: true, installed: true,
			wantInstall: 1, wantExecutable: 1, wantAutostart: "installed",
		},
		{
			name: "changed enabled installs when missing", original: false, desired: true,
			wantInstall: 1, wantExecutable: 1, wantAutostart: "installed",
		},
		{
			name: "changed enabled reapplies installed service", original: false, desired: true, installed: true,
			wantInstall: 1, wantExecutable: 1, wantAutostart: "installed",
		},
		{
			name: "unchanged disabled removes installed service", original: false, desired: false, installed: true,
			wantUninstall: 1, wantAutostart: "removed",
		},
		{
			name: "changed disabled removes installed service", original: true, desired: false, installed: true,
			wantUninstall: 1, wantAutostart: "removed",
		},
		{
			name: "changed disabled is already disabled", original: true, desired: false,
			wantAutostart: "already disabled",
		},
		{
			name: "status failure installs desired enabled service", original: true, desired: true,
			statusErr: errors.New("status failed"), wantInstall: 1, wantExecutable: 1, wantAutostart: "installed",
		},
		{
			name: "status failure uninstalls desired disabled service", original: false, desired: false,
			statusErr: errors.New("status failed"), wantUninstall: 1, wantAutostart: "removed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := config.Default()
			original.StartAtLogin = tt.original
			desired := original
			desired.StartAtLogin = tt.desired
			installCalls, uninstallCalls, executableCalls := 0, 0, 0

			result := applySetup(
				original,
				desired,
				func(config.Config) (string, error) { return "/tmp/config.toml", nil },
				func(exe string) error {
					installCalls++
					if exe != "/usr/local/bin/termp" {
						t.Fatalf("install executable = %q", exe)
					}
					return nil
				},
				func() error {
					uninstallCalls++
					return nil
				},
				func() (string, error) {
					executableCalls++
					return "/usr/local/bin/termp", nil
				},
				func() (bool, error) { return tt.installed, tt.statusErr },
			)

			if result.err != nil {
				t.Fatalf("applySetup() error = %v", result.err)
			}
			if installCalls != tt.wantInstall || uninstallCalls != tt.wantUninstall || executableCalls != tt.wantExecutable {
				t.Fatalf("calls install/uninstall/executable = %d/%d/%d, want %d/%d/%d",
					installCalls, uninstallCalls, executableCalls,
					tt.wantInstall, tt.wantUninstall, tt.wantExecutable)
			}
			if result.autostart != tt.wantAutostart {
				t.Fatalf("autostart = %q, want %q", result.autostart, tt.wantAutostart)
			}
		})
	}
}

func TestApplySetupNilStatusInstallsDesiredEnabledService(t *testing.T) {
	cfg := config.Default()
	installCalls := 0
	result := applySetup(
		cfg,
		cfg,
		nil,
		func(string) error {
			installCalls++
			return nil
		},
		nil,
		func() (string, error) { return "/usr/local/bin/termp", nil },
		nil,
	)

	if result.err != nil || installCalls != 1 || result.autostart != "installed" {
		t.Fatalf("result = %#v, install calls = %d", result, installCalls)
	}
}

func TestApplySetupFailedInstallRestoresKnownAbsentService(t *testing.T) {
	original := config.Default()
	original.StartAtLogin = false
	desired := original
	desired.StartAtLogin = true
	persisted := original
	uninstallCalls := 0
	// The install writes its definition and then fails, so the compensating
	// uninstall has something real to clean up.
	definitionPresent := false

	result := applySetup(
		original,
		desired,
		func(next config.Config) (string, error) {
			persisted = next
			return "/tmp/config.toml", nil
		},
		func(string) error {
			definitionPresent = true
			return errors.New("install failed")
		},
		func() error {
			uninstallCalls++
			definitionPresent = false
			return nil
		},
		func() (string, error) { return "/usr/local/bin/termp", nil },
		func() (bool, error) { return definitionPresent, nil },
	)

	if result.err == nil || !strings.Contains(result.err.Error(), "install failed") {
		t.Fatalf("applySetup() error = %v, want install failure", result.err)
	}
	if uninstallCalls != 1 {
		t.Fatalf("uninstall calls = %d, want service rollback", uninstallCalls)
	}
	if persisted.StartAtLogin {
		t.Fatal("failed install did not restore original config")
	}
}

// A refused install writes nothing, so there is nothing to compensate for. Setup used
// to run the compensating uninstall anyway, watch it get refused for the same reason,
// and print that refusal a second time as a failed restore of state it never changed.
func TestApplySetupRefusedInstallSkipsCompensationAndReportsOnce(t *testing.T) {
	const refusal = "launchd plist /Users/x/Library/LaunchAgents/sh.polter.termp.plist " +
		"belongs to a different installation: targets \"/opt/other/termp\", running " +
		"executable is \"/usr/local/bin/termp\"; re-run autostart install or uninstall " +
		"with --force to take it over"
	original := config.Default()
	original.StartAtLogin = false
	desired := original
	desired.StartAtLogin = true
	persisted := original
	uninstallCalls := 0

	result := applySetup(
		original,
		desired,
		func(next config.Config) (string, error) {
			persisted = next
			return "/tmp/config.toml", nil
		},
		// A foreign definition is refused before anything is written, and Status
		// reports it as not installed both before and after.
		func(string) error { return errors.New(refusal) },
		func() error {
			uninstallCalls++
			return errors.New(refusal)
		},
		func() (string, error) { return "/usr/local/bin/termp", nil },
		func() (bool, error) { return false, nil },
	)

	if result.err == nil {
		t.Fatal("applySetup() error = nil, want the install refusal")
	}
	if uninstallCalls != 0 {
		t.Fatalf("uninstall calls = %d, want 0: nothing was written to clean up", uninstallCalls)
	}
	if strings.Contains(result.err.Error(), "restore previous autostart state") {
		t.Fatalf("applySetup() error = %q, want no failed-restore claim", result.err)
	}
	if got := strings.Count(result.err.Error(), refusal); got != 1 {
		t.Fatalf("refusal reported %d times, want 1:\n%v", got, result.err)
	}
	if persisted.StartAtLogin {
		t.Fatal("failed install did not restore original config")
	}
}

func TestSetupCompletionChoiceIsExplicitDefaultOffAndInstallsOnConfirm(t *testing.T) {
	const completionPath = "/tmp/home/.config/fish/completions/termp.fish"
	installCalls := 0
	cfg := config.Default()
	model := NewSetupModel(cfg, nil, nil, nil, nil).WithCompletion(
		"fish",
		completionPath,
		"",
		func() ([]string, error) {
			installCalls++
			return []string{completionPath}, nil
		},
	)

	if model.completionChoice < 0 || model.choices[model.completionChoice].value {
		t.Fatal("completion choice should exist and default to Off")
	}
	wantPrompt := "Install shell completion for fish? (writes " + completionPath + ")"
	if !strings.Contains(model.View(), wantPrompt) {
		t.Fatalf("setup view does not show exact completion destination %q:\n%s", wantPrompt, model.View())
	}

	model.cursor = model.completionChoice
	updated, _ := model.Update(tea.KeyMsg{Type: tea.KeySpace})
	model = updated.(SetupModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(SetupModel)
	updated, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(SetupModel)
	if cmd == nil || installCalls != 0 {
		t.Fatal("confirmation should return a command without installing inline")
	}
	updated, _ = model.Update(cmd())
	model = updated.(SetupModel)

	if installCalls != 1 || !model.Applied() {
		t.Fatalf("completion install calls = %d, applied = %t; want 1/true", installCalls, model.Applied())
	}
	if !reflect.DeepEqual(model.SetupConfig(), cfg) || model.Err() != nil {
		t.Fatalf("full-success model config/error = %#v/%v, want %#v/nil", model.SetupConfig(), model.Err(), cfg)
	}
	if !strings.Contains(model.View(), "Completion: installed: "+completionPath) {
		t.Fatalf("setup summary does not report modified completion path:\n%s", model.View())
	}
}

// The activation note holds a line to copy, so it must not be joined to the
// installed path or to the note's other lines (#772).
func TestSetupSummaryKeepsCompletionNoteOnItsOwnLines(t *testing.T) {
	model := NewSetupModel(config.Default(), nil, nil, nil, nil).WithCompletion(
		"bash", "/tmp/termp", "Add this line:\nsource /tmp/termp",
		func() ([]string, error) { return []string{"/tmp/termp"}, nil },
	)
	model.choices[model.completionChoice].value = true
	_, cmd := model.startApply()
	updated, _ := model.Update(cmd())

	want := "Completion: installed: /tmp/termp\nAdd this line:\nsource /tmp/termp\n"
	if got := updated.(SetupModel).summary(); !strings.Contains(got, want) {
		t.Fatalf("setup summary does not contain %q:\n%s", want, got)
	}
}

func TestSetupCompletionFailureReportsPartialSuccessAndAdoptsPersistedConfig(t *testing.T) {
	original := config.Default()
	var persisted config.Config
	saveCalls := 0
	model := NewSetupModel(
		original,
		func(cfg config.Config) (string, error) {
			saveCalls++
			persisted = cfg
			return "/tmp/config.toml", nil
		},
		nil,
		nil,
		nil,
	).WithCompletion(
		"fish",
		"/tmp/home/.config/fish/completions/termp.fish",
		"",
		func() ([]string, error) {
			return nil, errors.New("permission denied")
		},
	)
	model.choices[1].value = !original.AutoUpdate
	model.choices[model.completionChoice].value = true

	updated, cmd := model.startApply()
	model = updated.(SetupModel)
	updated, _ = model.Update(cmd())
	model = updated.(SetupModel)

	if saveCalls != 1 {
		t.Fatalf("save calls = %d, want 1", saveCalls)
	}
	if !reflect.DeepEqual(model.SetupConfig(), persisted) || model.SetupConfig().AutoUpdate == original.AutoUpdate {
		t.Fatalf("model config = %#v, persisted = %#v, original = %#v", model.SetupConfig(), persisted, original)
	}
	if !model.Applied() || model.Err() != nil {
		t.Fatalf("partial-success applied/error = %t/%v, want true/nil", model.Applied(), model.Err())
	}
	view := model.View()
	for _, want := range []string{
		"Setup applied.",
		"Config: /tmp/config.toml",
		"Completion: failed: install shell completion: permission denied",
	} {
		if !strings.Contains(view, want) {
			t.Fatalf("partial-success summary missing %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "setup failed:") {
		t.Fatalf("partial-success summary reports total failure:\n%s", view)
	}
}

func TestSetupApplyFailureStillReportsTotalFailure(t *testing.T) {
	original := config.Default()
	completionCalls := 0
	model := NewSetupModel(
		original,
		func(config.Config) (string, error) {
			return "", errors.New("save failed")
		},
		nil,
		nil,
		nil,
	).WithCompletion(
		"fish",
		"/tmp/home/.config/fish/completions/termp.fish",
		"",
		func() ([]string, error) {
			completionCalls++
			return nil, nil
		},
	)
	model.choices[1].value = !original.AutoUpdate
	model.choices[model.completionChoice].value = true

	updated, cmd := model.startApply()
	model = updated.(SetupModel)
	updated, _ = model.Update(cmd())
	model = updated.(SetupModel)

	if completionCalls != 0 {
		t.Fatalf("completion calls = %d, want 0", completionCalls)
	}
	if model.Applied() || model.Err() == nil {
		t.Fatalf("total-failure applied/error = %t/%v, want false/non-nil", model.Applied(), model.Err())
	}
	if !reflect.DeepEqual(model.SetupConfig(), original) {
		t.Fatalf("total-failure model config = %#v, want original %#v", model.SetupConfig(), original)
	}
	view := model.View()
	if !strings.Contains(view, "setup failed: save failed") || strings.Contains(view, "Setup applied.") {
		t.Fatalf("total-failure view does not report only failure:\n%s", view)
	}
}

func TestSetupCompletionChoiceSkipsInstallByDefault(t *testing.T) {
	installCalls := 0
	model := NewSetupModel(config.Default(), nil, nil, nil, nil).WithCompletion(
		"bash",
		"/tmp/home/.local/share/bash-completion/completions/termp",
		"",
		func() ([]string, error) {
			installCalls++
			return nil, nil
		},
	)

	updated, _ := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(SetupModel)
	updated, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(SetupModel)
	updated, _ = model.Update(cmd())
	model = updated.(SetupModel)

	if installCalls != 0 || !strings.Contains(model.View(), "Completion: not installed") {
		t.Fatalf("default-off completion state = calls:%d\n%s", installCalls, model.View())
	}
}

func TestSetupViewSanitizesExternallyDerivedOutput(t *testing.T) {
	const (
		osc52 = "\x1b]52;c;Y2xpcGJvYXJk\x07"
		erase = "\x1b[2J"
	)
	model := NewSetupModel(config.Default(), nil, nil, nil, nil).WithCompletion(
		"fi"+osc52+"sh",
		"/tmp/"+erase+"completion",
		"",
		func() ([]string, error) { return nil, nil },
	)

	view := model.View()
	for _, control := range []string{osc52, erase} {
		if strings.Contains(view, control) {
			t.Fatalf("setup table emitted terminal control sequence %q:\n%s", control, view)
		}
	}
	if !strings.Contains(view, "Install shell completion for fish? (writes /tmp/completion)") {
		t.Fatalf("setup table missing sanitized completion choice:\n%s", view)
	}

	model.err = errors.New("install " + osc52 + "failed")
	view = model.View()
	if strings.Contains(view, osc52) || !strings.Contains(view, "setup failed: install failed") {
		t.Fatalf("setup error was not sanitized:\n%s", view)
	}

	model.step = 2
	model.path = "/tmp/" + osc52 + "config.toml"
	model.autostart = "in" + erase + "stalled"
	model.completion = "installed: /tmp/completion\n" + osc52 + "restart shell"
	view = model.View()
	for _, control := range []string{osc52, erase} {
		if strings.Contains(view, control) {
			t.Fatalf("setup summary emitted terminal control sequence %q:\n%s", control, view)
		}
	}
	for _, want := range []string{
		"Config: /tmp/config.toml",
		"Autostart: installed",
		"Completion: installed: /tmp/completion",
		"\nrestart shell",
	} {
		if !strings.Contains(view, want) {
			t.Fatalf("setup summary missing sanitized output %q:\n%s", want, view)
		}
	}
}

// Joined errors are separated by line breaks, which must survive on screen while each
// line is still sanitized (#778).
func TestSetupErrorKeepsLineBreaksBetweenJoinedErrors(t *testing.T) {
	saves := 0
	save := func(config.Config) (string, error) {
		saves++
		if saves > 1 {
			return "", errors.New("open /tmp/\u202econ\tfig.toml: permission \x1b[2Jdenied")
		}
		return "/tmp/config.toml", nil
	}
	install := func(string) error {
		return errors.New("launchctl load failed: Input/output\r error\r\nTry \x1b]0;title\x07again as root")
	}
	cfg := config.Default()
	cfg.StartAtLogin = true
	for _, width := range []int{0, 80} {
		saves = 0
		model := NewSetupModel(cfg, save, install, nil, nil)
		model.width = width
		started, cmd := model.startApply()
		updated, _ := started.Update(cmd())
		view := updated.(SetupModel).View()

		lines := strings.Split(view, "\n")
		for i := range lines {
			lines[i] = strings.TrimRight(lines[i], " ")
		}
		want := "\nsetup failed: launchctl load failed: Input/output error\nTry again as root\n" +
			"restore previous config: open /tmp/config.toml: permission denied"
		if got := strings.Join(lines, "\n"); !strings.HasSuffix(got, want) {
			t.Fatalf("width %d: joined setup error = %q, want suffix %q", width, got, want)
		}
		for _, control := range []string{"\r", "\t", "\x1b]", "\x1b[2J", "\u202e"} {
			if strings.Contains(view, control) {
				t.Fatalf("width %d: setup error emitted control %q:\n%q", width, control, view)
			}
		}
	}
}

// completionCommandCases are notes as completioninstall.Note writes them, with the command
// in each that the user pastes into a startup file.
func completionCommandCases() []struct{ name, note, command string } {
	const bashFile = "/bash-completion/completions/termp"
	const bashNote = "Bash loads this file by itself only through the bash-completion 2 package.\n" +
		"~/.bashrc on Linux, then open a new terminal:\n"
	const inHome = "source ~/.local/share" + bashFile + " 2>/dev/null"
	const outside = "source /Volumes/work-disk/shared-projects/xdg-data" + bashFile + " 2>/dev/null"
	const spaced = "source '/Volumes/work disk/shared data" + bashFile + "' 2>/dev/null"
	const hyphens = "source ~/a-b-c-d-e-f-g-h-i-j-k-l-m" + bashFile + " 2>/dev/null"
	const quoted = `source '/Volumes/it'\''s $my  long-data ` + "`x` & more" + bashFile + "' 2>/dev/null"
	const fpath = "fpath=(~/.zsh/completions $fpath)"
	return []struct{ name, note, command string }{
		{"default", bashNote + inHome, inHome},
		{"long folder", bashNote + outside, outside},
		{"spaced", bashNote + spaced, spaced},
		{"hyphens", bashNote + hyphens, hyphens},
		{"quoted", bashNote + quoted, quoted},
		{"zsh", "If needed, add `" + fpath + "` to ~/.zshrc before compinit.", fpath},
	}
}

func appliedCompletionSetup(note string, selected bool) tea.Model {
	model := NewSetupModel(config.Default(), nil, nil, nil, nil).WithCompletion(
		"shell", "/tmp/termp", note, func() ([]string, error) { return []string{"/tmp/termp"}, nil },
	)
	model.choices[model.completionChoice].value = selected
	_, cmd := model.startApply()
	applied, _ := model.Update(cmd())
	return applied
}

// runCopied returns what a real shell makes of text pasted into a startup file: the file
// it would source for bash, the resulting fpath for zsh. A line break inside a word, or
// between source and its file, gives something else than the whole command does.
func runCopied(t *testing.T, shell, text string) string {
	t.Helper()
	script := `source() { printf 'sources %s' "$1"; }` + "\n" + text + "\n"
	args := []string{"--noprofile", "--norc", "-c", script}
	if filepath.Base(shell) == "zsh" {
		args = []string{"-f", "-c", "fpath=(/one /two)\n" + text + "\nprint -r -- $fpath\n"}
	}
	cmd := exec.Command(shell, args...)
	cmd.Env = []string{"HOME=/home/al", "PATH=/nonexistent"} // a broken row must not run anything
	out, _ := cmd.Output()
	return string(out)
}

// A terminal copies the rows of the summary with a line break after each. They must work
// in the shell like that wherever a break outside a word is possible; elsewhere the edge
// alone may cut the command, and the summary points at the whole line (#783).
func TestSetupSummaryKeepsCompletionCommandCopyable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup installs completion for Unix login shells")
	}
	for _, tt := range completionCommandCases() {
		t.Run(tt.name, func(t *testing.T) {
			name := "bash"
			if tt.name == "zsh" {
				name = "zsh"
			}
			shell, err := exec.LookPath(name)
			if err != nil {
				t.Skipf("%s is not installed", name)
			}
			want := runCopied(t, shell, tt.command)
			if !strings.Contains(want, "completions") {
				t.Fatalf("whole command gives %q", want)
			}
			// The command as it stands on the screen, with any line breaks and margins inside it.
			var pattern strings.Builder
			for _, r := range tt.command {
				if r != ' ' {
					pattern.WriteString(regexp.QuoteMeta(string(r)))
				}
				pattern.WriteString(`\s*?`)
			}
			onScreen := regexp.MustCompile(pattern.String())
			breakable := strings.LastIndex(tt.command, " ")
			applied := appliedCompletionSetup(tt.note, true)
			works := map[string]bool{}
			for width := 20; width <= 200; width++ {
				updated, _ := applied.Update(tea.WindowSizeMsg{Width: width, Height: 24})
				view := updated.View()
				if got := lipgloss.Width(view); got > width {
					t.Fatalf("view width = %d, terminal width = %d:\n%s", got, width, view)
				}
				lines := strings.Split(view, "\n")
				for i := range lines {
					lines[i] = strings.TrimRight(lines[i], " ")
				}
				copied := onScreen.FindString(strings.Join(lines, "\n"))
				if copied == "" {
					t.Fatalf("command missing at %d columns:\n%s", width, view)
				}
				if _, ok := works[copied]; !ok {
					works[copied] = runCopied(t, shell, copied) == want
				}
				if works[copied] {
					continue
				}
				if breakable <= width {
					t.Errorf("%d columns: copied rows do not work in %s:\n%s", width, name, copied)
				}
				// Every row is padded to width, so a break before the edge leaves spaces in the command.
				if !strings.Contains(strings.ReplaceAll(view, "\n", ""), tt.command) || !strings.Contains(view, "(printed whole") {
					t.Errorf("%d columns: command is broken before the edge, or not announced for exit:\n%s", width, view)
				}
			}
		})
	}
}

// Rows copied from the full-screen view hold a line break each, so a command wider than
// the terminal is also printed after setup exits, and the summary says so (#783).
func TestSetupWideCompletionNoteIsPrintedOnExit(t *testing.T) {
	for _, tt := range completionCommandCases() {
		for width := 20; width <= 200; width++ {
			size := tea.WindowSizeMsg{Width: width, Height: 24}
			want := ""
			if len(tt.command) > width {
				want = tt.note
			}
			updated, _ := appliedCompletionSetup(tt.note, true).Update(size)
			if got := updated.(SetupModel).WideCompletionNote(); got != want {
				t.Errorf("%s at %d columns: note = %q, want %q", tt.name, width, got, want)
			}
			view := strings.Join(strings.Fields(updated.View()), " ")
			if got := strings.Contains(view, "(printed whole on exit)"); got != (want != "") {
				t.Errorf("%s at %d columns: summary announces the note = %t:\n%s", tt.name, width, got, updated.View())
			}
			updated, _ = appliedCompletionSetup(tt.note, false).Update(size)
			if got := updated.(SetupModel).WideCompletionNote(); got != "" {
				t.Errorf("%s at %d columns: completion not installed, but note = %q", tt.name, width, got)
			}
		}
	}
}

// The setup error and summary are longer than a terminal line, and the end of each says
// what to do next, so they must wrap instead of being clipped (#738).
func TestSetupErrorAndSummaryWrapWithinTerminal(t *testing.T) {
	const failure = "launchd plist /Users/someone/Library/LaunchAgents/dev.termp.daemon.plist belongs to a " +
		"different installation: targets \"/opt/other/bin/termp\", running executable is \"/usr/local/bin/termp\"; " +
		"re-run autostart install or uninstall with --force to take it over"
	const configPath = "/Users/longusername/Library/Application Support/termp/very/nested/directory/config.toml"
	const guidance = "Run now: termp start You can disable autostart later with `termp uninstall`; " +
		"re-run setup or edit config to change these choices."

	for _, state := range []struct {
		name  string
		apply func(*SetupModel)
		want  []string
	}{
		{"error", func(m *SetupModel) { m.err = errors.New(failure) }, []string{"Apply", "setup failed: " + failure}},
		{"summary", func(m *SetupModel) {
			m.step, m.path, m.autostart = 2, configPath, "installed"
		}, []string{"Config: " + configPath, "Autostart: installed", guidance}},
	} {
		for _, size := range []struct{ width, height int }{{40, 24}, {80, 24}, {80, 14}, {120, 24}} {
			t.Run(fmt.Sprintf("%s %dx%d", state.name, size.width, size.height), func(t *testing.T) {
				model := NewSetupModel(config.Default(), nil, nil, nil, nil)
				state.apply(&model)
				updated, _ := model.Update(tea.WindowSizeMsg{Width: size.width, Height: size.height})
				view := updated.(SetupModel).View()
				if got := lipgloss.Width(view); got > size.width {
					t.Fatalf("view width = %d, terminal width = %d:\n%s", got, size.width, view)
				}
				// Bubble Tea draws only the last height lines of a taller view.
				lines := strings.Split(view, "\n")
				screen := strings.Join(lines[max(0, len(lines)-size.height):], "\n")
				// A long path breaks mid-word, so compare without whitespace.
				joined := strings.Join(strings.Fields(screen), "")
				for _, want := range state.want {
					if !strings.Contains(joined, strings.Join(strings.Fields(want), "")) {
						t.Fatalf("screen missing %q:\n%s", want, screen)
					}
				}
			})
		}
	}
}

// The completion row holds a full path, which must not push the State column off the
// screen; the path is then shown before the user confirms the write (#774).
func TestSetupKeepsStateColumnWithinTerminal(t *testing.T) {
	for shell, suffix := range map[string]string{
		"zsh":  "/.zsh/completions/_termp",
		"bash": "/.local/share/bash-completion/completions/termp",
		"fish": "/.config/fish/completions/termp.fish",
	} {
		for _, home := range []string{"/home/al", "/home/" + strings.Repeat("u", 40)} {
			path := home + suffix
			for width := 200; width >= 20; width-- {
				model := NewSetupModel(config.Default(), nil, nil, nil, nil).WithCompletion(
					shell, path, "", func() ([]string, error) { return nil, nil },
				)
				updated, _ := model.Update(tea.WindowSizeMsg{Width: width, Height: 24})
				model = updated.(SetupModel)
				shown := ""
				for row := range model.choices {
					model.cursor = row
					for range 2 {
						updated, _ = model.Update(tea.KeyMsg{Type: tea.KeySpace})
						model = updated.(SetupModel)
						view := model.View()
						shown = view
						if got := lipgloss.Width(view); got > width {
							t.Fatalf("%s %s: view width = %d, terminal width = %d:\n%s", shell, home, got, width, view)
						}
						if width < 40 {
							continue
						}
						state := "○ Off"
						if model.choices[row].value {
							state = "● On"
						}
						if line := lineContaining(t, view, "› "); !strings.Contains(line, state) {
							t.Fatalf("%s %s at %d columns: selected row does not show %q:\n%s", shell, home, width, state, view)
						}
						if got := strings.Count(view, "○ Off") + strings.Count(view, "● On"); got != len(model.choices) {
							t.Fatalf("%s %s at %d columns: %d of %d states visible:\n%s", shell, home, width, got, len(model.choices), view)
						}
					}
				}

				model.choices[model.completionChoice].value = true
				// Opened in a wide terminal: a very narrow one does not take Enter (#851).
				updated, _ = model.Update(tea.WindowSizeMsg{Width: 200, Height: 24})
				updated, _ = updated.Update(key("enter"))
				updated, _ = updated.Update(tea.WindowSizeMsg{Width: width, Height: 24})
				confirm := updated.(SetupModel).View()
				if got := lipgloss.Width(confirm); got > width {
					t.Fatalf("%s %s: confirmation width = %d, terminal width = %d:\n%s", shell, home, got, width, confirm)
				}
				if width < len("Apply these settings?") {
					continue // the confirmation says that the terminal is too small (#887)
				}
				inTable := strings.Contains(shown, path)
				if inConfirm := strings.Contains(strings.Join(strings.Fields(confirm), ""), path); inConfirm == inTable {
					t.Fatalf("%s %s at %d columns: path in table = %t, in confirmation = %t, want exactly one:\n%s\n%s", shell, home, width, inTable, inConfirm, shown, confirm)
				}
			}
		}
	}
}

// The keys still act on the choices after a failed apply, so the error must never push
// them or the key hint off the screen, however long it is (#776). 10 rows is the lowest
// height that shows them in the framed table under an error; for lower ones see
// TestSetupShortTerminalKeepsTheCursorRowVisible.
func TestSetupErrorNeverHidesTheChoices(t *testing.T) {
	const notice = "full error printed on exit"
	for name, failure := range map[string]string{
		"short":     "permission denied",
		"wrapped":   "launchd plist " + strings.Repeat("/Users/someone/Library", 8) + " belongs to a different installation; re-run with --force",
		"joined":    strings.Repeat("launchctl load failed: Input/output error\nrestore previous config: permission denied\n", 4) + "end",
		"very long": strings.Repeat("tool output\n", 1000) + "end",
	} {
		for width := 40; width <= 120; width += 40 {
			for height := 10; height <= 40; height++ {
				model := NewSetupModel(config.Default(), nil, nil, nil, nil).WithCompletion(
					"zsh", "/Users/someone/.zsh/completions/_termp", "", func() ([]string, error) { return nil, nil },
				)
				updated, _ := model.Update(tea.WindowSizeMsg{Width: width, Height: height})
				updated, _ = updated.Update(setupApplyResultMsg{err: errors.New(failure)})
				model = updated.(SetupModel)
				for cursor := range len(model.choices) + 1 {
					model.cursor = cursor
					view := model.View()
					where := fmt.Sprintf("%s error at %dx%d, cursor %d", name, width, height, cursor)
					if lipgloss.Height(view) > height || lipgloss.Width(view) > width {
						t.Fatalf("%s: view is %dx%d:\n%s", where, lipgloss.Width(view), lipgloss.Height(view), view)
					}
					if got := strings.Count(view, "○ Off") + strings.Count(view, "● On"); got != len(model.choices) {
						t.Fatalf("%s: %d of %d choices visible:\n%s", where, got, len(model.choices), view)
					}
					if !strings.Contains(view, "› ") || !strings.Contains(view, "Apply") {
						t.Fatalf("%s: cursor row or Apply is not visible:\n%s", where, view)
					}
					if height > 10 && !strings.Contains(view, "q quit") {
						t.Fatalf("%s: key hint is not visible:\n%s", where, view)
					}
					whole := strings.Contains(strings.Join(strings.Fields(view), ""), strings.Join(strings.Fields("setup failed: "+failure), ""))
					if !strings.Contains(view, "setup failed: ") || whole == strings.Contains(view, notice) {
						t.Fatalf("%s: want the whole error or the notice that it was cut:\n%s", where, view)
					}
					updated, _ = model.Update(tea.KeyMsg{Type: tea.KeySpace})
					if updated.View() == view {
						t.Fatalf("%s: space changed nothing on screen:\n%s", where, view)
					}
				}
			}
		}
	}
}

// The keys act on the row under the cursor, so it is on screen at every height, or setup says
// that the terminal is too short and the keys do nothing (#813).
func TestSetupShortTerminalKeepsTheCursorRowVisible(t *testing.T) {
	const tooShort = "terminal too short for setup"
	rowLabels := []string{"Start ", "(Automatically i|I)nstall updates", "Show ", "Install (zsh|shell) completion"}
	moreRows := regexp.MustCompile(`[↑↓] (\d+) more`)
	resize := func(model tea.Model, width, height int) tea.Model {
		updated, _ := model.Update(tea.WindowSizeMsg{Width: width, Height: height})
		return updated
	}
	for _, choices := range []int{3, 4} {
		labels := append(append([]string(nil), rowLabels[:choices]...), "Apply")
		model := NewSetupModel(config.Default(), nil, nil, nil, nil)
		if choices == 4 {
			model = model.WithCompletion("zsh", "/Users/someone/.zsh/completions/_termp", "", func() ([]string, error) { return nil, nil })
		}
		failed, _ := model.Update(setupApplyResultMsg{err: errors.New("launchctl load failed: " + strings.Repeat("Input/output error\n", 9) + "end")})
		for width := 40; width <= 120; width += 16 {
			for height := 1; height <= 40; height++ {
				shown := map[int]int{} // choices on screen without an error, by cursor
				for _, start := range []tea.Model{model, failed} {
					current := resize(start, width, height)
					for cursor, label := range labels {
						view := current.View()
						hasError := start.(SetupModel).err != nil
						where := fmt.Sprintf("%d choices at %dx%d, cursor %d, error %v", choices, width, height, cursor, hasError)
						if lipgloss.Height(view) > height || lipgloss.Width(view) > width {
							t.Fatalf("%s: view is %dx%d:\n%s", where, lipgloss.Width(view), lipgloss.Height(view), view)
						}
						if strings.Contains(view, tooShort) {
							if height >= 3 {
								t.Fatalf("%s: there is room for a choice:\n%s", where, view)
							}
							// A string, because the models share one choices slice.
							before := resize(current, 120, 40).View()
							for _, key := range []tea.KeyMsg{{Type: tea.KeySpace}, {Type: tea.KeyRight}, {Type: tea.KeyEnter}, {Type: tea.KeyDown}, {Type: tea.KeyUp}} {
								updated, cmd := current.Update(key)
								if cmd != nil || resize(updated, 120, 40).View() != before {
									t.Fatalf("%s: %q changed the model behind the too-short message", where, key)
								}
							}
							break // Down is ignored too
						}
						if !regexp.MustCompile("› " + label).MatchString(view) {
							t.Fatalf("%s: the row under the cursor is not visible:\n%s", where, view)
						}
						states := strings.Count(view, "○ Off") + strings.Count(view, "● On")
						rows := states
						if strings.Contains(view, "  Apply") || strings.Contains(view, "› Apply") {
							rows++
						}
						for _, more := range moreRows.FindAllStringSubmatch(view, -1) {
							hidden, _ := strconv.Atoi(more[1])
							rows += hidden
						}
						if rows != len(labels) {
							t.Fatalf("%s: %d of %d rows are visible or counted:\n%s", where, rows, len(labels), view)
						}
						if hasError {
							if states < shown[cursor] || !strings.Contains(view, "setup failed: ") {
								t.Fatalf("%s: the error hid a choice, or is not visible:\n%s", where, view)
							}
						} else {
							shown[cursor] = states
							if height < choices+8 && !strings.Contains(view, "q quit") {
								t.Fatalf("%s: key hint is not visible:\n%s", where, view)
							}
						}
						if updated, _ := current.Update(tea.KeyMsg{Type: tea.KeySpace}); updated.View() == view {
							t.Fatalf("%s: space changed nothing on screen:\n%s", where, view)
						}
						current, _ = current.Update(tea.KeyMsg{Type: tea.KeyDown})
					}
				}
			}
		}
	}
}

// Space acts on the row under the cursor, so at every size that row shows its whole question or
// a recognisable part of it, and its whole state; or setup says that the terminal is too small
// and the keys do nothing (#851).
func TestSetupNeverChangesAChoiceWhoseStateIsCut(t *testing.T) {
	const minWidth, minHeight = 29, 3
	row := regexp.MustCompile(`(?m)^│ ([› ]) (.+?) +│ (○ Off|● On)(?: |$)`)
	for _, choices := range []int{3, 4} {
		// Built anew for each case: copies of a model share one choices slice.
		build := func(states, cursor, width, height int, err error) tea.Model {
			model := NewSetupModel(config.Default(), nil, nil, nil, nil)
			if choices == 4 {
				model = model.WithCompletion("bash", "/home/al/.local/share/bash-completion/completions/termp", "", func() ([]string, error) { return nil, nil })
			}
			for i := range model.choices {
				model.choices[i].value = states>>i&1 == 1
			}
			model.cursor, model.err = cursor, err
			updated, _ := model.Update(tea.WindowSizeMsg{Width: width, Height: height})
			return updated
		}
		check := func(cursor, states, width, height int, err error) {
			model := build(states, cursor, width, height, err)
			view := model.View()
			where := fmt.Sprintf("%dx%d, cursor %d of %d choices, states %b, error %v", width, height, cursor, choices, states, err != nil)
			if lipgloss.Width(view) > width || lipgloss.Height(view) > height {
				t.Fatalf("%s: view is %dx%d:\n%s", where, lipgloss.Width(view), lipgloss.Height(view), view)
			}
			if width < minWidth || height < minHeight {
				message := "terminal too narrow for setup ctrl+c quit"
				if height < minHeight {
					message = "terminal too short for setup"
				}
				// Only the size of the terminal may cut the message.
				shown := strings.Join(strings.Fields(view), " ")
				if shown == "" || err == nil && !strings.HasPrefix(strings.ReplaceAll(message, " ", ""), strings.ReplaceAll(shown, " ", "")) ||
					width >= 8 && height >= 5 && !strings.HasPrefix(shown, strings.TrimSuffix(message, " ctrl+c quit")) {
					t.Fatalf("%s: want %q:\n%s", where, message, view)
				}
				// No key in this order undoes the others, so one look at the end is enough.
				for _, press := range []string{" ", "down", "right", "j", "down", "up", "k", "enter"} {
					var cmd tea.Cmd
					if model, cmd = model.Update(key(press)); cmd != nil {
						t.Fatalf("%s: %q returned a command", where, press)
					}
				}
				model, _ = model.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
				if after := model.View(); after != build(states, cursor, 120, 40, err).View() {
					t.Fatalf("%s: a key changed the model behind the message:\n%s", where, after)
				}
				return
			}
			selected, seen := 0, map[string]bool{}
			for _, match := range row.FindAllStringSubmatch(view, -1) {
				if match[1] == "›" {
					selected++
				}
				if seen[match[2]] {
					t.Fatalf("%s: two choices read %q:\n%s", where, match[2], view)
				}
				seen[match[2]] = true
			}
			if len(seen) != strings.Count(view, "○")+strings.Count(view, "●") {
				t.Fatalf("%s: a visible state does not read On or Off:\n%s", where, view)
			}
			if cursor < choices && selected != 1 || cursor == choices && !strings.Contains(view, "› Apply") {
				t.Fatalf("%s: the row under the cursor and its state are not visible:\n%s", where, view)
			}
			if cursor == 2 && !regexp.MustCompile(`› Show (your )?working dir`).MatchString(view) {
				t.Fatalf("%s: the working directory choice is not recognisable:\n%s", where, view)
			}
			if updated, _ := model.Update(key(" ")); updated.View() == view {
				t.Fatalf("%s: space changed nothing on screen:\n%s", where, view)
			}
		}
		cases := (choices + 1) << choices // cursor positions times On/Off combinations
		for _, width := range []int{35, 34, minWidth, minWidth - 1} {
			for _, height := range []int{24, minHeight} {
				for n := range cases {
					check(n>>choices, n%(1<<choices), width, height, nil)
				}
			}
		}
		// Every case at every size takes minutes, so each size takes the next one.
		n := 0
		for width := 120; width >= 1; width-- {
			for height := 30; height >= 1; height-- {
				var err error
				if n%7 == 0 {
					err = errors.New("permission denied")
				}
				check(n%cases>>choices, n%(1<<choices), width, height, err)
				n++
			}
		}
	}
}

func TestSetupResizeKeepsTheCursorOnItsChoice(t *testing.T) {
	var model tea.Model = NewSetupModel(config.Default(), nil, nil, nil, nil)
	unsized := model.View()
	model, _ = model.Update(tea.WindowSizeMsg{})
	if model.View() != unsized || !strings.Contains(unsized, "Apply") {
		t.Fatalf("a zero size changed the first frame:\n%s", model.View())
	}
	for range 2 {
		model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	}
	model, _ = model.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	before := model.View()
	for _, size := range [][2]int{{80, 13}, {80, 7}, {80, 3}, {80, 1}, {80, 3}, {80, 4}, {40, 24}, {29, 24}, {28, 24}, {1, 24}, {1, 1}, {29, 3}, {80, 24}} {
		width, height := size[0], size[1]
		model, _ = model.Update(tea.WindowSizeMsg{Width: width, Height: height})
		if visible := strings.Contains(model.View(), "› Show "); visible != (width >= 29 && height >= 3) {
			t.Fatalf("%dx%d: cursor row visible = %v:\n%s", width, height, visible, model.View())
		}
	}
	if model.View() != before {
		t.Fatalf("resizing changed a choice:\n%s", model.View())
	}
}

func TestSetupKeyHintFitsNarrowTerminal(t *testing.T) {
	model := NewSetupModel(config.Default(), nil, nil, nil, nil)
	for width := 60; width >= 6; width-- {
		updated, _ := model.Update(tea.WindowSizeMsg{Width: width, Height: 24})
		want := "q quit"
		if width < 29 { // the question that q asks does not fit
			want = "ctrl+c quit"
		}
		if view := strings.Join(strings.Fields(updated.View()), " "); !strings.Contains(view, want) {
			t.Fatalf("%d columns: key hint lost its end (#807, #887):\n%s", width, updated.View())
		}
	}
}
