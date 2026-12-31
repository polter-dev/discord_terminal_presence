package service

import (
	"strings"
	"testing"
)

const nonASCIITail = `\AppData\Local\Programs\termp\`

// queriedTask is what `schtasks /Query /XML` prints: no byte order mark, a UTF-16 header.
func queriedTask(user, folder string) string {
	return "<?xml version=\"1.0\" encoding=\"UTF-16\"?>\r\r\n" +
		"<Task version=\"1.2\" xmlns=\"http://schemas.microsoft.com/windows/2004/02/mit/task\">\r\r\n" +
		"  <Triggers>\r\r\n    <LogonTrigger>\r\r\n      <UserId>" + user + "</UserId>\r\r\n    </LogonTrigger>\r\r\n  </Triggers>\r\r\n" +
		"  <Actions Context=\"Author\">\r\r\n    <Exec>\r\r\n      <Command>" + folder + nonASCIITail + "termpw.exe</Command>\r\r\n    </Exec>\r\r\n  </Actions>\r\r\n</Task>"
}

// TestWindowsTaskOwnershipOutsideASCII covers the reading side of #1063, with bytes captured
// on Windows. That the query is made in UTF-8 is checked there, by windows-autostart-verify.ps1.
func TestWindowsTaskOwnershipOutsideASCII(t *testing.T) {
	for _, tt := range []struct {
		name, folder, printed, user string
		own                         bool
	}{
		{"plain", `C:\Users\Jose`, `C:\Users\Jose`, `PC\Jose`, true},
		{"e acute", `C:\Users\José`, "C:\\Users\\Jos\xc3\xa9", `PC\José`, true},
		{"CJK", `C:\Users\李明`, "C:\\Users\\\xe6\x9d\x8e\xe6\x98\x8e", `PC\李明`, true},
		{"emoji", "C:\\Users\\a\U0001F600b", "C:\\Users\\a\xf0\x9f\x98\x80b", `PC\Jose`, true},
		{"account with e acute", `C:\Users\Jose`, `C:\Users\Jose`, "PC\\Ren\xc3\xa9e", true},
		{"another folder without the accent", `C:\Users\José`, `C:\Users\Jose`, `PC\Jose`, false},
		{"another folder with the accent", `C:\Users\Jose`, `C:\Users\José`, `PC\Jose`, false},
		// What the query printed before #1063: a lost letter proves nothing.
		{"letter lost as ?", `C:\Users\José`, `C:\Users\Jos?`, `PC\Jose`, false},
		{"letter in code page 437", `C:\Users\José`, "C:\\Users\\Jos\x82", `PC\Jose`, false},
		{"account in code page 437", `C:\Users\Jose`, `C:\Users\Jose`, "PC\\Ren\x82e", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			runner := &recordingRunner{fail: map[string]error{}, out: map[string]string{
				"schtasks /Query /TN " + TaskName + " /XML": queriedTask(tt.user, tt.printed),
			}}
			state := Manager{GOOS: "windows", Runner: runner, Executable: tt.folder + nonASCIITail + "termp.exe"}.Status()
			if state.Installed != tt.own || state.ForeignTask == tt.own {
				t.Fatalf("installed=%t foreign=%t, want own=%t: %s", state.Installed, state.ForeignTask, tt.own, state.Message)
			}
		})
	}
}

// TestWindowsRollbackKeepsLettersOutsideASCII covers #1063: /Create reads a file without a
// byte order mark in the ANSI code page, so the queried bytes cannot be handed back as they are.
func TestWindowsRollbackKeepsLettersOutsideASCII(t *testing.T) {
	previous := queriedTask(`PC\Renée`, "C:\\Users\\李明 a\U0001F600b José")
	runner := &windowsRollbackRunner{taskXML: []byte(previous), runFailures: 1}
	_, err := Manager{GOOS: "windows", Runner: runner}.Install(`C:\termp.exe`, true)
	if err == nil || !strings.Contains(err.Error(), "schtasks run failed") {
		t.Fatalf("Install() error = %v, want schtasks run failure", err)
	}
	if want := "\xff\xfe" + string(utf16LE(previous)); string(runner.taskXML) != want {
		t.Fatalf("restored definition = %q, want %q", runner.taskXML, want)
	}

	// Bytes that are not UTF-8 have lost a letter: restoring them would store another path.
	runner = &windowsRollbackRunner{taskXML: []byte(queriedTask(`PC\Jose`, "C:\\Users\\Jos\x82")), runFailures: 1}
	_, err = Manager{GOOS: "windows", Runner: runner}.Install(`C:\termp.exe`, true)
	if err == nil || !strings.Contains(err.Error(), "could not be captured before it was replaced") {
		t.Fatalf("Install() error = %v, want the unsnapshotted-task warning", err)
	}
}
