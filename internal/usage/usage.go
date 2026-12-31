package usage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"syscall"
	"time"
)

const (
	defaultStateDir  = ".local/state"
	appStateDir      = "termp"
	defaultStateFile = "usage.json"
	maxEntries       = 1024
	retentionPeriod  = 90 * 24 * time.Hour
)

// MaxStateFileSize bounds every state, cache and PID file that termp reads. The
// PID file and discord.json hold an executable path, which on Windows can take
// about 192 KiB of JSON (32,767 characters of up to six bytes).
const MaxStateFileSize = 1 << 20

// ErrStateFileTooLarge reports a file above MaxStateFileSize.
var ErrStateFileTooLarge = fmt.Errorf("state file exceeds %d bytes", MaxStateFileSize)

// Entry records local-only usage for one known tool.
type Entry struct {
	Count    int       `json:"count"`
	LastSeen time.Time `json:"last_seen"`
	Seconds  int64     `json:"seconds,omitempty"`
}

// Store is a concurrency-safe usage map keyed by tool ID.
type Store struct {
	mu    sync.RWMutex
	Tools map[string]Entry `json:"tools"`
}

type diskStore struct {
	Tools map[string]Entry `json:"tools"`
}

type statePathResolver struct {
	goos         string
	getenv       func(string) string
	userHomeDir  func() (string, error)
	userCacheDir func() (string, error)
	stat         func(string) (os.FileInfo, error)
	copyFile     func(string, string) error
}

// StatePath returns the XDG-aware usage state path.
func StatePath() string {
	return statePathFor(statePathResolver{
		goos:         runtime.GOOS,
		getenv:       os.Getenv,
		userHomeDir:  os.UserHomeDir,
		userCacheDir: os.UserCacheDir,
		stat:         os.Stat,
		copyFile:     copyStateFileBestEffort,
	})
}

func statePathFor(resolver statePathResolver) string {
	if resolver.goos == "windows" {
		return windowsStatePathFor(resolver)
	}
	if xdg := resolver.getenv("XDG_STATE_HOME"); xdg != "" {
		return filepath.Join(xdg, appStateDir, defaultStateFile)
	}
	home, err := resolver.userHomeDir()
	if err != nil || home == "" {
		return filepath.Join(appStateDir, defaultStateFile)
	}
	return filepath.Join(home, defaultStateDir, appStateDir, defaultStateFile)
}

func windowsStatePathFor(resolver statePathResolver) string {
	native := filepath.Join(appStateDir, defaultStateFile)
	if cacheDir, err := resolver.userCacheDir(); err == nil && cacheDir != "" {
		native = filepath.Join(cacheDir, appStateDir, defaultStateFile)
	}
	home, err := resolver.userHomeDir()
	if err != nil || home == "" {
		return native
	}
	legacy := filepath.Join(home, defaultStateDir, appStateDir, defaultStateFile)
	return migrateStatePath(native, legacy, resolver)
}

func migrateStatePath(native, legacy string, resolver statePathResolver) string {
	// Prefer the native Windows path, but copy an existing legacy file forward
	// before using it; if migration fails, keep reading the legacy file.
	if _, err := resolver.stat(native); err == nil {
		return native
	}
	if _, err := resolver.stat(legacy); err != nil {
		return native
	}
	if err := resolver.copyFile(legacy, native); err != nil {
		return legacy
	}
	return native
}

func copyStateFileBestEffort(from, to string) error {
	data, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	dir := filepath.Dir(to)
	if dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(to)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, to)
}

// New returns an empty usage store.
func New() *Store {
	return &Store{Tools: make(map[string]Entry)}
}

// Load reads a usage store from path. A missing file returns an empty store
// with a nil error. A corrupt, oversize, or otherwise unreadable file also
// returns an empty store, but with the underlying error: absent and corrupt
// are not the same outcome, and a caller must not treat a non-nil error as
// license to save the returned empty store back over the real file (#567).
func Load(path string) (*Store, error) {
	data, err := readFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return New(), nil
	}
	if err != nil {
		return New(), err
	}
	var disk diskStore
	if err := json.Unmarshal(data, &disk); err != nil {
		return New(), fmt.Errorf("usage state file is corrupt: %w", err)
	}
	store := New()
	for id, entry := range disk.Tools {
		store.Tools[id] = entry
	}
	store.enforceCap()
	return store, nil
}

// Save writes store to path atomically.
func Save(path string, store *Store) error {
	if store == nil {
		store = New()
	}
	store.enforceCap()
	snapshot := store.snapshot()
	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	if dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return replaceFile(tmpPath, path)
}

// Record marks toolID as seen at now.
func (s *Store) Record(toolID string, now time.Time) {
	if toolID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Tools == nil {
		s.Tools = make(map[string]Entry)
	}
	entry := s.Tools[toolID]
	if entry.Count < math.MaxInt {
		entry.Count++
	}
	entry.LastSeen = now
	s.Tools[toolID] = entry
	s.enforceCapLocked()
}

// Prune removes entries that have been absent from the known registry for the
// retention period. An empty registry means registry data is unavailable, so
// only the hard entry cap is enforced.
func (s *Store) Prune(knownToolIDs []string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(knownToolIDs) > 0 {
		known := make(map[string]struct{}, len(knownToolIDs))
		for _, id := range knownToolIDs {
			known[id] = struct{}{}
		}
		cutoff := now.Add(-retentionPeriod)
		for id, entry := range s.Tools {
			if _, ok := known[id]; !ok && entry.LastSeen.Before(cutoff) {
				delete(s.Tools, id)
			}
		}
	}
	s.enforceCapLocked()
}

// Rank returns tool IDs ordered by usage count, then recency.
func (s *Store) Rank() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ids := make([]string, 0, len(s.Tools))
	for id := range s.Tools {
		ids = append(ids, id)
	}
	sort.SliceStable(ids, func(i, j int) bool {
		left := s.Tools[ids[i]]
		right := s.Tools[ids[j]]
		if left.Count != right.Count {
			return left.Count > right.Count
		}
		if !left.LastSeen.Equal(right.LastSeen) {
			return left.LastSeen.After(right.LastSeen)
		}
		return ids[i] < ids[j]
	})
	return ids
}

func (s *Store) snapshot() diskStore {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := diskStore{Tools: make(map[string]Entry, len(s.Tools))}
	for id, entry := range s.Tools {
		out.Tools[id] = entry
	}
	return out
}

func (s *Store) enforceCap() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.enforceCapLocked()
}

func (s *Store) enforceCapLocked() {
	if len(s.Tools) <= maxEntries {
		return
	}
	ids := make([]string, 0, len(s.Tools))
	for id := range s.Tools {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		left := s.Tools[ids[i]]
		right := s.Tools[ids[j]]
		if !left.LastSeen.Equal(right.LastSeen) {
			return left.LastSeen.Before(right.LastSeen)
		}
		if left.Count != right.Count {
			return left.Count < right.Count
		}
		return ids[i] < ids[j]
	})
	for _, id := range ids[:len(ids)-maxEntries] {
		delete(s.Tools, id)
	}
}

// ReadStateFile reads a small file without ever blocking: anything but a
// regular file of at most MaxStateFileSize bytes is an error.
func ReadStateFile(path string) ([]byte, error) {
	// Opening a named pipe waits for a writer without O_NONBLOCK, which Windows ignores.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return ReadOpenStateFile(file)
}

// ReadOpenStateFile is ReadStateFile for a file the caller opened, with
// O_NONBLOCK, and checked itself.
func ReadOpenStateFile(file *os.File) ([]byte, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", file.Name())
	}
	if info.Size() > MaxStateFileSize {
		return nil, ErrStateFileTooLarge
	}
	// The file can grow after the size check.
	data, err := io.ReadAll(io.LimitReader(file, MaxStateFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxStateFileSize {
		return nil, ErrStateFileTooLarge
	}
	return data, nil
}
