package tui

import (
	"errors"
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/lipgloss/table"
	"github.com/charmbracelet/x/ansi"
	"github.com/polter-dev/discord_terminal_presence/internal/config"
	"github.com/polter-dev/discord_terminal_presence/internal/terminaltext"
)

// SetupSaveFunc persists the setup config and returns the path written.
type SetupSaveFunc func(config.Config) (string, error)

// SetupInstallFunc installs autostart for exe.
type SetupInstallFunc func(exe string) error

// SetupUninstallFunc removes autostart.
type SetupUninstallFunc func() error

// SetupInstalledFunc reports whether autostart is currently installed.
type SetupInstalledFunc func() (bool, error)

// SetupExeFunc resolves the executable path used for autostart.
type SetupExeFunc func() (string, error)

// SetupSkipAutostartError makes setup skip autostart and still save the config,
// reporting Err as a warning instead of failing. A SetupExeFunc returns it for a
// binary `termp autostart install` would refuse (#664); a SetupInstallFunc or
// SetupUninstallFunc returns it when it refused before changing anything (#830), or when
// the service manager would not carry the change out (#897).
type SetupSkipAutostartError struct {
	Err        error
	Unfinished bool // a part of the change may have been made
}

func (e SetupSkipAutostartError) Error() string { return e.Err.Error() }
func (e SetupSkipAutostartError) Unwrap() error { return e.Err }

// SetupCompletionInstallFunc installs shell completion and returns modified paths.
type SetupCompletionInstallFunc func() ([]string, error)

type setupChoice struct {
	label string
	short string // shown when label does not fit the terminal
	value bool
	apply func(*config.Config, bool)
}

// SetupModel is the testable Bubble Tea onboarding wizard.
type SetupModel struct {
	choices           []setupChoice
	cursor            int
	step              int
	save              SetupSaveFunc
	install           SetupInstallFunc
	uninstall         SetupUninstallFunc
	installed         SetupInstalledFunc
	exe               SetupExeFunc
	installCompletion SetupCompletionInstallFunc
	completionChoice  int
	completionPath    string
	completionNote    string
	cfg               config.Config
	path              string
	err               error
	applied           bool
	applying          bool
	autostart         string
	autostartWarning  string
	completion        string
	width             int
	height            int
	styles            styles
	applyConfirm      ConfirmDialog
	exitConfirm       *ConfirmDialog
}

type setupApplyResultMsg struct {
	cfg        config.Config
	path       string
	autostart  string
	warning    string
	completion string
	err        error
}

// NewSetupModel creates the onboarding wizard seeded from cfg.
func NewSetupModel(cfg config.Config, save SetupSaveFunc, install SetupInstallFunc, uninstall SetupUninstallFunc, exe SetupExeFunc, installed ...SetupInstalledFunc) SetupModel {
	model := SetupModel{
		cfg:       cfg,
		save:      save,
		install:   install,
		uninstall: uninstall,
		exe:       exe,
		choices: []setupChoice{
			{
				label: "Start termp automatically at login? (recommended)",
				short: "Start at login?",
				value: cfg.StartAtLogin,
				apply: func(c *config.Config, v bool) {
					c.StartAtLogin = v
				},
			},
			{
				label: "Automatically install updates?",
				short: "Install updates?",
				value: cfg.AutoUpdate,
				apply: func(c *config.Config, v bool) {
					c.AutoUpdate = v
				},
			},
			{
				label: "Show your working directory on Discord?",
				short: "Show working directory?",
				value: cfg.Privacy.ShowDirectory,
				apply: func(c *config.Config, v bool) {
					c.Privacy.ShowDirectory = v
				},
			},
		},
		styles:           defaultStyles(cfg.UI.AccentColor),
		applyConfirm:     NewConfirmDialog("Apply these settings?", ConfirmYes, cfg.UI.AccentColor),
		completionChoice: -1,
	}
	if len(installed) > 0 {
		model.installed = installed[0]
	}
	return model
}

// WithCompletion adds an explicit, default-off completion installation choice.
// path is displayed before install is called: in the choice, or in the confirmation
// when the terminal is too narrow for it there, as far as its height allows.
func (m SetupModel) WithCompletion(shell, path, note string, install SetupCompletionInstallFunc) SetupModel {
	if shell == "" || path == "" || install == nil {
		return m
	}
	m.completionChoice = len(m.choices)
	m.installCompletion = install
	m.completionPath = path
	m.completionNote = note
	m.choices = append(m.choices, setupChoice{
		label: fmt.Sprintf("Install shell completion for %s? (writes %s)", shell, path),
		short: fmt.Sprintf("Install %s completion?", shell),
		value: false,
	})
	return m
}

// SetupConfig returns the config produced by the wizard.
func (m SetupModel) SetupConfig() config.Config {
	return m.cfg
}

// Applied reports whether Apply completed successfully.
func (m SetupModel) Applied() bool {
	return m.applied
}

// AutostartWarning returns why the applied setup skipped autostart, or "".
func (m SetupModel) AutostartWarning() string {
	return m.autostartWarning
}

// completionCommand returns the line the completion note asks the user to add: the last
// line of a longer note, or the text between the backticks of a single-line one.
func (m SetupModel) completionCommand() string {
	command := m.completionNote
	if i := strings.LastIndexByte(command, '\n'); i >= 0 {
		command = command[i+1:]
	} else if parts := strings.Split(command, "`"); len(parts) == 3 {
		command = parts[1]
	}
	return terminaltext.Sanitize(command)
}

// WideCompletionNote returns the installed completion's note when the command in it is
// wider than the terminal, or "". Rows copied from the summary then contain line breaks,
// so the caller prints the note for the terminal itself to wrap (#783).
func (m SetupModel) WideCompletionNote() string {
	if m.width <= 0 || !strings.HasSuffix(m.completion, "\n"+m.completionNote) || lipgloss.Width(m.completionCommand()) <= m.width {
		return ""
	}
	return renderTerminalLines(lipgloss.NewStyle(), m.completionNote)
}

// Err returns the latest setup error.
func (m SetupModel) Err() error {
	return m.err
}

func (m SetupModel) Init() tea.Cmd {
	return nil
}

func (m SetupModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case setupApplyResultMsg:
		m.applying = false
		if msg.err != nil {
			m.err = msg.err
			m.applied = false
			m.step = 0
			return m, nil
		}
		m.cfg = msg.cfg
		m.path = msg.path
		m.autostart = msg.autostart
		m.autostartWarning = msg.warning
		m.completion = msg.completion
		m.err = nil
		m.applied = true
		m.step = 2
		return m, nil
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
	case tea.KeyMsg:
		if msg.String() == "ctrl+c" {
			return m, tea.Quit
		}
		if m.applying {
			return m, nil
		}
		if m.exitConfirm != nil {
			if msg.String() == "backspace" {
				m.exitConfirm = nil
				return m, nil
			}
			if _, visible := m.exitConfirm.Screen(m.width, m.height); !visible {
				return m, nil
			}
			dialog, selected := m.exitConfirm.Update(msg)
			m.exitConfirm = &dialog
			if selected {
				if dialog.Highlighted() == ConfirmYes {
					return m, tea.Quit
				}
				m.exitConfirm = nil
			}
			return m, nil
		}
		if msg.String() == "esc" || msg.String() == "q" {
			dialog := NewConfirmDialog("Are you sure you want to exit?", ConfirmYes, m.cfg.UI.AccentColor)
			m.exitConfirm = &dialog
			return m, nil
		}
		if m.step == 1 {
			if _, visible := m.applyConfirm.Screen(m.width, m.height); !visible {
				return m, nil
			}
			dialog, selected := m.applyConfirm.Update(msg)
			m.applyConfirm = dialog
			if selected {
				if dialog.Highlighted() == ConfirmYes {
					m.step = 0
					return m.startApply()
				} else {
					m.step = 0
				}
			}
			return m, nil
		}
		if m.step == 0 && m.tooSmall() != "" {
			return m, nil // no choice is on screen, so no key may act on one (#813, #851)
		}
		switch msg.String() {
		case "up", "k":
			if m.step == 0 {
				m.moveSetup(-1)
			}
		case "down", "j":
			if m.step == 0 {
				m.moveSetup(1)
			}
		case " ":
			switch m.step {
			case 0:
				if m.setupActionFocused() {
					m.applyConfirm = NewConfirmDialog("Apply these settings?", ConfirmYes, m.cfg.UI.AccentColor)
					m.step = 1
				} else {
					m.choices[m.cursor].value = !m.choices[m.cursor].value
				}
			}
		case "right":
			if m.step == 0 && !m.setupActionFocused() {
				m.choices[m.cursor].value = !m.choices[m.cursor].value
			}
		case "enter":
			switch m.step {
			case 0:
				m.applyConfirm = NewConfirmDialog("Apply these settings?", ConfirmYes, m.cfg.UI.AccentColor)
				m.step = 1
			case 2:
				return m, tea.Quit
			}
		}
	}
	return m, nil
}

func (m SetupModel) View() string {
	var b strings.Builder
	b.WriteString(m.styles.title.Render("termp setup"))
	if m.short() {
		b.WriteByte('\n')
	} else {
		b.WriteString("\n\n")
	}
	if m.exitConfirm != nil {
		b.WriteString(m.exitConfirm.View())
		return m.fitView(m.exitConfirm.viewIn(b.String(), "", m.width, m.height))
	}
	switch m.step {
	case 0:
		b.WriteString(m.choicesTable(true))
		if m.short() {
			b.WriteByte('\n')
		} else {
			b.WriteString("\n\n")
			b.WriteString(m.keyHint())
			b.WriteString("\n\n")
		}
		label := "Apply"
		if m.applying {
			label = "Applying…"
		}
		b.WriteString(m.actionButton(label, m.setupActionFocused()).String())
		banner := ""
		if m.err != nil {
			banner = renderTerminalLines(m.styles.error.Width(m.width), "setup failed: "+m.err.Error())
			b.WriteString("\n\n")
			b.WriteString(banner)
		}
		if m.tooSmall() != "" || m.height > 0 && lipgloss.Height(b.String()) > m.height {
			return m.fitView(m.tightView(label, banner))
		}
	case 1:
		detail := ""
		if i := m.completionChoice; i >= 0 && m.choices[i].value && !m.labelFits(m.choices[i].label) {
			// Break only at the edge: Style.Width would also break the path at hyphens.
			detail = ansi.Hardwrap(terminaltext.Sanitize("Completion file: "+m.completionPath), m.width, true)
			b.WriteString(detail)
			b.WriteString("\n\n")
		}
		b.WriteString(m.applyConfirm.View())
		return m.fitView(m.applyConfirm.viewIn(b.String(), detail, m.width, m.height))
	case 2:
		summary := m.summary()
		wrapped := lipgloss.NewStyle().Width(m.width).Render(summary)
		if command := m.completionCommand(); m.width > 0 && command != "" && !strings.Contains(wrapped, command) {
			// Give the command its own rows: Style.Width would also break it inside a
			// path at hyphens, and pad the gap (#783).
			rows := command
			if m.WideCompletionNote() != "" {
				// A pasted line break is harmless to the shell only at the last space, before
				// 2>/dev/null or $fpath. When that is too far right, break at the edge.
				rows = ansi.Hardwrap(command, m.width, true)
				if i := strings.LastIndexByte(command, ' '); i >= 0 && lipgloss.Width(command[:i]) <= m.width {
					rows = command[:i] + "\n" + command[i+1:]
				}
				// Only the whole line is exact, so point at it, in place of a blank row.
				rows += "\n(printed whole on exit)"
				summary = strings.Replace(summary, "termp start\n\n", "termp start\n", 1)
			}
			summary = strings.NewReplacer(" `"+command+"` ", "\n"+rows+"\n", command, rows).Replace(summary)
			wrapped = lipgloss.NewStyle().Width(m.width).Render(summary)
		}
		b.WriteString(wrapped)
		m.height = 0 // keep the closing guidance: Bubble Tea drops top lines instead
	}
	return m.fitView(b.String())
}

func (m SetupModel) keyHint() string {
	return m.styles.muted.Render(fitHint(m.width,
		"↑/↓ move · space toggle · enter to apply · q quit",
		"↑/↓ · space · enter apply · q quit",
		"↑/↓ · space · enter · q quit"))
}

// tooSmall returns what the choices screen says when it has no room for one choice, the line
// that counts the rows out of view, and the key hint or the error, or is too narrow to show a
// recognisable question next to its state (#851). It returns "" when there is room.
func (m SetupModel) tooSmall() string {
	const minWidth = stateColumns + 17 // "Show working dir…"
	switch {
	case m.height > 0 && m.height < 3:
		return "terminal too short for setup"
	case m.width > 0 && m.width < minWidth:
		return ansi.Wrap("terminal too narrow for setup"+quitHint, m.width, "")
	}
	return ""
}

// tightView is the choices screen when the whole one does not fit the terminal. The keys
// act on the choices, so the row under the cursor always stays, and the error (banner, or
// "") is cut to the height left (#776, #813).
func (m SetupModel) tightView(label, banner string) string {
	const notice = "full error printed on exit"
	table := m.choicesTable(true)
	button := m.actionButton(label, m.setupActionFocused()).UnsetBorderStyle().String()
	view := table + "\n" + m.keyHint() + "\n" + button
	tooSmall := m.tooSmall()
	if tooSmall != "" {
		view = tooSmall
	}
	room := m.height - lipgloss.Height(view)
	var lines []string
	if banner != "" {
		lines = strings.Split(banner, "\n")
	}
	if len(lines) > max(room, 1) {
		if room > 1 {
			// The first lines name what failed; later ones are advice or rollback errors.
			lines = append(lines[:room-1], m.styles.error.Render("… "+notice))
		} else {
			lines = []string{m.styles.error.Render("setup failed: " + notice)}
		}
	}
	switch {
	case tooSmall != "":
		// The message stands alone, with the error under it.
	case room < 0:
		return m.choicesWindow(table, button, lines)
	case room == 0 && banner != "":
		return lines[0] + "\n" + table + "\n" + button
	}
	return strings.Join(append([]string{view}, lines...), "\n")
}

// choicesWindow drops the table's frame and header, then shows the rows (Apply is the last)
// that fit around the cursor and counts the others. The error replaces the key hint before
// any row goes, so the same rows show with and without an error.
func (m SetupModel) choicesWindow(table, button string, head []string) string {
	rows := append(strings.Split(table, "\n")[3:3+len(m.choices)], button)
	if len(head) == 0 || len(head)+1+len(rows) <= m.height {
		head = append(head, m.keyHint())
	}
	if m.height > len(rows) {
		return strings.Join(append(head, rows...), "\n")
	}
	visible := m.height - 2 // the head and the count
	top := min(max(m.cursor-visible/2, 0), len(rows)-visible)
	var more []string
	if top > 0 {
		more = append(more, fmt.Sprintf("↑ %d more", top))
	}
	if below := len(rows) - top - visible; below > 0 {
		more = append(more, fmt.Sprintf("↓ %d more", below))
	}
	rows = append(rows[top:top+visible], m.styles.muted.Render(strings.Join(more, " · ")))
	return strings.Join(append(head, rows...), "\n")
}

func (m SetupModel) fitView(view string) string {
	if m.width > 0 {
		view = truncateBlock(view, m.width)
	}
	if m.height > 0 {
		view = lipgloss.NewStyle().MaxHeight(m.height).Render(view)
	}
	return view
}

func (m *SetupModel) moveSetup(delta int) {
	itemCount := len(m.choices) + 1
	m.cursor = (m.cursor + delta + itemCount) % itemCount
}

func (m SetupModel) setupActionFocused() bool {
	return m.cursor == len(m.choices)
}

// stateColumns is what a choice row needs besides its label to show the whole state: cursor (2),
// left border and label padding (3), middle border and state padding (2) and the state (5).
const stateColumns = 12

// labelFits reports whether a choice label leaves room for the State column.
func (m SetupModel) labelFits(label string) bool {
	const rest = stateColumns + 2 // and the right padding and border
	return m.width <= 0 || lipgloss.Width(terminaltext.Sanitize(label))+rest <= m.width
}

func (m SetupModel) short() bool {
	return m.height > 0 && m.height <= 12
}

func (m SetupModel) choicesTable(interactive bool) string {
	rows := make([][]string, 0, len(m.choices))
	for i, choice := range m.choices {
		label := choice.label
		if !m.labelFits(label) {
			// The right border may go off the edge, but never the state (#851).
			label = ansi.Truncate(choice.short, m.width-stateColumns, "…")
		}
		if interactive && i == m.cursor {
			label = "› " + label
		} else {
			label = "  " + label
		}
		state := "○ Off"
		if choice.value {
			state = "● On"
		}
		rows = append(rows, []string{label, state})
	}

	return table.New().
		Headers("Question", "State").
		Rows(rows...).
		Border(lipgloss.RoundedBorder()).
		BorderStyle(m.styles.focusedBorder).
		BorderRow(false).
		StyleFunc(func(rowIndex, columnIndex int) lipgloss.Style {
			style := terminalTextStyle(lipgloss.NewStyle().Padding(0, 1))
			switch {
			case rowIndex == table.HeaderRow:
				return style.Inherit(m.styles.title)
			case columnIndex == 1 && m.choices[rowIndex].value:
				return style.Inherit(m.styles.success)
			case columnIndex == 1:
				return style.Inherit(m.styles.muted)
			case interactive && rowIndex == m.cursor:
				return style.Inherit(m.styles.selected)
			default:
				return style
			}
		}).
		String()
}

func (m SetupModel) actionButton(label string, focused bool) lipgloss.Style {
	buttonLabel := "  " + label
	if focused {
		buttonLabel = "› " + label
	}
	return accentButtonStyle(focused, m.cfg.UI.AccentColor).SetString(buttonLabel)
}

func (m SetupModel) startApply() (tea.Model, tea.Cmd) {
	if m.applying {
		return m, nil
	}
	cfg := m.cfg
	for _, choice := range m.choices {
		if choice.apply != nil {
			choice.apply(&cfg, choice.value)
		}
	}
	m.applying = true
	m.err = nil
	m.applied = false
	original := m.cfg
	installCompletion := m.installCompletion
	completionSelected := m.completionChoice >= 0 && m.choices[m.completionChoice].value
	completionNote := m.completionNote
	return m, func() tea.Msg {
		result := applySetup(original, cfg, m.save, m.install, m.uninstall, m.exe, m.installed)
		if installCompletion == nil {
			return result // no choice was offered, so the summary has no completion line
		}
		if result.err != nil || !completionSelected {
			result.completion = "not installed"
			return result
		}
		paths, err := installCompletion()
		if err != nil {
			result.completion = fmt.Sprintf("failed: install shell completion: %v", err)
			return result
		}
		result.completion = "installed: " + strings.Join(paths, ", ")
		if completionNote != "" {
			result.completion += "\n" + completionNote
		}
		return result
	}
}

func applySetup(original, desired config.Config, save SetupSaveFunc, install SetupInstallFunc, uninstall SetupUninstallFunc, exe SetupExeFunc, installed SetupInstalledFunc) setupApplyResultMsg {
	isInstalled, statusErr := false, error(nil)
	if installed != nil {
		isInstalled, statusErr = installed()
	}
	stateKnown := installed != nil && statusErr == nil
	// Reapply enabled autostart so setup also reconciles updated service definitions.
	installRequired := desired.StartAtLogin
	uninstallRequired := !desired.StartAtLogin && (!stateKnown || isInstalled)

	resolvedExe, warning := "", ""
	if installRequired && exe != nil {
		var err error
		resolvedExe, err = exe()
		var skip SetupSkipAutostartError
		if errors.As(err, &skip) {
			installRequired, warning = false, skip.Error()
		} else if err != nil {
			return setupApplyResultMsg{err: err}
		}
	}

	path := ""
	if save != nil {
		var err error
		path, err = save(desired)
		if err != nil {
			return setupApplyResultMsg{err: err}
		}
	}

	autostart := "already disabled"
	if desired.StartAtLogin {
		autostart = "already enabled"
	}
	var reconcileErr error
	if warning != "" {
		autostart = "skipped (the reason is printed when setup exits)"
	} else if installRequired {
		autostart = "installed"
		if install != nil {
			reconcileErr = install(resolvedExe)
		}
	} else if uninstallRequired {
		autostart = "removed"
		if uninstall != nil {
			reconcileErr = uninstall()
		}
	}
	var skip SetupSkipAutostartError
	if errors.As(reconcileErr, &skip) {
		warning, reconcileErr = skip.Error(), nil
		autostart = "skipped (the reason is printed when setup exits)"
		if uninstallRequired {
			autostart = "left unchanged and may still be on (the reason is printed when setup exits)"
		}
		if skip.Unfinished {
			autostart = "not finished (the reason is printed when setup exits)"
		}
	}
	if reconcileErr == nil {
		return setupApplyResultMsg{cfg: desired, path: path, autostart: autostart, warning: warning}
	}

	var autostartRollbackErr error
	if installRequired && stateKnown && !isInstalled && uninstall != nil && autostartWasMutated(installed) {
		if err := uninstall(); err != nil {
			autostartRollbackErr = fmt.Errorf("restore previous autostart state: %w", err)
		}
	}

	if save == nil {
		return setupApplyResultMsg{err: errors.Join(reconcileErr, autostartRollbackErr)}
	}
	_, rollbackErr := save(original)
	if rollbackErr != nil {
		return setupApplyResultMsg{err: errors.Join(reconcileErr, autostartRollbackErr, fmt.Errorf("restore previous config: %w", rollbackErr))}
	}
	return setupApplyResultMsg{err: errors.Join(reconcileErr, autostartRollbackErr)}
}

// autostartWasMutated reports whether a failed install left an autostart definition
// behind, given that the preflight proved there was none. It is what makes the
// compensating uninstall a cleanup rather than a second attempt at an operation the
// service layer already refused: an install that is turned down before it writes
// anything (a definition owned by another installation, for example) leaves the state
// exactly as it started, so uninstalling would fail for the same reason and report a
// restore that was never needed (#540). Unreadable state falls back to cleaning up,
// because an uninstall over an absent definition is a no-op on every platform.
func autostartWasMutated(installed SetupInstalledFunc) bool {
	if installed == nil {
		return true
	}
	current, err := installed()
	if err != nil {
		return true
	}
	return current
}

func (m SetupModel) summary() string {
	var b strings.Builder
	b.WriteString(m.styles.success.Render("Setup applied."))
	b.WriteString("\n\n")
	if m.path != "" {
		b.WriteString(renderTerminalText(lipgloss.NewStyle(), "Config: "+m.path))
		b.WriteByte('\n')
	}
	b.WriteString(renderTerminalText(lipgloss.NewStyle(), "Autostart: "+m.autostart))
	b.WriteByte('\n')
	if m.completion != "" {
		b.WriteString(renderTerminalLines(lipgloss.NewStyle(), "Completion: "+m.completion))
		b.WriteByte('\n')
	}
	b.WriteString("Run now: termp start\n\n")
	b.WriteString("You can disable autostart later with `termp uninstall`; re-run setup or edit config to change these choices.\n")
	return b.String()
}
