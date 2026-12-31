//go:build unix

package detector

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

type fileTrust struct {
	mode     fs.FileMode
	uid, gid uint32
}

// lstatTrust does not follow a link. Tests replace it.
var lstatTrust = func(path string) (fileTrust, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return fileTrust{}, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileTrust{}, fs.ErrInvalid
	}
	return fileTrust{mode: info.Mode(), uid: stat.Uid, gid: stat.Gid}, nil
}

// trustedTmux returns the tmux that folder/tmux resolves to, or "" when an
// account other than root, this user or an administrator could replace it.
// Homebrew's prefix can belong to another, non-administrator account (#890).
func trustedTmux(folder string) string {
	resolved, err := filepath.EvalSymlinks(filepath.Join(folder, "tmux"))
	if err != nil {
		return ""
	}
	file, err := lstatTrust(resolved)
	if err != nil || !file.mode.IsRegular() || file.mode&0o111 == 0 || !ownerTrusted(file) || othersCanWrite(file) {
		return ""
	}
	if !trustedFolder(folder) || !trustedFolder(filepath.Dir(resolved)) {
		return ""
	}
	return resolved
}

// trustedFolder also checks the folders above, whose owner could replace this
// one. A sticky folder above is fine: others cannot rename what is in it.
func trustedFolder(folder string) bool {
	for path := folder; ; path = filepath.Dir(path) {
		entry, err := lstatTrust(path)
		if err != nil || !entry.mode.IsDir() || !ownerTrusted(entry) {
			return false
		}
		if othersCanWrite(entry) && (path == folder || entry.mode&fs.ModeSticky == 0) {
			return false
		}
		if path == filepath.Dir(path) {
			return true
		}
	}
}

func ownerTrusted(entry fileTrust) bool {
	return entry.uid == 0 || int(entry.uid) == os.Geteuid()
}

// othersCanWrite allows group write for macOS's wheel (0) and admin (80),
// whose members are administrators: a stock Homebrew bin is <user>:admin 775.
func othersCanWrite(entry fileTrust) bool {
	return entry.mode&0o002 != 0 || entry.mode&0o020 != 0 && entry.gid != 0 && entry.gid != 80
}
