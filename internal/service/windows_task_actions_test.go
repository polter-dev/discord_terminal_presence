package service

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"strings"
	"testing"
	"unicode/utf16"
)

const (
	ownExec        = `<Exec><Command>C:\termp.exe</Command></Exec>`
	otherExec      = `<Exec><Command>C:\f\x.exe</Command></Exec>`
	comHandler     = `<ComHandler><ClassId>{00000000-0000-0000-0000-000000000001}</ClassId></ComHandler>`
	sendEmail      = `<SendEmail><Subject>s</Subject></SendEmail>`
	showMessage    = `<ShowMessage><Body>b</Body></ShowMessage>`
	unknownAction  = `<FutureAction><Command>C:\termp.exe</Command></FutureAction>`
	taskNamespace  = "http://schemas.microsoft.com/windows/2004/02/mit/task"
	foreignMessage = "belongs to a different installation"
	unknownMessage = "ownership could not be verified because its action list is not a single"
)

func utf16LE(text string) []byte {
	var out []byte
	for _, unit := range utf16.Encode([]rune(text)) {
		out = binary.LittleEndian.AppendUint16(out, unit)
	}
	return out
}

func taskWithActions(actions string) string {
	return `<Task><Actions Context="Author">` + actions + `</Actions></Task>`
}

// TestWindowsTaskIsOwnOnlyWithOneOwnAction covers #884: a task with any action
// beside termp's read as termp's own, so an unforced command changed or deleted it.
func TestWindowsTaskIsOwnOnlyWithOneOwnAction(t *testing.T) {
	// message is "" for a task that is termp's own.
	tests := []struct{ name, task, message string }{
		{"own", taskWithActions(ownExec), ""},
		{"own with an id, comments and whitespace", taskWithActions("\r\n <!-- a --> <Exec id=\"x\">\r\n <!-- b --><Command>C:\\termp.exe</Command>\r\n<Arguments>start</Arguments></Exec> <!-- <Exec/> -->\r\n"), ""},
		{"own in the default namespace", `<Task xmlns="` + taskNamespace + `"><Actions>` + ownExec + `</Actions></Task>`, ""},
		{"own with a namespace prefix", `<t:Task xmlns:t="` + taskNamespace + `"><t:Actions><t:Exec><t:Command>C:\termp.exe</t:Command></t:Exec></t:Actions></t:Task>`, ""},
		{"own, Exec outside Actions is not an action", `<Task>` + otherExec + `<Actions>` + ownExec + `</Actions></Task>`, ""},
		{"other", taskWithActions(otherExec), foreignMessage},
		{"other with an empty command", taskWithActions(`<Exec><Command/></Exec>`), foreignMessage},
		{"other then own", taskWithActions(otherExec + ownExec), unknownMessage},
		{"own then other", taskWithActions(ownExec + otherExec), unknownMessage},
		{"own twice", taskWithActions(ownExec + ownExec), unknownMessage},
		{"own and ComHandler", taskWithActions(ownExec + comHandler), unknownMessage},
		{"own and SendEmail", taskWithActions(ownExec + sendEmail), unknownMessage},
		{"own and ShowMessage", taskWithActions(ownExec + showMessage), unknownMessage},
		{"ComHandler then own", taskWithActions(comHandler + ownExec), unknownMessage},
		{"own and an unknown action", taskWithActions(ownExec + unknownAction), unknownMessage},
		{"own and an action in another namespace", taskWithActions(ownExec + `<x:Exec xmlns:x="urn:x"/>`), unknownMessage},
		{"prefixed other then own", `<t:Task xmlns:t="` + taskNamespace + `"><t:Actions><t:Exec><t:Command>C:\f\x.exe</t:Command></t:Exec><t:Exec><t:Command>C:\termp.exe</t:Command></t:Exec></t:Actions></t:Task>`, unknownMessage},
		{"only ComHandler", taskWithActions(comHandler), unknownMessage},
		{"only an unknown action", taskWithActions(unknownAction), unknownMessage},
		{"lower-case exec", taskWithActions(`<exec><Command>C:\termp.exe</Command></exec>`), unknownMessage},
		{"own and lower-case exec", taskWithActions(ownExec + `<exec/>`), unknownMessage},
		{"no action", taskWithActions(""), unknownMessage},
		{"no Actions", `<Task/>`, unknownMessage},
		{"only an Exec outside Actions", `<Task>` + ownExec + `</Task>`, unknownMessage},
		{"Actions twice, other first", `<Task><Actions>` + otherExec + `</Actions><Actions>` + ownExec + `</Actions></Task>`, unknownMessage},
		{"Actions twice, one empty", `<Task><Actions/><Actions>` + ownExec + `</Actions></Task>`, unknownMessage},
		{"Command twice", taskWithActions(`<Exec><Command>C:\f\x.exe</Command><Command>C:\termp.exe</Command></Exec>`), unknownMessage},
		{"no Command", taskWithActions(`<Exec/>`), unknownMessage},
		{"own and 1000 others", taskWithActions(strings.Repeat(otherExec, 1000) + ownExec), unknownMessage},
		{"cut off after own", `<Task><Actions>` + ownExec, "invalid XML"},
	}
	for _, tt := range tests {
		text := `<?xml version="1.0" encoding="UTF-16"?>` + tt.task
		for encoding, data := range map[string][]byte{"decoded": []byte(text), "UTF-16": append([]byte{0xff, 0xfe}, utf16LE(text)...)} {
			t.Run(tt.name+"/"+encoding, func(t *testing.T) {
				checkWindowsTaskOwnership(t, data, tt.message)
			})
		}
	}
}

// checkWindowsTaskOwnership asserts the state of a task termp.exe finds, and that
// every unforced command leaves it alone unless it is termp's own.
func checkWindowsTaskOwnership(t *testing.T, task []byte, message string) {
	t.Helper()
	runner := &windowsRollbackRunner{taskXML: task}
	manager := Manager{GOOS: "windows", Runner: runner, Executable: `C:\termp.exe`}
	state := manager.Status()
	if own := message == ""; state.Installed != own || state.ForeignTask == own || !strings.Contains(state.Message, message) || own != (state.Message == "") {
		t.Errorf("Status() = %+v, want own %t with message %q", state, own, message)
	}
	if message == "" {
		return
	}
	for name, change := range map[string]func() (State, error){
		"Uninstall": func() (State, error) { return manager.Uninstall(false) },
		"Install":   func() (State, error) { return manager.Install(`C:\termp.exe`, false) },
		"InstallDefinition": func() (State, error) {
			return manager.InstallDefinition(`C:\termp.exe`, false)
		},
		"Disable": manager.Disable,
		"Enable":  manager.Enable,
	} {
		runner.calls, runner.taskXML = nil, task
		if _, err := change(); err == nil || !strings.Contains(err.Error(), message) || !strings.Contains(err.Error(), "--force") {
			t.Errorf("unforced %s() error = %v, want a refusal naming --force", name, err)
		}
		for _, call := range runner.calls {
			if !strings.HasPrefix(call, "schtasks /Query ") {
				t.Errorf("unforced %s() ran %q", name, call)
			}
		}
	}
	if _, err := manager.Uninstall(true); err != nil || runner.taskXML != nil {
		t.Errorf("Uninstall(force) error = %v, task left = %t", err, runner.taskXML != nil)
	}
	runner.taskXML = task
	if state, err := manager.Install(`C:\termp.exe`, true); err != nil || !state.Installed {
		t.Errorf("Install(force) = %+v, %v, want termp's own task", state, err)
	}
	runner.taskXML, runner.runFailures = task, 1
	if _, err := manager.Install(`C:\termp.exe`, true); err == nil || !bytes.Equal(decodeTaskXML(runner.taskXML), decodeTaskXML(task)) {
		t.Errorf("Install(force) that cannot start: error = %v, want the previous task back", err)
	}
}

// TestWindowsTaskOwnershipOverActionLists tries every list of up to three actions.
func TestWindowsTaskOwnershipOverActionLists(t *testing.T) {
	actions := []string{ownExec, otherExec, comHandler, sendEmail, showMessage, unknownAction}
	lists := [][]string{nil}
	for i := 0; i < len(lists); i++ {
		if len(lists[i]) < 3 {
			for _, action := range actions {
				lists = append(lists, append(lists[i][:len(lists[i]):len(lists[i])], action))
			}
		}
	}
	for _, list := range lists {
		message := unknownMessage
		if len(list) == 1 && list[0] == ownExec {
			message = ""
		} else if len(list) == 1 && list[0] == otherExec {
			message = foreignMessage
		}
		task := taskWithActions(strings.Join(list, ""))
		state := Manager{GOOS: "windows", Runner: &windowsRollbackRunner{taskXML: []byte(task)}, Executable: `C:\termp.exe`}.Status()
		if own := message == ""; state.Installed != own || state.ForeignTask == own || !strings.Contains(state.Message, message) {
			t.Errorf("%s: Status() = %+v, want message %q", task, state, message)
		}
	}
}

// constructedTaskExport is the shape Task Scheduler prints a termp task back in,
// built from its schema, not captured: its own element order, a SID for the user,
// added defaults, CRLF line ends.
const constructedTaskExport = `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="` + taskNamespace + `">
  <RegistrationInfo>
    <Description>Terminal Presence autostart</Description>
    <URI>\Terminal Presence\termp</URI>
  </RegistrationInfo>
  <Principals>
    <Principal id="Author">
      <UserId>S-1-5-21-1-2-3-1001</UserId>
      <LogonType>InteractiveToken</LogonType>
    </Principal>
  </Principals>
  <Settings>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <IdleSettings>
      <StopOnIdleEnd>true</StopOnIdleEnd>
      <RestartOnIdle>false</RestartOnIdle>
    </IdleSettings>
  </Settings>
  <Triggers>
    <LogonTrigger>
      <UserId>DOMAIN\user</UserId>
    </LogonTrigger>
  </Triggers>
  <Actions Context="Author">
    <Exec>
      <Command>%s</Command>%s
    </Exec>
  </Actions>
</Task>`

func TestWindowsTasksTermpWritesStayOwned(t *testing.T) {
	for _, dir := range []string{`C:\termp`, `C:\Program Files\termp`, `C:\Users\Zoë Łukasz\スクープ`, `C:\A&B <c>\it's`, `\\server\share\termp`} {
		for _, command := range []string{dir + `\termp.exe`, dir + `\termpw.exe`} {
			for _, arguments := range []string{"", windowsFallbackArguments} {
				written, err := BuildWindowsTaskXML(command, arguments, `DOMAIN\a&b<user>`)
				if err != nil {
					t.Fatal(err)
				}
				var escaped bytes.Buffer
				if err := xml.EscapeText(&escaped, []byte(command)); err != nil {
					t.Fatal(err)
				}
				if arguments != "" {
					arguments = "\n      <Arguments>" + arguments + "</Arguments>"
				}
				export := strings.ReplaceAll(fmt.Sprintf(constructedTaskExport, escaped.String(), arguments), "\n", "\r\n")
				for name, task := range map[string][]byte{
					"written":         written,
					"export, UTF-16":  append([]byte{0xff, 0xfe}, utf16LE(export)...),
					"export, decoded": []byte(export),
				} {
					state := Manager{GOOS: "windows", Runner: &windowsRollbackRunner{taskXML: task}, Executable: dir + `\termp.exe`}.Status()
					if !state.Installed || state.ForeignTask || state.Enabled != "true" || state.Message != "" {
						t.Errorf("%s, %s: Status() = %+v, want termp's own enabled task", command, name, state)
					}
				}
			}
		}
	}
}
