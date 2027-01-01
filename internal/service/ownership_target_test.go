package service

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeDefinition(t *testing.T, goos, content string) string {
	t.Helper()
	fakeHome(t)
	path, err := systemdUnitPath()
	if goos == "darwin" {
		path, err = launchAgentPath()
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func plistWith(keys string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + Label + `</string>
	` + keys + `
	<key>RunAtLoad</key>
	<true/>
</dict>
</plist>
`
}

// A definition that does not provably run this termp must not be changed
// without --force (#729).
func TestUnixUnprovenTargetsRequireForce(t *testing.T) {
	folder := t.TempDir()
	current := unixPath(filepath.Join(folder, "termp"))
	hardLink, otherCase := unixPath(filepath.Join(folder, "presence")), unixPath(filepath.Join(folder, "TERMP"))
	if runtime.GOOS != "windows" { // where unixPath names no real file
		if err := os.WriteFile(current, nil, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(current, hardLink); err != nil {
			t.Fatal(err)
		}
		// The relative name leads to termp from here, but not from the service manager.
		t.Chdir(folder)
		if err := os.Symlink(current, "my-presence"); err != nil {
			t.Fatal(err)
		}
	}
	ownArguments := `<key>ProgramArguments</key><array><string>` + current + `</string><string>start</string></array>`
	definitions := []struct {
		name, goos, content string
		sameFile            string // another path of termp's file, which the row needs
	}{
		{"linux relative ExecStart", "linux", "[Service]\nExecStart=my-presence --quiet\n", ""},
		{"linux ExecStart with only a prefix", "linux", "[Service]\nExecStart=-\n", ""},
		{"darwin relative ProgramArguments", "darwin", plistWith(`<key>ProgramArguments</key><array><string>my-presence</string></array>`), ""},
		{"darwin Program before ProgramArguments", "darwin", plistWith(`<key>Program</key><string>/opt/other/wrapper</string>` + ownArguments), ""},
		{"darwin Program after ProgramArguments", "darwin", plistWith(ownArguments + `<key>Program</key><string>/opt/other/wrapper</string>`), ""},
		// Apple's parser keeps white space in keys and values, so launchd runs another file (#1044).
		{"darwin padded Program key", "darwin", plistWith(`<key> Program </key><string>` + current + `</string><key>ProgramArguments</key><array><string>/opt/other/tool</string></array>`), ""},
		{"darwin padded ProgramArguments key", "darwin", plistWith(strings.Replace(ownArguments, "<key>", "<key>\n", 1)), ""},
		{"darwin padded Program", "darwin", plistWith(`<key>Program</key><string>` + current + ` </string>`), ""},
		{"darwin padded first ProgramArguments entry", "darwin", plistWith(`<key>ProgramArguments</key><array><string>` + current + ` </string><string>start</string></array>`), ""},
		{"darwin white space as Program", "darwin", plistWith(`<key>Program</key><string>  </string>`), ""},
		{"darwin white space as first ProgramArguments entry", "darwin", plistWith(`<key>ProgramArguments</key><array><string> </string><string>start</string></array>`), ""},
		// The last of two equal keys wins, as in Apple's parser.
		{"darwin duplicate Program, white space last", "darwin", plistWith(`<key>Program</key><string>` + current + `</string><key>Program</key><string>  </string>`), ""},
		{"darwin duplicate Program, another program last", "darwin", plistWith(`<key>Program</key><string>` + current + `</string><key>Program</key><string>/opt/other/tool</string>`), ""},
		{"darwin duplicate ProgramArguments, another program last", "darwin", plistWith(ownArguments + `<key>ProgramArguments</key><array><string>/opt/other/tool</string></array>`), ""},
		// Apple's parser stops at the end of the plist; launchd refuses a file that goes on (#1053).
		{"darwin keys after the plist", "darwin", plistWith(`<key>Program</key><string>/opt/other/tool</string>`) + `<key>Program</key><string>` + current + `</string>`, ""},
		{"darwin second plist", "darwin", plistWith(`<key>Program</key><string>/opt/other/tool</string>`) + plistWith(`<key>Program</key><string>`+current+`</string>`), ""},
		{"darwin keys after a dict without a plist element", "darwin", `<dict><key>Program</key><string>/opt/other/tool</string></dict><key>Program</key><string>` + current + `</string>`, ""},
		{"darwin other keys after the plist", "darwin", plistWith(ownArguments) + `<key>Program</key><string>/opt/other/tool</string>`, ""},
		{"darwin other keys after a dict without a plist element", "darwin", `<dict>` + ownArguments + `</dict><key>Program</key><string>/opt/other/tool</string>`, ""},
		{"darwin text after the plist", "darwin", plistWith(ownArguments) + "x", ""},
		{"darwin text after a dict without a plist element", "darwin", `<dict>` + ownArguments + `</dict>x`, ""},
		{"darwin processing instruction after the plist", "darwin", plistWith(ownArguments) + "<?x y?>", ""},
		{"darwin text in the dict and keys after the plist", "darwin", plistWith("x"+ownArguments) + `<key>Program</key><string>/opt/other/tool</string>`, ""},
		{"darwin old-style plist after a commented-out one", "darwin", "/* " + plistWith(ownArguments) + ` */ { Program = "/opt/other/tool"; ProgramArguments = ("/opt/other/tool", "a & b"); }`, ""},
		// Apple's parser reads the first three as old-style plists that name the other program, and rejects the rest (#1079).
		{"darwin old-style plist, then termp's in a comment line", "darwin", `{ Label = "` + Label + `"; ProgramArguments = ("/opt/other/tool"); }` + "\n// <plist><dict>" + ownArguments + "</dict></plist>\n", ""},
		{"darwin old-style plist after a byte order mark, then termp's in a comment line", "darwin", "\ufeff" + `{ Program = "/opt/other/tool"; }` + "\n// <plist><dict>" + ownArguments + "</dict></plist>", ""},
		{"darwin termp's plist in a comment line, then an old-style plist", "darwin", "// <plist><dict>" + ownArguments + "</dict></plist><!--\n" + `{ Program = "/opt/other/tool"; } // -->`, ""},
		{"darwin comment line before the plist", "darwin", "// termp\n" + plistWith(ownArguments), ""},
		{"darwin text between the XML declaration and the plist", "darwin", strings.Replace(plistWith(ownArguments), "?>", "?>x", 1), ""},
		{"darwin white space as CDATA before the plist", "darwin", "<![CDATA[ ]]>" + plistWith(ownArguments), ""},
		// Apple's parser sees the other program in these: it ends a DOCTYPE at the first ">" and an empty
		// comment at the next "-->", and decodes the file as the first bytes say (#1090).
		{"darwin DOCTYPE with a quoted plist inside", "darwin", `<!DOCTYPE plist "><plist><dict><key>Program</key><string>/opt/other/tool</string></dict></plist>"><plist><dict>` + ownArguments + `</dict></plist>`, ""},
		{"darwin DOCTYPE with an unquoted plist inside", "darwin", `<!DOCTYPE plist <x><plist><dict><key>Program</key><string>/opt/other/tool</string></dict></plist>><plist><dict>` + ownArguments + `</dict></plist>`, ""},
		{"darwin empty comment before the plist", "darwin", `<!----><plist><dict>` + ownArguments + `<key>x</key><!-- x --><dict><key>Program</key><string>/opt/other/tool</string></dict></dict></plist>`, ""},
		{"darwin UTF-7 file", "darwin", `<?xml-x encoding="UTF-7"?><!-- +AC0ALQA+- <plist><dict><key>Program</key><string>/opt/other/tool</string></dict></plist> --><plist><dict>` + ownArguments + `</dict></plist>`, ""},
		{"darwin UTF-7 file, encoding without an end quote", "darwin", `<?xml version="1.0" encoding="UTF-7?><!-- " +AC0ALQA+- <plist><dict><key>Program</key><string>/opt/other/tool</string></dict></plist> --><plist><dict>` + ownArguments + `</dict></plist>`, ""},
		// It rejects these files (#1090).
		{"darwin DOCTYPE with only a quoted >", "darwin", `<!DOCTYPE plist ">">` + plistWith(ownArguments), ""},
		{"darwin DOCTYPE with an internal subset", "darwin", `<!DOCTYPE plist []>` + plistWith(ownArguments), ""},
		{"darwin lower-case doctype", "darwin", `<!doctype plist>` + plistWith(ownArguments), ""},
		{"darwin misspelled DOCTYPE", "darwin", `<!DOCTYP plist>` + plistWith(ownArguments), ""},
		{"darwin ENTITY before the plist", "darwin", `<!ENTITY a "b">` + plistWith(ownArguments), ""},
		{"darwin empty encoding", "darwin", strings.Replace(plistWith(ownArguments), "UTF-8", "", 1), ""},
		{"darwin two byte order marks", "darwin", "\ufeff\ufeff" + plistWith(ownArguments), ""},
		{"darwin byte order mark after the XML declaration", "darwin", strings.Replace(plistWith(ownArguments), "?>", "?>\ufeff", 1), ""},
		{"darwin UTF-7 file, lower-case encoding", "darwin", `<?xml-x encoding="utf-7"?><!-- +AC0ALQA+- <plist><dict><key>Program</key><string>/opt/other/tool</string></dict></plist> --><plist><dict>` + ownArguments + `</dict></plist>`, ""},
		// It ends a tag at the first ">", so it sees another program, or no program, in these (#1102).
		{"darwin > in an attribute of the Program key", "darwin", plistWith(`<key>Program</key><string>/opt/other/tool</string><key a=">">Program</key><string>` + current + `</string>`), ""},
		{"darwin > in a single-quoted attribute of the Program key", "darwin", plistWith(`<key>Program</key><string>/opt/other/tool</string><key a='>'>Program</key><string>` + current + `</string>`), ""},
		{"darwin > in the second attribute of the Program key", "darwin", plistWith(`<key>Program</key><string>/opt/other/tool</string><key b="x" a=">">Program</key><string>` + current + `</string>`), ""},
		{"darwin > in the single-quoted third attribute of the Program key", "darwin", plistWith(`<key>Program</key><string>/opt/other/tool</string><key b="x" c="y" a='>'>Program</key><string>` + current + `</string>`), ""},
		{"darwin > in an attribute of the ProgramArguments key", "darwin", plistWith(strings.Replace(ownArguments, "<key>", `<key a=">">`, 1)), ""},
		{"darwin > in an attribute of Program", "darwin", plistWith(`<key>Program</key><string a=">">` + current + `</string>`), ""},
		{"darwin > in an attribute of the first ProgramArguments entry", "darwin", plistWith(strings.Replace(ownArguments, "<string>", `<string a=">">`, 1)), ""},
		// It rejects these files.
		{"darwin > in an attribute of the ProgramArguments array", "darwin", plistWith(strings.Replace(ownArguments, "<array>", `<array a=">">`, 1)), ""},
		{"darwin > in an attribute of a nested key", "darwin", plistWith(ownArguments + `<key>EnvironmentVariables</key><dict><key a="/>">A</key><string>b</string></dict>`), ""},
		{"darwin > in the version of the plist", "darwin", strings.Replace(plistWith(ownArguments), `"1.0">`, `">">`, 1), ""},
		// It rejects text, CDATA and a declaration between elements, and an element that no plist has (#1115).
		{"darwin text in the dict", "darwin", plistWith("x" + ownArguments), ""},
		{"darwin text between the dict and the end of the plist", "darwin", strings.Replace(plistWith(ownArguments), "</dict>", "</dict>x", 1), ""},
		{"darwin text before the ProgramArguments array", "darwin", plistWith(strings.Replace(ownArguments, "<array>", "x<array>", 1)), ""},
		{"darwin text in the ProgramArguments array", "darwin", plistWith(strings.Replace(ownArguments, "</array>", "x</array>", 1)), ""},
		{"darwin text in a nested dict", "darwin", plistWith(ownArguments + `<key>EnvironmentVariables</key><dict>x<key>A</key><string>b</string></dict>`), ""},
		{"darwin white space as CDATA in the dict", "darwin", plistWith("<![CDATA[ ]]>" + ownArguments), ""},
		{"darwin white space as a character reference in the dict", "darwin", plistWith("&#32;" + ownArguments), ""},
		{"darwin no-break space in the dict", "darwin", plistWith("\u00a0" + ownArguments), ""},
		{"darwin DOCTYPE in the dict", "darwin", plistWith("<!DOCTYPE plist>" + ownArguments), ""},
		{"darwin unknown element", "darwin", plistWith(ownArguments + `<key>A</key><foo>b</foo>`), ""},
		{"darwin unknown element in a nested array", "darwin", plistWith(ownArguments + `<key>A</key><array><foo/></array>`), ""},
		{"darwin prefixed element", "darwin", plistWith(ownArguments + `<key>A</key><x:string xmlns:x="u">b</x:string>`), ""},
		// It keeps the type of a value, and launchd.plist(5) asks for strings here (#1102).
		{"darwin data as Program", "darwin", plistWith(`<key>Program</key><data>` + current + `</data><key>ProgramArguments</key><array><string>/opt/other/tool</string></array>`), ""},
		{"darwin data as the first ProgramArguments entry", "darwin", plistWith(`<key>ProgramArguments</key><array><data>` + current + `</data><string>start</string></array>`), ""},
		{"darwin data in ProgramArguments", "darwin", plistWith(strings.Replace(ownArguments, "<string>start</string>", "<data>AAAA</data>", 1)), ""},
		// Apple's parser takes a key in an array as a string, so the first entry is what runs.
		{"darwin key in ProgramArguments", "darwin", plistWith(`<key>ProgramArguments</key><array><string>/opt/other/tool</string><key>Program</key><string>` + current + `</string></array>`), ""},
		{"darwin key in ProgramArguments, unknown element after it", "darwin", plistWith(strings.Replace(ownArguments, "</array>", "<key>Program</key><string>/opt/other/tool</string><foo/></array>", 1)), ""},
		{"darwin array as Program", "darwin", plistWith(`<key>Program</key><array><string>` + current + `</string></array>`), ""},
		// It rejects the whole file for each of these (#1053), and for an empty plist inside the dict.
		{"darwin keys after the dict", "darwin", `<plist><dict><key>Program</key><string>/opt/other/tool</string></dict>` + ownArguments + `</plist>`, ""},
		{"darwin second dict", "darwin", `<plist><dict>` + ownArguments + `</dict><dict></dict></plist>`, ""},
		{"darwin keys without a dict", "darwin", `<plist>` + ownArguments + `</plist>`, ""},
		{"darwin ProgramArguments value after the plist", "darwin", `<plist><dict><key>ProgramArguments</key></dict></plist><array><string>` + current + `</string></array>`, ""},
		{"darwin key without a value at the end", "darwin", `<plist><dict>` + ownArguments + `<key>Program</key></dict></plist>`, ""},
		{"darwin key without a value before another key", "darwin", `<plist><dict><key>Program</key>` + ownArguments + `</dict></plist>`, ""},
		{"darwin plist inside the dict", "darwin", `<plist><dict>` + ownArguments + `<key>A</key><plist></plist></dict></plist>`, ""},
		{"darwin comment in a key", "darwin", plistWith(strings.Replace(ownArguments, "Arguments", "<!-- x -->Arguments", 1)), ""},
		{"darwin comment in Program", "darwin", plistWith(`<key>Program</key><string>` + current + `<!-- x --></string>`), ""},
		{"darwin comment in the first ProgramArguments entry", "darwin", plistWith(strings.Replace(ownArguments, "</string>", "<!-- x --></string>", 1)), ""},
		{"darwin comment in a later ProgramArguments entry", "darwin", plistWith(strings.Replace(ownArguments, "start", "<!-- x -->start", 1)), ""},
		{"darwin comment in a nested value", "darwin", plistWith(ownArguments + `<key>EnvironmentVariables</key><dict><key>A</key><string>b<!-- x --></string></dict>`), ""},
		{"darwin processing instruction in Program", "darwin", plistWith(`<key>Program</key><string>` + current + `<?x y?></string>`), ""},
		{"darwin element in Program", "darwin", plistWith(`<key>Program</key><string>` + current + `<b>x</b></string>`), ""},
		// An empty Program is still the job's Program, and a key in another case is another key.
		{"darwin empty Program beside ProgramArguments", "darwin", plistWith(`<key>Program</key><string></string>` + ownArguments), ""},
		{"darwin lower-case program", "darwin", plistWith(`<key>program</key><string>` + current + `</string><key>ProgramArguments</key><array><string>/opt/other/tool</string></array>`), ""},
		{"darwin lower-case programarguments", "darwin", plistWith(strings.Replace(ownArguments, "ProgramArguments", "programarguments", 1)), ""},
		// Case counts, and only symlinks are followed, so another name of termp's own file
		// does not prove ownership (#1040).
		{"linux hard link to termp", "linux", "[Service]\nExecStart=" + hardLink + " start\n", hardLink},
		{"darwin termp in another case", "darwin", plistWith(`<key>Program</key><string>` + otherCase + `</string>`), otherCase},
	}
	actions := map[string]func(Manager) (State, error){
		"install":   func(m Manager) (State, error) { return m.Install(current, false) },
		"uninstall": func(m Manager) (State, error) { return m.Uninstall(false) },
		"enable":    Manager.Enable,
		"disable":   Manager.Disable,
	}
	for _, definition := range definitions {
		for name, run := range actions {
			t.Run(definition.name+"/"+name, func(t *testing.T) {
				if definition.sameFile != "" {
					own, ownErr := os.Stat(current)
					other, otherErr := os.Stat(definition.sameFile)
					if ownErr != nil || otherErr != nil || !os.SameFile(own, other) {
						t.Skipf("%q is not termp's file on this system", definition.sameFile)
					}
				}
				path := writeDefinition(t, definition.goos, definition.content)
				runner := &recordingRunner{}
				manager := Manager{GOOS: definition.goos, Runner: runner, Executable: current}
				if state := manager.Status(); !state.ForeignTask || state.Installed {
					t.Errorf("Status() = %+v, want a definition that is not termp's own", state)
				}
				state, err := run(manager)
				if err == nil || !strings.Contains(err.Error(), "--force") || !state.ForeignTask || state.Installed {
					t.Errorf("state = %+v, error = %v, want a refusal naming --force", state, err)
				}
				if len(runner.calls) != 0 {
					t.Errorf("service manager calls = %q, want none", runner.calls)
				}
				if got, err := os.ReadFile(path); err != nil || string(got) != definition.content {
					t.Errorf("definition changed without --force: %q, %v", got, err)
				}
				if name == "uninstall" {
					if _, err := manager.Uninstall(true); err != nil {
						t.Errorf("Uninstall with --force: %v", err)
					}
				} else if state, err := manager.Install(current, true); err != nil || !state.Installed || state.ForeignTask {
					t.Errorf("Install with --force: state = %+v, error = %v", state, err)
				}
			})
		}
	}
}

// The release fixtures are the definitions v0.1.0 to v0.1.4 wrote, spelled out
// so that a template change cannot hide a break in recognising them.
func TestUnixOwnDefinitionsStayOwned(t *testing.T) {
	current := filepath.Join(t.TempDir(), "termp")
	paddedLink := filepath.Join(filepath.Dir(current), "presence ")
	if runtime.GOOS != "windows" { // where a file name cannot end in a space
		if err := os.WriteFile(current, nil, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(current, paddedLink); err != nil {
			t.Fatal(err)
		}
	}
	release := func(extraArgument, log string) string {
		return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>dev.termp.daemon</string>
	<key>ProgramArguments</key>
	<array>
		<string>` + current + `</string>
		<string>start</string>
		<string>--foreground</string>` + extraArgument + `
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>StandardOutPath</key>
	<string>` + log + `</string>
	<key>StandardErrorPath</key>
	<string>` + log + `</string>
</dict>
</plist>
`
	}
	for _, definition := range []struct {
		name, goos, executable, content, dropIn string
	}{
		{"darwin v0.1.0", "darwin", current, release("", "/Users/someone/Library/Logs/termp.log"), ""},
		{"darwin v0.1.1 to v0.1.4", "darwin", current, release("\n\t\t<string>--internal-daemon-log</string>", "/dev/null"), ""},
		{"linux v0.1.0 to v0.1.4", "linux", current, `[Unit]
Description=termp Discord Rich Presence daemon

[Service]
ExecStart=` + systemdEscapeExecArg(current) + ` start --foreground
Restart=on-failure

[Install]
WantedBy=default.target
`, ""},
		{"darwin Program with a bare argv[0]", "darwin", current, plistWith(`<key>Program</key><string>` + current + `</string><key>ProgramArguments</key><array><string>termp</string><string>start</string></array>`), ""},
		{"darwin environment variable called Program", "darwin", current, plistWith(`<key>ProgramArguments</key><array><string>` + current + `</string></array><key>EnvironmentVariables</key><dict><key>Program</key><string>/opt/other/tool</string></dict>`), ""},
		// White space is part of the file name, in the plist and in termp's own path (#962, #1044).
		{"darwin file name ending in white space", "darwin", current + " ", plistWith(`<key>ProgramArguments</key><array><string>` + current + ` </string><string>start</string></array>`), ""},
		// Apple's parser yields the unpadded key as Program; the padded one is another key, unknown to launchd (#1044).
		{"darwin padded key after Program", "darwin", current, plistWith(`<key>Program</key><string>` + current + `</string><key> Program </key><string>/opt/other/tool</string>`), ""},
		// The name with the space is a real link, and it leads to termp, as any other link may (#938).
		{"darwin link whose name ends in white space", "darwin", current, plistWith(`<key>Program</key><string>` + paddedLink + `</string>`), ""},
		// The same, with the space in termp's own name.
		{"darwin link to a termp whose name ends in white space", "darwin", paddedLink, plistWith(`<key>Program</key><string>` + current + `</string>`), ""},
		// The last of two equal keys wins, as in Apple's parser, whatever the first one holds.
		{"darwin duplicate Program, termp last", "darwin", current, plistWith(`<key>Program</key><string>/opt/other/tool</string><key>Program</key><string>` + current + `</string>`), ""},
		{"darwin duplicate Program, white space first", "darwin", current, plistWith(`<key>Program</key><string>  </string><key>Program</key><string>` + current + `</string>`), ""},
		{"darwin duplicate ProgramArguments, termp last", "darwin", current, plistWith(`<key>ProgramArguments</key><array><string>/opt/other/tool</string></array><key>ProgramArguments</key><array><string>` + current + `</string></array>`), ""},
		// Apple's parser takes a comment outside a value, also after the plist (#1053).
		{"darwin comments between elements", "darwin", current, strings.ReplaceAll(plistWith(`<key>ProgramArguments</key><array><!-- a --><string>`+current+`</string><!-- b --></array><!-- c -->`), "</dict>", "</dict><!-- d -->") + "<!-- e -->\n", ""},
		{"darwin dict without a plist element", "darwin", current, `<dict><key>Program</key><string>` + current + `</string></dict>` + "\r\n\t ", ""},
		{"darwin lower-case keys of another tool", "darwin", current, plistWith(`<key>programarguments</key><array><string>/opt/other/tool</string></array><key>program</key><string>/opt/other/tool</string><key>Program</key><string>` + current + `</string>`), ""},
		// Apple's parser takes these before the plist (#1079).
		{"darwin white space and a comment before the plist", "darwin", current, "\r\n\t <!-- a -->" + plistWith(`<key>Program</key><string>`+current+`</string>`), ""},
		{"darwin byte order mark", "darwin", current, "\ufeff" + plistWith(`<key>Program</key><string>`+current+`</string>`), ""},
		{"darwin declaration in single quotes, processing instruction and short DOCTYPE", "darwin", current, `<?xml version='1.0' encoding='utf-8'?><?x y?><!DOCTYPE plist><plist><dict><key>Program</key><string>` + current + `</string></dict></plist>`, ""},
		{"darwin CRLF line ends", "darwin", current, strings.ReplaceAll(plistWith(`<key>Program</key>`+"\n"+`<string>`+current+`</string>`), "\n", "\r\n"), ""},
		// It reads past an attribute without a raw ">", and white space in a tag (#1102).
		{"darwin attributes", "darwin", current, strings.Replace(plistWith("<key a='/\"\n'>Program</key ><string a=\"&gt;\">"+current+"</string>"), "<true/>", `<true a="b" />`, 1), ""},
		// It takes these between elements, and a namespace without a prefix (#1115).
		{"darwin processing instructions between elements, default namespace", "darwin", current, strings.Replace(plistWith("<?x y?><key>ProgramArguments</key><?x y?><array><?x y?><string>"+current+"</string></array><key>A</key><dict>\r\n\t <?x y?></dict>"), "<plist ", `<plist xmlns="u" `, 1), ""},
		// termp's own plist with each element that termp does not write (#1133).
		{"darwin data added", "darwin", current, strings.Replace(release("", "/dev/null"), "\n</dict>", "\n<key>A</key><data>AAAA</data>\n</dict>", 1), ""},
		{"darwin date added", "darwin", current, strings.Replace(release("", "/dev/null"), "\n</dict>", "\n<key>A</key><date>2026-12-31T00:00:00Z</date>\n</dict>", 1), ""},
		{"darwin integer added", "darwin", current, strings.Replace(release("", "/dev/null"), "\n</dict>", "\n<key>ThrottleInterval</key><integer>30</integer>\n</dict>", 1), ""},
		{"darwin real added", "darwin", current, strings.Replace(release("", "/dev/null"), "\n</dict>", "\n<key>A</key><real>1.5</real>\n</dict>", 1), ""},
		{"darwin false added", "darwin", current, strings.Replace(release("", "/dev/null"), "\n</dict>", "\n<key>AbandonProcessGroup</key><false/>\n</dict>", 1), ""},
		// systemd keeps the white space too, also when it applies a drop-in (#1040).
		{"linux file name ending in white space", "linux", current + " ", "[Service]\nExecStart=" + systemdEscapeExecArg(current+" ") + " start\n", "[Service]\nRestart=always\n"},
		// Hand-written (#1040). macOS runs nothing from the first; systemd ignores this white space.
		{"darwin trailing slash", "darwin", current, plistWith(`<key>Program</key><string>` + current + `/</string>`), ""},
		{"linux white space around lines and the key", "linux", current, " [Service] \n \n\tExecStart = " + systemdEscapeExecArg(current) + " start\n", ""},
		{"linux continued empty last line", "linux", current, "[Service]\nExecStart=" + systemdEscapeExecArg(current) + " start\n\\", ""},
	} {
		t.Run(definition.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && strings.Contains(definition.content+definition.executable, paddedLink) {
				t.Skip("a file name cannot end in a space here")
			}
			path := writeDefinition(t, definition.goos, definition.content)
			if definition.dropIn != "" {
				if err := os.Mkdir(path+".d", 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path+".d", "user.conf"), []byte(definition.dropIn), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			requireOwned(t, Manager{GOOS: definition.goos, Runner: &recordingRunner{}, Executable: definition.executable}, path)
		})
	}
}

// Apple's parser keeps a raw carriage return in a value; Go's decoder makes it a line feed. Such a
// value never proves ownership, also not where Apple's parser would yield termp's own path (#1053).
func TestDarwinRawCarriageReturnDoesNotProveOwnership(t *testing.T) {
	for value, executables := range map[string][]string{
		"/opt/a\rb":                  {"/opt/a\nb", "/opt/a\rb"},
		"/opt/a\r\nb":                {"/opt/a\nb", "/opt/a\r\nb"},
		"/opt/<![CDATA[a\r&amp;]]>b": {"/opt/a\n&amp;b", "/opt/a\r&amp;b"},
		"/opt/a\r&amp;&#10;<![CDATA[b\r]]>\u202e\x7f": {"/opt/a\n&\nb\n\u202e\x7f", "/opt/a\r&\nb\r\u202e\x7f"},
	} {
		for _, keys := range []string{"<key>Program</key><string>" + value + "</string>", "<key>ProgramArguments</key><array><string>" + value + "</string></array>"} {
			// The mark on such a value has to be a character that no file name can hold (#1079).
			if target, err := launchAgentExecutable([]byte(plistWith(keys))); err != nil || !strings.Contains(target, "\x00") {
				t.Errorf("%q: launchAgentExecutable() = %q, %v, want a target with a NUL", value, target, err)
			}
			for _, executable := range executables {
				path := writeDefinition(t, "darwin", plistWith(keys))
				manager := Manager{GOOS: "darwin", Runner: &recordingRunner{}, Executable: executable}
				if state := manager.Status(); !state.ForeignTask {
					t.Errorf("%q: Status() = %+v, want a definition that is not proven to be %q", value, state, executable)
				}
				if _, err := manager.Uninstall(false); err == nil || !strings.Contains(err.Error(), "--force") || strings.ContainsAny(err.Error(), "\r\n\x00") {
					t.Errorf("%q: Uninstall() error = %q, want a printable refusal naming --force", value, err)
				} else if want := fmt.Sprintf("targets %q,", executables[1]); !strings.Contains(err.Error(), want) {
					t.Errorf("%q: Uninstall() error = %q, want the value in the file: %s", value, err, want) // #1079
				}
				if _, err := os.Stat(path); err != nil {
					t.Errorf("%q: %v, want the definition kept", value, err)
				}
			}
		}
	}
}

func requireOwned(t *testing.T, manager Manager, path string) {
	t.Helper()
	if state := manager.Status(); !state.Installed || state.ForeignTask {
		t.Fatalf("Status() = %+v, want an owned definition", state)
	}
	if _, err := manager.Uninstall(false); err != nil {
		t.Fatalf("Uninstall() error = %v, want no --force needed", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("Uninstall() left the definition: %v", err)
	}
}
