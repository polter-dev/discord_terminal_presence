package detector

import (
	"errors"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestParseLinuxTTYNumberAfterCommand(t *testing.T) {
	tests := []struct {
		name string
		stat string
		want int32
	}{
		{name: "ordinary command", stat: "123 (codex) S 1 2 3 34817 0 0", want: 34817},
		{name: "spaces and closing parenthesis", stat: "456 (tool name ) worker) R 1 2 3 34818 0 0", want: 34818},
		{name: "no controlling tty", stat: "789 (daemon) S 1 2 3 0 0 0", want: 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseLinuxTTYNumber([]byte(test.stat))
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("tty_nr = %d, want %d", got, test.want)
			}
		})
	}
	for _, malformed := range []string{"123 no-parens S 1 2 3 4", "123 no-opening) S 1 2 3 4", "123 (short) S 1", "123 (bad) S 1 2 3 nope"} {
		if _, err := parseLinuxTTYNumber([]byte(malformed)); err == nil {
			t.Fatalf("parseLinuxTTYNumber(%q) succeeded, want error", malformed)
		}
	}
}

func TestLinuxTTYResolverMapsDeviceAndDistinguishesNoTTY(t *testing.T) {
	stats := map[int32][]byte{
		1: []byte("1 (tool name) S 2 3 4 34817 0"),
		2: []byte("2 (daemon) S 1 1 1 0 0"),
		3: []byte("3 (missing) S 1 1 1 34818 0"),
	}
	resolver := &linuxTTYResolver{
		devices: map[uint64]string{34817: "/dev/pts/1"},
		readStat: func(pid int32) ([]byte, error) {
			stat, ok := stats[pid]
			if !ok {
				return nil, errors.New("process disappeared")
			}
			return stat, nil
		},
	}

	resolved, err := resolver.Resolve(1)
	if err != nil || resolved.Path != "/dev/pts/1" || resolved.NoTTY {
		t.Fatalf("mapped resolution = %#v, %v", resolved, err)
	}
	noTTY, err := resolver.Resolve(2)
	if err != nil || !noTTY.NoTTY {
		t.Fatalf("no-tty resolution = %#v, %v", noTTY, err)
	}
	if _, err := resolver.Resolve(3); err == nil {
		t.Fatal("device map miss succeeded, want error")
	}
	if _, err := resolver.Resolve(4); err == nil {
		t.Fatal("stat read failure succeeded, want error")
	}
}

func TestLinuxMountAtimeTrustMatrix(t *testing.T) {
	tests := []struct {
		name    string
		options string
		trusted bool
	}{
		{name: "strictatime", options: "rw,nosuid,strictatime", trusted: true},
		{name: "explicit atime", options: "rw,atime", trusted: true},
		{name: "relatime", options: "rw,nosuid,relatime", trusted: false},
		{name: "noatime", options: "rw,noatime", trusted: false},
		{name: "nodiratime ambiguity", options: "rw,strictatime,nodiratime", trusted: false},
		{name: "conflicting options", options: "rw,atime,relatime", trusted: false},
		{name: "missing policy", options: "rw,nosuid", trusted: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mounts, err := parseLinuxMounts([]byte("devpts /dev/pts devpts " + test.options + " 0 0\n"))
			if err != nil {
				t.Fatal(err)
			}
			if got := trustworthyLinuxAtime(mounts[0].options); got != test.trusted {
				t.Fatalf("trustworthyLinuxAtime(%q) = %v, want %v", test.options, got, test.trusted)
			}
		})
	}
}

func TestLinuxTTYAtimeGateRequiresCoveringTrustworthyDevpts(t *testing.T) {
	want := time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
	statCalls := 0
	stat := func(string) (time.Time, error) {
		statCalls++
		return want, nil
	}
	tests := []struct {
		name     string
		mounts   string
		path     string
		wantTime bool
	}{
		{name: "strict devpts", mounts: "devpts /dev/pts devpts rw,strictatime 0 0\n", path: "/dev/pts/7", wantTime: true},
		{name: "relatime devpts", mounts: "devpts /dev/pts devpts rw,relatime 0 0\n", path: "/dev/pts/7"},
		{name: "missing covering mount", mounts: "devpts /other devpts rw,strictatime 0 0\n", path: "/dev/pts/7"},
		{name: "non-devpts covering mount", mounts: "udev /dev devtmpfs rw,strictatime 0 0\n", path: "/dev/tty1"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mounts, err := parseLinuxMounts([]byte(test.mounts))
			if err != nil {
				t.Fatal(err)
			}
			source := linuxTTYAtimeSource{mounts: mounts, stat: stat}
			got, err := source.Atime(test.path)
			if test.wantTime {
				if err != nil || !got.Equal(want) {
					t.Fatalf("Atime() = %s, %v; want %s", got, err, want)
				}
			} else if err == nil {
				t.Fatal("Atime() succeeded for untrusted mount")
			}
		})
	}
	if statCalls != 1 {
		t.Fatalf("stat called %d times, want only once for trusted atime", statCalls)
	}

	if _, err := parseLinuxMounts([]byte("malformed")); err == nil {
		t.Fatal("malformed mounts input succeeded, want error")
	}
}

func TestLinuxUngatedAtimeNeverReachesSelector(t *testing.T) {
	base := time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
	mounts, err := parseLinuxMounts([]byte("devpts /dev/pts devpts rw,relatime 0 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	statCalled := false
	atime := linuxTTYAtimeSource{
		mounts: mounts,
		stat: func(string) (time.Time, error) {
			statCalled = true
			return base.Add(-24 * time.Hour), nil
		},
	}
	enricher := presenceEnricher(
		fakeTTYResolver{resolutions: map[int32]TTYResolution{1: {Path: "/dev/pts/7"}}},
		fakeTmuxSnapshot{},
		atime,
	)
	process := enricher.Enrich(Process{Owned: true, Pid: 1, Name: "claude", CreateTime: base.Add(-time.Hour)})
	if process.TTY.AtimeKnown || statCalled {
		t.Fatalf("untrusted atime leaked through enrichment: tty=%#v statCalled=%v", process.TTY, statCalled)
	}
	selector := NewSelector(testRegistry(t), Config{IdleClearTimeout: 20 * time.Minute, ActivitySwitching: true}, &fakeClock{now: base})
	if detection := selector.Select([]Process{process}); detection.None {
		t.Fatal("unknown atime must fail open and keep the tool visible")
	}
}

func TestLinuxAtimeKnownGateMatrix(t *testing.T) {
	base := time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name      string
		mounts    string
		mountErr  error
		wantKnown bool
	}{
		{name: "strictatime", mounts: "devpts /dev/pts devpts rw,strictatime 0 0\n", wantKnown: true},
		{name: "relatime", mounts: "devpts /dev/pts devpts rw,relatime 0 0\n"},
		{name: "noatime", mounts: "devpts /dev/pts devpts rw,noatime 0 0\n"},
		{name: "missing policy", mounts: "devpts /dev/pts devpts rw,nosuid 0 0\n"},
		{name: "mount parse failure", mountErr: errors.New("malformed mounts")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mounts, err := parseLinuxMounts([]byte(test.mounts))
			if err != nil {
				t.Fatal(err)
			}
			source := linuxTTYAtimeSource{
				mounts:   mounts,
				mountErr: test.mountErr,
				stat: func(string) (time.Time, error) {
					return base, nil
				},
			}
			enricher := presenceEnricher(
				fakeTTYResolver{resolutions: map[int32]TTYResolution{1: {Path: "/dev/pts/7"}}},
				fakeTmuxSnapshot{},
				source,
			)
			process := enricher.Enrich(Process{Owned: true, Pid: 1})
			if process.TTY.AtimeKnown != test.wantKnown {
				t.Fatalf("AtimeKnown = %v, want %v", process.TTY.AtimeKnown, test.wantKnown)
			}
		})
	}
}

func TestLinuxMountParsingEscapesAndLongestCoveringMount(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux-only")
	}
	mounts, err := parseLinuxMounts([]byte("devpts /dev/pts devpts rw,strictatime 0 0\ndevpts /dev/pts/special\\040pane devpts rw,strictatime 0 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	got, ok := coveringDevptsMount("/dev/pts/special pane/7", mounts)
	if !ok || got.path != "/dev/pts/special pane" {
		t.Fatalf("coveringDevptsMount() = %#v, %t", got, ok)
	}
	for _, value := range []string{`bad\`, `bad\xyz`} {
		if _, err := unescapeLinuxMountField(value); err == nil {
			t.Fatalf("unescapeLinuxMountField(%q) succeeded", value)
		}
	}
	if pathWithinMount("/dev/pts-other/1", "/dev/pts") {
		t.Fatal("similar mount prefix counted as within mount")
	}
	if !pathWithinMount("/anything", string(filepath.Separator)) {
		t.Fatal("root mount did not cover absolute path")
	}
}

// The mount that is active for the path decides, whatever its type (#882).
func TestLinuxTTYAtimeUsesActiveMountWhenStacked(t *testing.T) {
	const (
		strict   = "devpts /dev/pts devpts rw,strictatime 0 0\n"
		relatime = "devpts /dev/pts devpts rw,relatime 0 0\n"
		tmpfs    = "tmpfs /dev/pts tmpfs rw,strictatime 0 0\n"
		tmpfsDev = "tmpfs /dev tmpfs rw,strictatime 0 0\n"
	)
	want := time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		mounts   string
		path     string
		wantTime bool
	}{
		{name: "relatime devpts over strictatime devpts", mounts: strict + relatime, path: "/dev/pts/7"},
		{name: "strictatime devpts over relatime devpts", mounts: relatime + strict, path: "/dev/pts/7", wantTime: true},
		{name: "tmpfs over devpts", mounts: strict + tmpfs, path: "/dev/pts/7"},
		{name: "tmpfs over a devpts subpath", mounts: strict + "tmpfs /dev/pts/sub tmpfs rw 0 0\n", path: "/dev/pts/sub/7"},
		{name: "beside a covered subpath", mounts: strict + "tmpfs /dev/pts/sub tmpfs rw 0 0\n", path: "/dev/pts/7", wantTime: true},
		{name: "three mounts ending in strictatime devpts", mounts: relatime + tmpfs + strict, path: "/dev/pts/7", wantTime: true},
		{name: "three mounts ending in relatime devpts", mounts: strict + tmpfs + relatime, path: "/dev/pts/7"},
		{name: "duplicate line", mounts: strict + strict, path: "/dev/pts/7", wantTime: true},
		{name: "devpts over tmpfs at dev", mounts: tmpfsDev + strict, path: "/dev/pts/7", wantTime: true},
		{name: "dev remounted with its own devpts", mounts: strict + tmpfsDev + relatime, path: "/dev/pts/7"},
		{name: "similar name is not a cover", mounts: strict + "tmpfs /dev/ptsx tmpfs rw 0 0\n", path: "/dev/pts/7", wantTime: true},
		{name: "trailing slash", mounts: strict + "tmpfs /dev/pts/ tmpfs rw 0 0\n", path: "/dev/pts/7"},
		{name: "escaped mount point", mounts: strict + `tmpfs /dev/pts/a\040b\011c\012d\134e tmpfs rw 0 0` + "\n", path: "/dev/pts/a b\tc\nd\\e/7"},
		{name: "devpts bound elsewhere", mounts: relatime + "devpts /chroot/dev/pts devpts rw,strictatime 0 0\n", path: "/dev/pts/7"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mounts, err := parseLinuxMounts([]byte(test.mounts))
			if err != nil {
				t.Fatal(err)
			}
			source := linuxTTYAtimeSource{mounts: mounts, stat: func(string) (time.Time, error) { return want, nil }}
			got, err := source.Atime(test.path)
			if test.wantTime {
				if err != nil || !got.Equal(want) {
					t.Fatalf("Atime() = %s, %v; want %s", got, err, want)
				}
			} else if err == nil {
				t.Fatalf("Atime() = %s; want an error because the active mount is not a trustworthy devpts", got)
			}
		})
	}
}

// The kernel separates fields with one ASCII space and escapes only space, tab,
// newline, backslash and # in names; an empty source leaves a leading space (#948).
func TestLinuxMountLineFields(t *testing.T) {
	const (
		strict   = "devpts /dev/pts devpts rw,strictatime 0 0\n"
		relatime = "devpts /dev/pts devpts rw,relatime 0 0\n"
	)
	want := time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name        string
		mounts      string
		path        string
		wantTime    bool
		wantUnknown bool
	}{
		{name: "forged by U+00A0 in a source", mounts: relatime + "x\u00a0/dev/pts\u00a0devpts\u00a0strictatime /mnt tmpfs rw 0 0\n"},
		{name: "forged by U+0085 in a source", mounts: relatime + "x\u0085/dev/pts\u0085devpts\u0085strictatime /mnt tmpfs rw 0 0\n"},
		{name: "forged by a vertical tab in a source", mounts: relatime + "x\v/dev/pts\vdevpts\vstrictatime /mnt tmpfs rw 0 0\n"},
		{name: "forged by U+00A0 in a mount point", mounts: relatime + "x /dev/pts\u00a0devpts\u00a0strictatime tmpfs rw 0 0\n"},
		{name: "U+00A0 in a mount point is part of it", mounts: relatime + "devpts /dev/pts/a\u00a0b devpts rw,strictatime 0 0\n", path: "/dev/pts/a\u00a0b/7", wantTime: true},
		{name: "U+00A0 in an unrelated mount", mounts: strict + "/dev/sdb1 /media/My\u00a0Disk vfat rw,relatime 0 0\n", wantTime: true},
		{name: "empty source tmpfs over devpts", mounts: strict + " /dev/pts tmpfs rw 0 0\n"},
		{name: "empty source relatime devpts over devpts", mounts: strict + " /dev/pts devpts rw,relatime 0 0\n"},
		{name: "empty source on the first line", mounts: " /dev/pts devpts rw,strictatime 0 0\n", wantTime: true},
		{name: "empty source on an unrelated mount", mounts: strict + " /mnt tmpfs rw,relatime 0 0\n", wantTime: true},
		{name: "raw space in 9p options", mounts: strict + `C:\134Program\040Files /Docker/host 9p rw,noatime,aname=drvfs;path=C:\Program Files;symlinkroot=/mnt/,trans=fd 0 0` + "\n", wantTime: true},
		{name: "ordinary source names", mounts: strict + `//server/share /smb cifs rw,relatime 0 0
host:/export /nfs nfs4 rw,relatime 0 0
[fe80::1]:/export /nfs6 nfs4 rw,relatime 0 0
LABEL=x /label ext4 rw,relatime 0 0
systemd-1 /proc/sys/fs/binfmt_misc autofs rw,relatime,fd=29,pgrp=1,timeout=0 0 0
user@host:/a\040b /home/u/s fuse.sshfs rw,nosuid,relatime,user_id=1000 0 0
a\043b /hash tmpfs rw,relatime 0 0
nsfs /run/docker/netns/default nsfs rw 0 0
`, wantTime: true},
		{name: "empty mount point", mounts: strict + "tmpfs  tmpfs rw 0 0\n", wantUnknown: true},
		{name: "empty type", mounts: strict + "tmpfs /mnt  rw 0 0\n", wantUnknown: true},
		{name: "empty options", mounts: strict + "tmpfs /mnt tmpfs  0 0\n", wantUnknown: true},
		{name: "doubled leading space", mounts: strict + "  /dev/pts tmpfs rw 0 0\n", wantUnknown: true},
		{name: "tab between fields", mounts: strict + "tmpfs\t/dev/pts tmpfs rw 0 0\n", wantUnknown: true},
		{name: "only spaces", mounts: strict + "   \n", wantUnknown: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := test.path
			if path == "" {
				path = "/dev/pts/7"
			}
			mounts, err := parseLinuxMounts([]byte(test.mounts))
			if (err != nil) != test.wantUnknown {
				t.Errorf("parseLinuxMounts() error = %v, want error %t", err, test.wantUnknown)
			}
			source := linuxTTYAtimeSource{mounts: mounts, mountErr: err, stat: func(string) (time.Time, error) { return want, nil }}
			if got, err := source.Atime(path); (err == nil) != test.wantTime {
				t.Errorf("Atime() = %s, %v; want trusted %t", got, err, test.wantTime)
			}
		})
	}
}

// Constructed samples of ordinary systems, not captures. The root line comes
// after /dev/pts where an initramfs moved it into place, so a later mount at a
// shorter path does not prove that /dev/pts is hidden.
func TestLinuxCoveringMountOnOrdinarySystems(t *testing.T) {
	tests := []struct {
		name   string
		mounts string
		path   string
		wantOK bool
	}{
		{name: "Ubuntu desktop", path: "/dev/pts/0", wantOK: true, mounts: `sysfs /sys sysfs rw,nosuid,nodev,noexec,relatime 0 0
proc /proc proc rw,nosuid,nodev,noexec,relatime 0 0
udev /dev devtmpfs rw,nosuid,relatime,size=8000000k,nr_inodes=2000000,mode=755,inode64 0 0
devpts /dev/pts devpts rw,nosuid,noexec,relatime,gid=5,mode=620,ptmxmode=000 0 0
tmpfs /run tmpfs rw,nosuid,nodev,noexec,relatime,size=1600000k,mode=755,inode64 0 0
/dev/nvme0n1p2 / ext4 rw,relatime,errors=remount-ro 0 0
tmpfs /dev/shm tmpfs rw,nosuid,nodev,inode64 0 0
hugetlbfs /dev/hugepages hugetlbfs rw,nosuid,nodev,relatime,pagesize=2M 0 0
mqueue /dev/mqueue mqueue rw,nosuid,nodev,noexec,relatime 0 0
`},
		{name: "RHEL server", path: "/dev/pts/0", wantOK: true, mounts: `rootfs / rootfs rw 0 0
proc /proc proc rw,nosuid,nodev,noexec,relatime 0 0
devtmpfs /dev devtmpfs rw,nosuid,size=4000000k,nr_inodes=1000000,mode=755 0 0
tmpfs /dev/shm tmpfs rw,nosuid,nodev 0 0
devpts /dev/pts devpts rw,nosuid,noexec,relatime,gid=5,mode=620,ptmxmode=000 0 0
/dev/mapper/rhel-root / xfs rw,relatime,attr2,inode64,noquota 0 0
`},
		{name: "Arch desktop", path: "/dev/pts/0", wantOK: true, mounts: `proc /proc proc rw,nosuid,nodev,noexec,relatime 0 0
dev /dev devtmpfs rw,nosuid,relatime,size=8000000k,nr_inodes=2000000,mode=755,inode64 0 0
run /run tmpfs rw,nosuid,nodev,relatime,mode=755,inode64 0 0
/dev/sda2 / ext4 rw,relatime 0 0
devpts /dev/pts devpts rw,nosuid,noexec,relatime,gid=5,mode=620,ptmxmode=000 0 0
/dev/sdb1 /media/My\040Disk ext4 rw,relatime 0 0
`},
		{name: "WSL2", path: "/dev/pts/0", wantOK: true, mounts: `/dev/sdc / ext4 rw,relatime,discard,errors=remount-ro,data=ordered 0 0
none /mnt/wsl tmpfs rw,relatime 0 0
none /dev devtmpfs rw,nosuid,relatime,size=8000000k,nr_inodes=2000000,mode=755 0 0
devpts /dev/pts devpts rw,nosuid,noexec,noatime,gid=5,mode=620,ptmxmode=000 0 0
C:\134 /mnt/c 9p rw,noatime,dirsync,aname=drvfs;path=C:\134;uid=1000;gid=1000 0 0
`},
		{name: "Docker container", path: "/dev/pts/0", wantOK: true, mounts: `overlay / overlay rw,relatime,lowerdir=/l/A:/l/B,upperdir=/u,workdir=/w 0 0
proc /proc proc rw,nosuid,nodev,noexec,relatime 0 0
tmpfs /dev tmpfs rw,nosuid,size=65536k,mode=755,inode64 0 0
devpts /dev/pts devpts rw,nosuid,noexec,relatime,gid=5,mode=620,ptmxmode=666 0 0
shm /dev/shm tmpfs rw,nosuid,nodev,noexec,relatime,size=65536k,inode64 0 0
devpts /dev/console devpts rw,nosuid,noexec,relatime,gid=5,mode=620,ptmxmode=666 0 0
`},
		{name: "LXC container terminal", path: "/dev/tty1", wantOK: true, mounts: `/dev/sda2 / ext4 rw,relatime 0 0
none /dev tmpfs rw,relatime,size=492k,mode=755,inode64 0 0
devpts /dev/pts devpts rw,nosuid,noexec,relatime,gid=5,mode=620,ptmxmode=666,max=1026 0 0
devpts /dev/ptmx devpts rw,nosuid,noexec,relatime,gid=5,mode=620,ptmxmode=666,max=1026 0 0
devpts /dev/tty1 devpts rw,nosuid,noexec,relatime,gid=5,mode=620,ptmxmode=666,max=1026 0 0
`},
		{name: "virtual console", path: "/dev/tty1", mounts: `/dev/sda2 / ext4 rw,relatime 0 0
udev /dev devtmpfs rw,nosuid,relatime,mode=755 0 0
devpts /dev/pts devpts rw,nosuid,noexec,relatime,gid=5,mode=620,ptmxmode=000 0 0
`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mounts, err := parseLinuxMounts([]byte(test.mounts))
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := coveringDevptsMount(test.path, mounts); ok != test.wantOK {
				t.Fatalf("coveringDevptsMount(%q) = %#v, %t; want ok=%t", test.path, got, ok, test.wantOK)
			}
		})
	}
}
