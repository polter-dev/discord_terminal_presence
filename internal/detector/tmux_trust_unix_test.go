//go:build unix

package detector

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// TestTrustedTmux checks who may be able to replace a tmux that is found
// outside PATH. The files are real and laid out like Homebrew's; rows with
// change replace what lstat reports, because another owner needs root.
func TestTrustedTmux(t *testing.T) {
	const bin, cellar, keg, file = "bin", "Cellar", "Cellar/3.7b", "Cellar/3.7b/tmux"
	foreign := uint32(os.Geteuid() + 1)
	owner := func(uid uint32) func(*fileTrust) { return func(f *fileTrust) { f.uid = uid } }
	group := func(gid uint32) func(*fileTrust) {
		return func(f *fileTrust) { f.gid, f.mode = gid, f.mode|0o020 }
	}

	for _, test := range []struct {
		name   string
		path   string
		change func(*fileTrust)
		chmod  fs.FileMode
		want   bool
	}{
		{name: "own files", want: true},
		{name: "stock Homebrew bin", path: bin, change: group(80), want: true},
		{name: "stock Homebrew Cellar", path: cellar, change: group(80), want: true},

		{name: "folder of root", path: bin, change: owner(0), want: true},
		{name: "file of root", path: file, change: owner(0), want: true},
		{name: "folder of another account", path: bin, change: owner(foreign)},
		{name: "file of another account", path: file, change: owner(foreign)},
		{name: "file's folder of another account", path: keg, change: owner(foreign)},
		{name: "folder above of another account", path: cellar, change: owner(foreign)},
		{name: "prefix of another account", path: ".", change: owner(foreign)},

		{name: "folder world-writable", path: bin, chmod: 0o777},
		{name: "folder world-writable and sticky", path: bin, chmod: 0o777 | fs.ModeSticky},
		{name: "file world-writable", path: file, chmod: 0o777},
		{name: "file's folder world-writable", path: keg, chmod: 0o777},
		{name: "folder above world-writable", path: cellar, chmod: 0o777},
		{name: "folder above world-writable and sticky", path: cellar, chmod: 0o777 | fs.ModeSticky, want: true},

		{name: "folder writable for wheel", path: bin, change: group(0), want: true},
		{name: "folder writable for staff", path: bin, change: group(20)},
		{name: "file writable for admin", path: file, change: group(80), want: true},
		{name: "file writable for wheel", path: file, change: group(0), want: true},
		{name: "file writable for staff", path: file, change: group(20)},
		{name: "file's folder writable for admin", path: keg, change: group(80), want: true},
		{name: "file's folder writable for wheel", path: keg, change: group(0), want: true},
		{name: "file's folder writable for staff", path: keg, change: group(20)},
		{name: "folder above writable for staff", path: cellar, change: group(20)},

		{name: "file not executable", path: file, chmod: 0o644},
		{name: "not a regular file", path: file, change: func(f *fileTrust) { f.mode |= fs.ModeNamedPipe }},
	} {
		t.Run(test.name, func(t *testing.T) {
			prefix := realTempDir(t)
			for _, folder := range []string{bin, cellar, keg} {
				if err := os.Mkdir(filepath.Join(prefix, folder), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			target := filepath.Join(prefix, file)
			if err := os.WriteFile(target, nil, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("../"+file, filepath.Join(prefix, bin, "tmux")); err != nil {
				t.Fatal(err)
			}
			changed := filepath.Join(prefix, test.path)
			if test.chmod != 0 {
				if err := os.Chmod(changed, test.chmod); err != nil {
					t.Fatal(err)
				}
			}
			if test.change != nil {
				real := lstatTrust
				t.Cleanup(func() { lstatTrust = real })
				lstatTrust = func(path string) (fileTrust, error) {
					entry, err := real(path)
					if path == changed {
						test.change(&entry)
					}
					return entry, err
				}
			}

			want := ""
			if test.want {
				want = target
			}
			if got := trustedTmux(filepath.Join(prefix, bin)); got != want {
				t.Fatalf("trustedTmux = %q, want %q", got, want)
			}
		})
	}

	t.Run("listed folder is a link", func(t *testing.T) {
		prefix := realTempDir(t)
		if err := os.WriteFile(filepath.Join(prefix, "tmux"), nil, 0o755); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(prefix, "bin")
		if err := os.Symlink(prefix, link); err != nil {
			t.Fatal(err)
		}
		if got := trustedTmux(link); got != "" {
			t.Fatalf("trustedTmux = %q, want none", got)
		}
	})
}
