package config

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
)

// Manager owns the current last-good config and watches it for edits.
type Manager struct {
	path             string
	reloadMu         sync.Mutex
	mu               sync.RWMutex
	current          Config
	accepted         fileSnapshot
	seen             fileSnapshot // what the last reload read, loaded or not; no info if it never settled
	home             string       // the place Watch, or the first load after it, found the config at; empty until then
	from             string       // the place the last file read was at
	lastErr          error
	pendingLoosening pendingEnabledLoosening
	horizon          time.Duration
	snapshot         func(string) fileSnapshot
	closed           bool
	// retries tracks armed loosening retries that have not finished. Close
	// waits on it so a retry that had already started when Close ran cannot
	// still be touching manager state after Close returns.
	retries   sync.WaitGroup
	reloads   chan ReloadResult
	watchErrs chan error
}

type pendingEnabledLoosening struct {
	snapshot  fileSnapshot
	firstSeen time.Time
	retry     *time.Timer
}

// enabledLooseningHorizon is shared by manager commits and whole-document
// update loads. Three seconds covers realistic multi-step editor writes
// without making an intentional reset unreasonably slow. A valid partial that
// omits enabled and remains stalled beyond this horizon is indistinguishable
// from a deliberate blank and can still re-enable presence.
const enabledLooseningHorizon = 3 * time.Second

// ReloadResult reports the newest automatic or explicit reload outcome.
type ReloadResult struct {
	Config Config
	Err    error
}

// NewManager loads the config at the default path. If an existing file cannot
// be loaded, presence remains disabled and LastError exposes the load error.
func NewManager() *Manager {
	return NewManagerPath(DefaultPath())
}

// NewManagerPath loads the config at path.
func NewManagerPath(path string) *Manager {
	return newManagerPathWith(path, snapshotConfigFile, time.Now, time.Sleep)
}

func newManagerPathWith(
	path string,
	snapshot func(string) fileSnapshot,
	now func() time.Time,
	sleep func(time.Duration),
) *Manager {
	return newManagerPathWithHorizon(path, snapshot, now, sleep, enabledLooseningHorizon)
}

// newManagerPathWithHorizon is the construction seam. horizon is a parameter
// only so lifecycle tests can arm and observe the loosening retry in
// milliseconds instead of racing a three-second wall-clock wait; every
// production path passes enabledLooseningHorizon.
func newManagerPathWithHorizon(
	path string,
	snapshot func(string) fileSnapshot,
	now func() time.Time,
	sleep func(time.Duration),
	horizon time.Duration,
) *Manager {
	snap, settled := boundedSettledConfigSnapshotWith(path, snapshot, now, sleep, fileSnapshot{})
	cfg, enabledDefined, err := loadSnapshotWithMetadata(path, snap)
	accepted := fileSnapshot{}
	if err == nil {
		accepted = snap
	}
	// Construction has no previously accepted snapshot to compare a candidate
	// against, so the prefix rule in provisionalConfigSnapshot is inert here
	// and cannot recognise a non-atomic writer. The only bytes that can
	// certify presence-on at construction are bytes that settled AND said
	// enabled = true explicitly. Everything else reads exactly like a
	// genuinely defaulted config while it may in fact be a write in flight
	// (#548):
	//
	//   - an existing blank file (#440),
	//   - a writer's first chunk that happens to parse but omits enabled,
	//   - a snapshot that never settled inside the standalone bound, whose
	//     bytes are admittedly uncertified even when they do define enabled,
	//   - a missing file, which is a genuine first run or an unlink/recreate
	//     window (#448 route A).
	//
	// Seed presence off in all of those and route the candidate through the
	// same state-commit choke point every reload uses, with enabledDefined
	// forced false because construction cannot vouch for the bytes. That arms
	// the false-to-true loosening guard for the manager's whole life rather
	// than only on the blank branch, so a completed explicit opt-out applies
	// immediately while a config that really is a plain default still becomes
	// enabled one loosening horizon later.
	//
	// The three ambiguous shapes are named separately so each can be reasoned
	// about, and reverted, on its own.
	missingFile := err == nil && !snap.exists
	defaultedEnabled := err == nil && snap.exists && !enabledDefined
	unsettledSnapshot := err == nil && !settled
	uncertifiedEnabled := cfg.Enabled &&
		(missingFile || defaultedEnabled || unsettledSnapshot)
	pendingCfg := cfg
	if uncertifiedEnabled {
		// Withhold only presence and what the loosening guard's privacy
		// posture reads (Resolve: Enabled, Display, Privacy, Tools), so the
		// guard still compares against defaults. Every other decoded setting,
		// such as update_check and fallback_messages, applies from the start
		// (#635).
		held := invalidFallbackWithPath(path)
		cfg.Enabled, cfg.Display, cfg.Privacy, cfg.Tools = held.Enabled, held.Display, held.Privacy, held.Tools
	}
	manager := &Manager{
		path:      path,
		current:   cfg,
		accepted:  accepted,
		lastErr:   err,
		seen:      snap,
		horizon:   horizon,
		snapshot:  snapshot,
		reloads:   make(chan ReloadResult, 1),
		watchErrs: make(chan error, 1),
	}
	if uncertifiedEnabled {
		// Arms the existing horizon without publishing a misleading successful
		// reload while presence is held off.
		//
		// The lock is not ceremony. acceptReloadLocked stores the timer it just
		// armed, and that timer's func reads the same field through reload, so
		// the constructor is already sharing the manager with another goroutine
		// by the time it writes. The horizon makes the window enormous in
		// practice, but the write is unsynchronized without this and the race
		// detector reports it as soon as a caller shortens the horizon.
		manager.mu.Lock()
		manager.acceptReloadLocked(pendingCfg, snap, false)
		manager.mu.Unlock()
	}
	return manager
}

// Close stops the manager's pending loosening retry and makes every later
// reload a no-op. It is safe to call more than once and from any goroutine.
//
// Close deliberately does NOT resolve a loosening decision that is still
// inside its horizon. A manager torn down mid-horizon simply stops: it does
// not commit the pending candidate, does not revert anything already
// committed, and does not publish a reload result. Presence therefore can
// never turn on as a side effect of shutdown (#553).
//
// Ordering matters for the race that time.Timer.Stop cannot win on its own. A
// retry that has already fired is not stopped by Stop returning false, so
// Close first marks the manager closed under the same lock every commit takes.
// A retry that is mid-flight then finds the manager closed and returns without
// touching state, and Close waits for it to finish before returning.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	m.clearPendingLooseningLocked()
	m.mu.Unlock()
	// Waiting outside the lock: a retry still running needs m.mu to observe
	// the closed flag it is about to give up on.
	m.retries.Wait()
}

// Current returns a copy of the current last-good config and latest load error.
func (m *Manager) Current() (Config, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return cloneConfig(m.current), m.lastErr
}

// LastError returns the latest load/reload error.
func (m *Manager) LastError() error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.lastErr
}

// Reloads emits the latest reload result. Bursty results may be coalesced when
// the consumer has not caught up, preserving the newest success or failure.
func (m *Manager) Reloads() <-chan ReloadResult {
	return m.reloads
}

// WatchErrors emits watcher-backend failures without changing config validity.
func (m *Manager) WatchErrors() <-chan error {
	return m.watchErrs
}

// Reload reloads the file, preserving the last-good config on error.
//
// Before accepting a result, it waits for the file to settle (consecutive
// reads agreeing). A false-to-true enabled transition caused by an absent key
// then has to remain byte-identical across enabledLooseningHorizon; explicit
// enabled=true and every other transition keep the normal settle latency.
// See settledConfigSnapshot and #410. If the file is still changing when the
// settle budget runs out, Reload is a no-op: it leaves last-good and
// LastError untouched and returns nil, relying on a later fsnotify event
// (fired when the write finishes) or Watch's file check to trigger another
// attempt.
//
// After Close, Reload is also a no-op and returns nil.
func (m *Manager) Reload() error {
	return m.reload(false)
}

// reload does the work of Reload. With onlyChanges it reports and applies nothing if path still
// leads to what the last reload read.
func (m *Manager) reload(onlyChanges bool) error {
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()

	m.mu.RLock()
	closed := m.closed
	accepted := m.accepted
	m.mu.RUnlock()
	if closed {
		return nil
	}
	if onlyChanges && !accepted.exists {
		time.Sleep(reloadSettleInterval) // a file that stays missing settles without a wait
	}
	snap, ok := settledConfigSnapshot(m.path, accepted, m.snapshot)
	if !ok {
		// This may have been the loosening retry, which fires once, so let the check in Watch try again.
		m.mu.Lock()
		m.seen = fileSnapshot{exists: true} // no info, so any file differs, and a missing one counts as gone
		m.mu.Unlock()
		return nil
	}
	cfg, enabledDefined, err := loadSnapshotWithMetadata(m.path, snap)
	m.mu.Lock()
	defer m.mu.Unlock()
	// Re-checked under the write lock: Close may have run while this reload
	// was reading the file. Committing or publishing now would let shutdown
	// resolve a decision it is only allowed to stop.
	if m.closed {
		return nil
	}
	unchanged := sameInfo(snap.info, m.seen.info) && snapshotsEqual(snap, m.seen)
	m.seen = snap
	if snap.place != "" {
		m.from = snap.place
	}
	if m.home == "" && snap.exists {
		m.home = snap.place
	}
	if onlyChanges && unchanged {
		return nil
	}
	if held := m.pendingLoosening.snapshot; held.exists && !snap.exists {
		// The file vanished while its change was held: keep the last config, not defaults that may
		// turn presence on (#805). Keeping the snapshot without firstSeen makes every later look at
		// the missing file do the same, and starts a fresh horizon if the same file returns.
		m.clearPendingLooseningLocked()
		m.pendingLoosening.snapshot = held
		return nil
	}
	if err != nil {
		m.clearPendingLooseningLocked()
		m.lastErr = err
		m.publishReloadLocked(ReloadResult{Err: err})
		return err
	}
	m.acceptReloadLocked(cfg, snap, enabledDefined)
	return nil
}

// acceptReloadLocked is the only place a successfully decoded reload can
// replace current. Keeping the loosening guard at this state-commit choke
// point makes it impossible for a new reload path to bypass the rule
// accidentally, and applying it to ANY privacy-loosening transition (not just
// the global enabled flag) is what #447 requires: a truncating writer that
// drops or widens a directory allowlist, drops a show_directory/basename
// override, or drops a per-tool opt-out is exactly as dangerous as one that
// drops enabled, and used to have no protection at all.
func (m *Manager) acceptReloadLocked(cfg Config, snap fileSnapshot, enabledDefined bool) {
	ambiguousEnabledLoosening := !m.current.Enabled && cfg.Enabled && !enabledDefined
	globalEnabledChanged := m.current.Enabled != cfg.Enabled
	if ambiguousEnabledLoosening || permissivenessLoosened(m.current, cfg, globalEnabledChanged) {
		now := time.Now()
		if !snapshotsEqual(m.pendingLoosening.snapshot, snap) || m.pendingLoosening.firstSeen.IsZero() {
			m.clearPendingLooseningLocked()
			m.pendingLoosening.snapshot = snap
			m.pendingLoosening.firstSeen = now
		}
		elapsed := now.Sub(m.pendingLoosening.firstSeen)
		if elapsed < m.horizon {
			// A closed manager holds the loosening unresolved rather than
			// arming a retry that would outlive its owner.
			if m.pendingLoosening.retry == nil && !m.closed {
				delay := m.horizon - elapsed
				m.retries.Add(1)
				m.pendingLoosening.retry = time.AfterFunc(delay, func() {
					defer m.retries.Done()
					_ = m.reload(false)
				})
			}
			return
		}
	}

	m.clearPendingLooseningLocked()
	m.current = cfg
	m.accepted = snap
	m.lastErr = nil
	m.publishReloadLocked(ReloadResult{Config: cloneConfig(cfg)})
}

func (m *Manager) clearPendingLooseningLocked() {
	if timer := m.pendingLoosening.retry; timer != nil {
		// Stop reporting true is the only case where the retry func is
		// guaranteed never to run, so it is the only case where this call owns
		// the tracking entry the func would otherwise release itself. Stop
		// reporting false means the func has already fired (possibly it is the
		// very call stack running this), and its own deferred Done covers it.
		if timer.Stop() {
			m.retries.Done()
		}
	}
	m.pendingLoosening = pendingEnabledLoosening{}
}

func (m *Manager) publishReloadLocked(next ReloadResult) {
	select {
	case m.reloads <- next:
	default:
		select {
		case <-m.reloads:
		default:
		}
		select {
		case m.reloads <- next:
		default:
		}
	}
}

func (m *Manager) reportWatchFailure(err error) {
	select {
	case m.watchErrs <- err:
	default:
		select {
		case <-m.watchErrs:
		default:
		}
		select {
		case m.watchErrs <- err:
		default:
		}
	}
}

// configCheckInterval bounds how long a repointed config link goes unnoticed.
const configCheckInterval = time.Second

// Watch reloads config changes until ctx is cancelled.
func (m *Manager) Watch(ctx context.Context) error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	dir := filepath.Dir(m.path)
	if err := addDir(watcher, dir); err != nil {
		_ = watcher.Close()
		return err
	}
	// A symlinked config is saved in its target's directory (#638), which inotify
	// on the link's directory never sees, so watch the target too.
	// shortcut: resolved once per Watch; after the link moves, the check below finds edits, about 1 s later than an event.
	target := filepath.Clean(m.path)
	resolved, err := filepath.EvalSymlinks(m.path)
	if errors.Is(err, fs.ErrNotExist) {
		resolved, err = danglingTarget(m.path) // Save creates this file (#689); a plain missing config errors here and stays unresolved
	}
	if err == nil {
		m.mu.Lock()
		m.home = resolved
		m.mu.Unlock()
	}
	if err == nil && resolved != target {
		target = resolved
		if targetDir := filepath.Dir(target); targetDir != dir {
			if err := addDir(watcher, targetDir); err != nil {
				m.reportWatchFailure(err) // keep watching the link's directory as before
			}
		}
	}

	// When the link's directory is itself reached through a symlink, both watches are one
	// directory and the target's events arrive under the link's directory (#732).
	alias := filepath.Join(dir, filepath.Base(target))

	var last lastFound
	if runtime.GOOS == "darwin" {
		m.fileDeleted(&last) // remember where the config is now
	}

	go func() {
		defer watcher.Close()
		defer last.set(nil)
		// No event reports a link moved outside the watched directories, and kqueue reports
		// no replaced link at all, so also check the file itself (#770).
		ticker := time.NewTicker(configCheckInterval)
		defer ticker.Stop()
		for {
			select {
			case event, ok := <-watcher.Events:
				if !ok {
					return
				}
				if name := filepath.Clean(event.Name); name != filepath.Clean(m.path) && name != target && name != alias {
					continue
				}
				if event.Has(fsnotify.Write) || event.Has(fsnotify.Create) || event.Has(fsnotify.Rename) || event.Has(fsnotify.Remove) {
					// The event may be about what the path led to before (#983), or a new time on a device or
					// folder (#898). The settle wait keeps a fast writer there from keeping this loop busy.
					_ = m.reload(true)
				}
			case <-ticker.C:
				if m.fileChanged() {
					if runtime.GOOS == "darwin" {
						m.fileDeleted(&last) // remember the folder now, because the file may be gone after the load (#969)
					}
					_ = m.Reload()
				}
				// Events miss a deletion in a folder addDir skipped, or once a pipe blocks the library (#859).
				if runtime.GOOS == "darwin" && m.fileDeleted(&last) {
					_ = m.Reload()
				}
			case err, ok := <-watcher.Errors:
				if !ok {
					return
				}
				m.reportWatchFailure(err)
			case <-ctx.Done():
				return
			}
		}
	}()
	return nil
}

// addDir watches dir for events. On macOS the library opens every entry of dir, following
// links, and waits forever on a pipe (#806), so a folder with a link to anything but a file or
// folder, or with a device in it, is left to the check in Watch.
// shortcut: a link to a pipe made after this look still blocks the library, until it opens files without waiting.
func addDir(watcher *fsnotify.Watcher, dir string) error {
	if runtime.GOOS == "darwin" {
		entries, _ := os.ReadDir(dir) // Add reports an unreadable folder
		for _, entry := range entries {
			if entry.Type()&(os.ModeSymlink|os.ModeDevice) == 0 {
				continue // the library skips a plain pipe or socket itself
			}
			info, err := os.Stat(filepath.Join(dir, entry.Name()))
			if err == nil && !info.Mode().IsRegular() && !info.IsDir() {
				return nil
			}
		}
	}
	err := watcher.Add(dir)
	for _, entry := range []error{syscall.ELOOP, syscall.ENOTDIR, syscall.ENAMETOOLONG, fs.ErrNotExist} {
		if errors.Is(err, entry) {
			// On macOS a link in dir that cannot be opened, or an entry that vanished, stops the library
			// (#984, #1013), but only after it started to watch dir, which is enough. Adding dir once more
			// tells: that does nothing if dir is watched, and fails if the error is about dir itself.
			return watcher.Add(dir)
		}
	}
	return err
}

// fileChanged reports whether path now leads to something the last reload did not read.
func (m *Manager) fileChanged() bool {
	now, err := statConfig(m.path)
	if err != nil {
		return false // a missing file is left to the events
	}
	m.mu.RLock()
	seen := m.seen
	m.mu.RUnlock()
	if !sameInfo(now, seen.info) {
		return true
	}
	// Permission or a lock can be lifted without changing the file, so try a failed read again.
	return seen.err != nil && !snapshotsEqual(m.snapshot(m.path), seen)
}

// sameInfo reports whether both are about one file that was not edited in between, or both are nil.
func sameInfo(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == b
	}
	if !os.SameFile(a, b) || a.Mode().Type() != b.Mode().Type() {
		return false
	}
	// Only a file's time and size say anything: any program writing to /dev/null changes its time (#898).
	return !a.Mode().IsRegular() || a.ModTime().Equal(b.ModTime()) && a.Size() == b.Size()
}

// lastFound is the folder at Manager.home, as the last check found it with a config in it. It is nil
// once the path led elsewhere: a repointed config keeps its settings when it disappears (#770).
type lastFound struct {
	dir *os.File // held open, see sameFolder
}

func (l *lastFound) set(dir *os.File) {
	_ = l.dir.Close()
	l.dir = dir
}

// openFolder opens dir only to recognise it later. 0x8000 is O_EVTONLY, which package syscall has
// on macOS alone: a folder opened that way does not keep its volume from being ejected. The "/."
// makes sure that nothing but a folder is opened.
func openFolder(dir string) (*os.File, error) {
	return os.OpenFile(dir+"/.", 0x8000, 0)
}

// sameFolder reports whether path is still the folder held. Device and inode numbers alone do not
// tell: the next volume mounted at the same place gets both again. But held fails once its volume is
// gone, so it is asked last, and while it is open no other folder gets its numbers. Except on FAT,
// where a folder deleted and made again gets them (#969) and so counts as the same.
func sameFolder(path string, held *os.File) bool {
	now, err := statConfig(path)
	if err != nil {
		return false
	}
	was, err := held.Stat()
	return err == nil && os.SameFile(was, now)
}

// fileDeleted reports whether the loaded config was deleted: the path still leads to home, the
// folder there is still the same one, and the file is gone. A removed or repointed link, or a
// folder that was deleted, moved, replaced or unmounted, keeps the last config. It has to see
// every check, because it also updates last.
func (m *Manager) fileDeleted(last *lastFound) bool {
	file, err := statConfig(m.path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	m.mu.Lock()
	if m.home == "" && err == nil {
		m.home, _ = filepath.EvalSymlinks(m.path)
	}
	seen, home, from := m.seen, m.home, m.from
	m.mu.Unlock()
	if err != nil {
		if place, err := configPlace(m.path); err != nil || place != home || !sameFolder(filepath.Dir(home), last.dir) {
			last.set(nil)
			return false
		}
		return seen.exists && from == home
	}
	// The folder first: if the file is still there after that, this is the folder it is in.
	dir, dirErr := openFolder(filepath.Dir(home))
	place, err := filepath.EvalSymlinks(m.path)
	switch {
	case err != nil: // gone just now, so leave it to the next check
	case dirErr != nil || place != home:
		last.set(nil)
	default:
		last.set(dir)
		m.mu.Lock()
		if os.SameFile(file, m.seen.info) {
			m.from = home // the constructor read it, or it was moved here since it was read
		}
		m.mu.Unlock()
		return false
	}
	_ = dir.Close()
	return false
}

// configPlace returns where path leads to although no file is there.
func configPlace(path string) (string, error) {
	place, err := danglingTarget(path)
	if errors.Is(err, fs.ErrNotExist) { // not a link
		var dir string
		dir, err = filepath.EvalSymlinks(filepath.Dir(path))
		place = filepath.Join(dir, filepath.Base(path))
	}
	return place, err
}

func statConfig(path string) (os.FileInfo, error) {
	info, err := os.Stat(path)
	if err == nil {
		// Windows reads the file's identity on first use, by path, which could then be the new file's.
		_ = os.SameFile(info, info)
	}
	return info, err
}

// EnsureConfigDir creates the config directory for callers that want to watch before the file exists.
func EnsureConfigDir(path string) error {
	dir := filepath.Dir(path)
	if dir == "." || dir == "" {
		return nil
	}
	return os.MkdirAll(dir, 0o755)
}
