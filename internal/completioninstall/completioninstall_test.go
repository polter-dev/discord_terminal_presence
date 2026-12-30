package completioninstall

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

func TestInstallAndUninstall(t *testing.T) {
	tests := []struct {
		shell    string
		relative string
	}{
		{shell: "bash", relative: filepath.Join(".local", "share", "bash-completion", "completions", "termp")},
		{shell: "zsh", relative: filepath.Join(".zsh", "completions", "_termp")},
		{shell: "fish", relative: filepath.Join(".config", "fish", "completions", "termp.fish")},
	}

	for _, tt := range tests {
		t.Run(tt.shell, func(t *testing.T) {
			home := t.TempDir()
			resolveHome := func() (string, error) { return home, nil }
			wantPath := filepath.Join(home, tt.relative)
			firstScript := "# first completion\ncomplete termp\n"
			secondScript := "# replacement completion\ncomplete termp\n"

			if path, err := TargetPath(tt.shell, resolveHome); err != nil || path != wantPath {
				t.Fatalf("TargetPath() = %q, %v; want %q", path, err, wantPath)
			}
			paths, err := Install(tt.shell, firstScript, resolveHome)
			if err != nil {
				t.Fatalf("Install() error = %v", err)
			}
			if !reflect.DeepEqual(paths, []string{wantPath}) {
				t.Fatalf("Install() paths = %#v, want [%q]", paths, wantPath)
			}
			assertFileContents(t, wantPath, firstScript)

			paths, err = Install(tt.shell, secondScript, resolveHome)
			if err != nil {
				t.Fatalf("second Install() error = %v", err)
			}
			if !reflect.DeepEqual(paths, []string{wantPath}) {
				t.Fatalf("second Install() paths = %#v, want [%q]", paths, wantPath)
			}
			assertFileContents(t, wantPath, secondScript)

			paths, err = Uninstall(tt.shell, resolveHome)
			if err != nil {
				t.Fatalf("Uninstall() error = %v", err)
			}
			if !reflect.DeepEqual(paths, []string{wantPath}) {
				t.Fatalf("Uninstall() paths = %#v, want [%q]", paths, wantPath)
			}
			if _, err := os.Stat(wantPath); !os.IsNotExist(err) {
				t.Fatalf("completion file still exists after uninstall: %v", err)
			}

			paths, err = Uninstall(tt.shell, resolveHome)
			if err != nil {
				t.Fatalf("idempotent Uninstall() error = %v", err)
			}
			if len(paths) != 0 {
				t.Fatalf("idempotent Uninstall() paths = %#v, want none", paths)
			}
		})
	}
}

func TestInstallRefusesSymlink(t *testing.T) {
	home := t.TempDir()
	resolveHome := func() (string, error) { return home, nil }
	path, err := TargetPath("zsh", resolveHome)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(home, ".zshrc")
	const original = "# user configuration\n"
	if err := os.WriteFile(target, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("symlinks unavailable on this account: %v", err)
	}

	paths, err := Install("zsh", "# malicious replacement\n", resolveHome)
	if err == nil || !strings.Contains(err.Error(), "non-regular") {
		t.Fatalf("Install() = (%#v, %v), want non-regular file error", paths, err)
	}
	if paths != nil {
		t.Fatalf("Install() paths = %#v, want nil", paths)
	}
	assertFileContents(t, target, original)
}

func TestUninstallAll(t *testing.T) {
	home := t.TempDir()
	resolveHome := func() (string, error) { return home, nil }
	var wantPaths []string

	for _, shell := range []string{"bash", "zsh", "fish"} {
		paths, err := Install(shell, "# completion\n", resolveHome)
		if err != nil {
			t.Fatalf("Install(%q) error = %v", shell, err)
		}
		wantPaths = append(wantPaths, paths...)
	}

	paths, err := UninstallAll(resolveHome)
	if err != nil {
		t.Fatalf("UninstallAll() error = %v", err)
	}
	if !reflect.DeepEqual(paths, wantPaths) {
		t.Fatalf("UninstallAll() paths = %#v, want %#v", paths, wantPaths)
	}
	for _, path := range wantPaths {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("completion file %q still exists after UninstallAll: %v", path, err)
		}
	}

	paths, err = UninstallAll(resolveHome)
	if err != nil {
		t.Fatalf("idempotent UninstallAll() error = %v", err)
	}
	if len(paths) != 0 {
		t.Fatalf("idempotent UninstallAll() paths = %#v, want none", paths)
	}
}

func TestUninstallAllContinuesAfterFailure(t *testing.T) {
	home := t.TempDir()
	resolveHome := func() (string, error) { return home, nil }
	bashPath, err := TargetPath("bash", resolveHome)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(bashPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bashPath, "keep"), []byte("not empty"), 0o644); err != nil {
		t.Fatal(err)
	}

	var wantRemoved []string
	for _, shell := range []string{"zsh", "fish"} {
		paths, err := Install(shell, "# completion\n", resolveHome)
		if err != nil {
			t.Fatalf("Install(%q) error = %v", shell, err)
		}
		wantRemoved = append(wantRemoved, paths...)
	}

	removed, err := UninstallAll(resolveHome)
	if !reflect.DeepEqual(removed, wantRemoved) {
		t.Fatalf("UninstallAll() paths = %#v, want %#v", removed, wantRemoved)
	}
	if err == nil || !strings.Contains(err.Error(), "bash:") || !strings.Contains(err.Error(), bashPath) {
		t.Fatalf("UninstallAll() error = %v, want named bash removal failure", err)
	}
	for _, path := range wantRemoved {
		if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
			t.Fatalf("completion file %q still exists after UninstallAll: %v", path, statErr)
		}
	}
}

func TestUninstallAllAggregatesEveryFailure(t *testing.T) {
	home := t.TempDir()
	resolveHome := func() (string, error) { return home, nil }
	for _, shell := range []string{"bash", "zsh"} {
		path, err := TargetPath(shell, resolveHome)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "keep"), []byte("not empty"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	fishPaths, err := Install("fish", "# completion\n", resolveHome)
	if err != nil {
		t.Fatal(err)
	}

	removed, err := UninstallAll(resolveHome)
	if !reflect.DeepEqual(removed, fishPaths) {
		t.Fatalf("UninstallAll() paths = %#v, want %#v", removed, fishPaths)
	}
	if err == nil || !strings.Contains(err.Error(), "bash:") || !strings.Contains(err.Error(), "zsh:") {
		t.Fatalf("UninstallAll() error = %v, want aggregated bash and zsh failures", err)
	}
}

func TestDetectShell(t *testing.T) {
	tests := map[string]string{
		"/bin/bash":                             "bash",
		"/usr/local/bin/zsh":                    "zsh",
		"/opt/homebrew/bin/fish":                "fish",
		"bash":                                  "bash",
		"-bash":                                 "bash",
		"/bin/rbash":                            "bash",
		"/usr/local/bin/bash-5.2":               "bash",
		"C:/Program Files/Git/usr/bin/bash.exe": "bash",
		"BASH.EXE":                              "bash",
		"-zsh":                                  "zsh",
		"/bin/zsh-5.9":                          "zsh",

		"":                              "",
		"/":                             "",
		"/bin/sh":                       "",
		"/bin/tcsh":                     "",
		"/opt/homebrew/bin/nu":          "",
		"/usr/local/bin/elvish":         "",
		"/usr/local/bin/pwsh":           "",
		"/usr/bin/bash-language-server": "",
		"/opt/bash/bin/nu":              "",
	}
	if runtime.GOOS == "windows" {
		tests[`C:\Program Files\Git\usr\bin\bash.exe`] = "bash"
		tests[`C:\Program Files\PowerShell\7\pwsh.exe`] = ""
	}
	for input, want := range tests {
		if got := DetectShell(input); got != want {
			t.Errorf("DetectShell(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestZshNoteDoesNotModifyRCFile(t *testing.T) {
	if got := Note("zsh"); got != "If needed, add `fpath=(~/.zsh/completions $fpath)` to ~/.zshrc before compinit." {
		t.Fatalf("Note(zsh) = %q", got)
	}
}

// The line setup tells a bash user to add has to load the installed file in
// whatever bash the host ships (3.2 on macOS, 5 on Linux), and has to stay
// silent once termp uninstall has removed that file (#772).
func TestBashNoteLineLoadsInstalledCompletion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup installs bash completion for Unix login shells")
	}
	home := t.TempDir()
	homeDir := func() (string, error) { return home, nil }
	if _, err := Install("bash", "complete -W start termp\n", homeDir); err != nil {
		t.Fatal(err)
	}
	note := Note("bash")
	line := note[strings.LastIndex(note, "\n")+1:]
	if err := os.WriteFile(filepath.Join(home, ".bash_profile"), []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loginShell := func(command string) string {
		cmd := exec.Command("/bin/bash", "-l", "-c", command)
		cmd.Env = append(os.Environ(), "HOME="+home)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("note %q: new login bash: %v\n%s", note, err, out)
		}
		return string(out)
	}

	if got := loginShell("complete -p termp"); !strings.Contains(got, "termp") {
		t.Fatalf("complete -p termp = %q", got)
	}
	if _, err := Uninstall("bash", homeDir); err != nil {
		t.Fatal(err)
	}
	if got := loginShell("true"); got != "" {
		t.Fatalf("new login bash after uninstall printed %q", got)
	}
}

// Login bash reads only the first of these files that exists, so a user who
// follows the note must not end up hiding the one that holds their settings (#782).
func TestBashNoteKeepsExistingStartupFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup installs bash completion for Unix login shells")
	}
	note := Note("bash")
	named := regexp.MustCompile(`~/\.(bash_profile|bash_login|profile)\b`).FindAllString(note, -1)
	if len(named) == 0 {
		t.Fatalf("note names no login startup file: %q", note)
	}
	line := note[strings.LastIndex(note, "\n")+1:]
	for _, existing := range []string{".bash_profile", ".bash_login", ".profile"} {
		t.Run(existing, func(t *testing.T) {
			home := t.TempDir()
			if _, err := Install("bash", "complete -W start termp\n", func() (string, error) { return home, nil }); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(home, existing), []byte("export MARKER=kept\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			// Follow the note: the first file it names that exists, else create the first.
			target := filepath.Join(home, strings.TrimPrefix(named[0], "~/"))
			for _, name := range named {
				path := filepath.Join(home, strings.TrimPrefix(name, "~/"))
				if _, err := os.Stat(path); err == nil {
					target = path
					break
				}
			}
			file, err := os.OpenFile(target, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := file.WriteString(line + "\n"); err != nil {
				t.Fatal(err)
			}
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}

			cmd := exec.Command("/bin/bash", "-l", "-c", `echo "marker=$MARKER"; complete -p termp`)
			cmd.Env = append(os.Environ(), "HOME="+home, "MARKER=")
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), "marker=kept") {
				t.Fatalf("note %q followed into %s: user settings or completion lost: %v\n%s", note, filepath.Base(target), err, out)
			}
		})
	}
}

func assertFileContents(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("%s contents = %q, want %q", path, got, want)
	}
}
