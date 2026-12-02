// Package identity stores the agent name -> ed25519 public key pins the hub
// uses to authenticate agentd registrations (issue #798).
//
// The first registration that proves possession of a key pins it to the agent
// name (trust on first use). Later registrations for that name must prove
// possession of the same key until an operator releases or re-pins the name.
//
// A Store is either file-backed or in-memory. A file-backed store treats the
// file as the source of truth, so the operator CLI ("agent-hub pins ...") and
// a running hub share it without a restart:
//
//   - Reads (Lookup, List) use an in-memory copy of the parsed file that is
//     reloaded only when the file's identity (device, inode, size, mtime)
//     changes, so a lookup is a stat plus a map lookup. Writers replace the
//     file atomically, so a reader always sees a complete version.
//   - Writes (CheckOrPin taking a new pin, Release, Set) take an exclusive
//     flock on "<path>.lock" (bounded by LockTimeout), re-read the file,
//     apply the change and replace the file atomically.
//
// An in-memory store does not survive a restart.
package identity

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// FileVersion is the pin file format version.
const FileVersion = 1

const (
	// MaxAgentNameLen is the longest agent name, in bytes, the hub accepts.
	// It matches agentd's hub.name limit and the hub's session-token limit.
	MaxAgentNameLen = 128
	// MaxPinFileSize caps how much of the pin file is read.
	MaxPinFileSize = 4 << 20
	// MaxPins caps the number of pins; new pins beyond it are refused.
	MaxPins = 10000
	// LockTimeout bounds how long a write waits for the pin file lock.
	LockTimeout = 5 * time.Second
)

// ErrIdentityMismatch is returned when an agent name is pinned to a different
// public key than the one presented.
var ErrIdentityMismatch = errors.New("agent name is bound to a different identity key")

// ErrNotPinned is returned by Release when the name has no pin.
var ErrNotPinned = errors.New("agent name is not pinned")

// ErrStoreBusy is returned when the pin file lock cannot be taken within
// LockTimeout.
var ErrStoreBusy = errors.New("pin file is locked by another process")

// ErrTooManyPins is returned when a new pin would exceed MaxPins.
var ErrTooManyPins = fmt.Errorf("pin store holds the maximum of %d pins", MaxPins)

// ErrInvalidAgentName is returned for an agent name ValidateAgentName refuses.
var ErrInvalidAgentName = errors.New("invalid agent name")

// MismatchError carries the details of an identity mismatch. It matches
// ErrIdentityMismatch with errors.Is.
type MismatchError struct {
	Name      string
	PinnedKey string
}

func (e *MismatchError) Error() string {
	return fmt.Sprintf("agent name %q is bound to a different identity key", e.Name)
}

// Is reports whether target is ErrIdentityMismatch.
func (e *MismatchError) Is(target error) bool { return target == ErrIdentityMismatch }

// Pin is one name -> key binding.
type Pin struct {
	PublicKey string `json:"public_key"`
	PinnedAt  string `json:"pinned_at"`
}

// Entry is a Pin with its agent name, as returned by List.
type Entry struct {
	Name string
	Pin
}

type pinFile struct {
	Version int            `json:"version"`
	Pins    map[string]Pin `json:"pins"`
}

// fileStamp identifies one version of the pin file.
//
// In theory a stamp can match a different file version, giving a stale cache
// hit: on a filesystem with coarse mtime granularity, a newer file that
// reuses the cached version's inode, has the same size and lands in the same
// mtime tick. That is acceptable because every writer (the hub and the pins
// CLI) writes a new file and renames it over the old one: the new file's
// inode is allocated while the cached version still exists, so a single
// rewrite can never reuse it. It would take two rewrites by another process
// within one mtime tick, with no refresh in between, the second reusing the
// freed inode and matching the size exactly.
type fileStamp struct {
	exists bool
	dev    uint64
	ino    uint64
	size   int64
	mtime  int64
}

// Store holds agent identity pins.
type Store struct {
	path string // empty: in-memory

	mu  sync.Mutex
	mem map[string]Pin // in-memory pins, or the cached file contents

	// File-backed cache state: mem holds the file's pins as of stamp.
	cached bool
	stamp  fileStamp

	now         func() time.Time
	lockTimeout time.Duration
}

// NewMemoryStore returns a store that keeps pins in memory only.
func NewMemoryStore() *Store {
	return &Store{mem: make(map[string]Pin), now: time.Now, lockTimeout: LockTimeout}
}

// NewFileStore returns a store backed by the pin file at path. The file need
// not exist yet; it and its parent directory (mode 0700) are created on the
// first write. The existing file, if any, is read once to fail fast on
// corruption. Creating the store and reading from it never writes anything.
func NewFileStore(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("pin file path is empty")
	}
	s := &Store{path: path, now: time.Now, lockTimeout: LockTimeout}
	if _, err := s.List(); err != nil {
		return nil, err
	}
	return s, nil
}

// Path returns the pin file path, or "" for an in-memory store.
func (s *Store) Path() string { return s.path }

// Persistent reports whether pins survive a restart.
func (s *Store) Persistent() bool { return s.path != "" }

// ValidateAgentName checks an agent name: non-empty, at most MaxAgentNameLen
// bytes, valid UTF-8, and free of control, format (bidi, zero-width) and
// line/paragraph separator characters. The name is a line of the signed
// identity proof message, so it must not contain a newline. These are the
// same rules agentd applies to hub.name.
func ValidateAgentName(name string) error {
	if name == "" {
		return fmt.Errorf("%w: agent name is empty", ErrInvalidAgentName)
	}
	if len(name) > MaxAgentNameLen {
		return fmt.Errorf("%w: agent name is %d bytes, at most %d allowed", ErrInvalidAgentName, len(name), MaxAgentNameLen)
	}
	if !utf8.ValidString(name) {
		return fmt.Errorf("%w: agent name is not valid UTF-8", ErrInvalidAgentName)
	}
	if strings.IndexFunc(name, unsafeNameRune) >= 0 {
		return fmt.Errorf("%w: agent name contains a control, format or separator character", ErrInvalidAgentName)
	}
	return nil
}

func unsafeNameRune(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) ||
		unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r)
}

// ValidatePublicKey decodes a canonical standard-base64 ed25519 public key
// and checks that it is exactly ed25519.PublicKeySize bytes. Non-canonical
// encodings (non-zero padding bits, missing padding, embedded newlines) are
// refused, so two valid key strings are equal exactly when the keys are.
func ValidatePublicKey(b64 string) (ed25519.PublicKey, error) {
	raw, err := base64.StdEncoding.Strict().DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("public key is not valid base64: %w", err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("public key is %d bytes, want %d", len(raw), ed25519.PublicKeySize)
	}
	if base64.StdEncoding.EncodeToString(raw) != b64 {
		return nil, errors.New("public key is not canonical base64")
	}
	return ed25519.PublicKey(raw), nil
}

// Fingerprint returns a short, log-friendly fingerprint of a base64 public
// key ("SHA256:" + unpadded base64 of the SHA-256 of the key bytes). Keys that
// do not decode are fingerprinted over their literal string.
func Fingerprint(b64 string) string {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		raw = []byte(b64)
	}
	sum := sha256.Sum256(raw)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// Lookup returns the key pinned to name, if any.
func (s *Store) Lookup(name string) (key string, pinned bool, err error) {
	err = s.view(func(pins map[string]Pin) {
		var p Pin
		p, pinned = pins[name]
		key = p.PublicKey
	})
	return key, pinned, err
}

// CheckOrPin pins pubKey to name if the name is unpinned (pinnedNow is then
// true). If the name is already pinned to pubKey it returns (false, nil). If
// the name is pinned to a different key it returns a *MismatchError, which
// matches ErrIdentityMismatch. The check and the pin happen under the file
// lock, so a concurrent writer cannot slip a different pin in between.
func (s *Store) CheckOrPin(name, pubKey string) (pinnedNow bool, err error) {
	if err := ValidateAgentName(name); err != nil {
		return false, err
	}
	if _, err := ValidatePublicKey(pubKey); err != nil {
		return false, err
	}
	// Fast path: already pinned (to this or another key) needs no lock.
	key, pinned, err := s.Lookup(name)
	if err != nil {
		return false, err
	}
	if pinned {
		if key != pubKey {
			return false, &MismatchError{Name: name, PinnedKey: key}
		}
		return false, nil
	}
	err = s.update(func(pins map[string]Pin) (bool, error) {
		if p, ok := pins[name]; ok {
			if p.PublicKey != pubKey {
				return false, &MismatchError{Name: name, PinnedKey: p.PublicKey}
			}
			return false, nil
		}
		if len(pins) >= MaxPins {
			return false, ErrTooManyPins
		}
		pins[name] = Pin{PublicKey: pubKey, PinnedAt: s.now().UTC().Format(time.RFC3339)}
		pinnedNow = true
		return true, nil
	})
	return pinnedNow, err
}

// Release removes the pin for name, so the next registration pins anew. It
// returns ErrNotPinned if the name has no pin.
func (s *Store) Release(name string) error {
	return s.update(func(pins map[string]Pin) (bool, error) {
		if _, ok := pins[name]; !ok {
			return false, ErrNotPinned
		}
		delete(pins, name)
		return true, nil
	})
}

// Set pins pubKey to name, replacing any existing pin.
func (s *Store) Set(name, pubKey string) error {
	_, _, err := s.Replace(name, pubKey)
	return err
}

// Replace pins pubKey to name, replacing any existing pin, and returns the
// key that was pinned before (replaced is false if the name was unpinned).
func (s *Store) Replace(name, pubKey string) (oldKey string, replaced bool, err error) {
	if err := ValidateAgentName(name); err != nil {
		return "", false, err
	}
	if _, err := ValidatePublicKey(pubKey); err != nil {
		return "", false, err
	}
	err = s.update(func(pins map[string]Pin) (bool, error) {
		p, ok := pins[name]
		if !ok && len(pins) >= MaxPins {
			return false, ErrTooManyPins
		}
		oldKey, replaced = p.PublicKey, ok
		pins[name] = Pin{PublicKey: pubKey, PinnedAt: s.now().UTC().Format(time.RFC3339)}
		return true, nil
	})
	return oldKey, replaced, err
}

// List returns all pins sorted by agent name.
func (s *Store) List() ([]Entry, error) {
	var out []Entry
	err := s.view(func(pins map[string]Pin) {
		out = make([]Entry, 0, len(pins))
		for name, p := range pins {
			out = append(out, Entry{Name: name, Pin: p})
		}
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, err
}

// view runs fn over the current pins without modifying them. A file-backed
// store reloads its cache first if the file changed; it takes no file lock
// and creates nothing.
func (s *Store) view(fn func(map[string]Pin)) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.path == "" {
		fn(s.mem)
		return nil
	}
	if err := s.refreshLocked(); err != nil {
		return err
	}
	fn(s.mem)
	return nil
}

// refreshLocked reloads the cache if the pin file's stamp changed. s.mu must
// be held.
func (s *Store) refreshLocked() error {
	st, err := statFile(s.path)
	if err != nil {
		s.cached = false
		return fmt.Errorf("stat pin file: %w", err)
	}
	if s.cached && st == s.stamp {
		return nil
	}
	pins, stamp, err := s.readFile()
	if err != nil {
		s.cached = false
		return err
	}
	s.mem, s.stamp, s.cached = pins, stamp, true
	return nil
}

// update runs fn over a fresh read of the pins under the store's locks and,
// if fn reports a change, persists the result. fn's error aborts without
// writing.
func (s *Store) update(fn func(map[string]Pin) (bool, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.path == "" {
		_, err := fn(s.mem)
		return err
	}

	unlock, err := s.lockFile()
	if err != nil {
		return err
	}
	defer unlock()

	pins, stamp, err := s.readFile()
	if err != nil {
		s.cached = false
		return err
	}
	// The fresh read is the newest version; cache it before fn mutates a copy.
	s.mem, s.stamp, s.cached = pins, stamp, true

	work := make(map[string]Pin, len(pins)+1)
	for k, v := range pins {
		work[k] = v
	}
	changed, err := fn(work)
	if err != nil || !changed {
		return err
	}
	if err := s.writeFile(work); err != nil {
		s.cached = false
		return err
	}
	// We hold the file lock, so the file on disk is exactly work.
	if st, err := statFile(s.path); err == nil && st.exists {
		s.mem, s.stamp, s.cached = work, st, true
	} else {
		s.cached = false
	}
	return nil
}

// lockFile takes an exclusive flock on "<path>.lock", creating the parent
// directory and lock file as needed. The lock file is opened with
// O_NOFOLLOW. It retries a non-blocking flock until s.lockTimeout passes,
// then returns ErrStoreBusy.
func (s *Store) lockFile() (func(), error) {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return nil, fmt.Errorf("create pin file directory: %w", err)
	}
	f, err := os.OpenFile(s.path+".lock", os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open pin lock file: %w", err)
	}
	deadline := time.Now().Add(s.lockTimeout)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return nil, fmt.Errorf("lock pin file: %w", err)
		}
		if !time.Now().Before(deadline) {
			f.Close()
			return nil, fmt.Errorf("%w (waited %s for %s.lock)", ErrStoreBusy, s.lockTimeout, s.path)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

// statFile returns the stamp of the file at path; a missing file is a valid
// stamp with exists false.
func statFile(path string) (fileStamp, error) {
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return fileStamp{}, nil
	}
	if err != nil {
		return fileStamp{}, err
	}
	return stampOf(fi), nil
}

func stampOf(fi os.FileInfo) fileStamp {
	st := fileStamp{exists: true, size: fi.Size(), mtime: fi.ModTime().UnixNano()}
	if sys, ok := fi.Sys().(*syscall.Stat_t); ok {
		st.dev = uint64(sys.Dev) //nolint:unconvert // int32 on darwin
		st.ino = uint64(sys.Ino) //nolint:unconvert
	}
	return st
}

// readFile reads the pin file and returns its pins and the stamp of the
// version read (taken from the open file, so it matches the contents). A
// missing file is an empty pin set; an unreadable, oversized or malformed
// file is an error (fail closed).
func (s *Store) readFile() (map[string]Pin, fileStamp, error) {
	f, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return make(map[string]Pin), fileStamp{}, nil
	}
	if err != nil {
		return nil, fileStamp{}, fmt.Errorf("read pin file: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, fileStamp{}, fmt.Errorf("stat pin file: %w", err)
	}
	if fi.Size() > MaxPinFileSize {
		return nil, fileStamp{}, fmt.Errorf("pin file %s is %d bytes, larger than the %d byte limit", s.path, fi.Size(), MaxPinFileSize)
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxPinFileSize+1))
	if err != nil {
		return nil, fileStamp{}, fmt.Errorf("read pin file: %w", err)
	}
	if len(data) > MaxPinFileSize {
		return nil, fileStamp{}, fmt.Errorf("pin file %s is larger than the %d byte limit", s.path, MaxPinFileSize)
	}
	var pf pinFile
	if err := json.Unmarshal(data, &pf); err != nil {
		return nil, fileStamp{}, fmt.Errorf("pin file %s is corrupt: %w", s.path, err)
	}
	if pf.Version != FileVersion {
		return nil, fileStamp{}, fmt.Errorf("pin file %s has unsupported version %d (want %d)", s.path, pf.Version, FileVersion)
	}
	if pf.Pins == nil {
		pf.Pins = make(map[string]Pin)
	}
	for name, p := range pf.Pins {
		if name == "" {
			return nil, fileStamp{}, fmt.Errorf("pin file %s is corrupt: empty agent name", s.path)
		}
		if _, err := ValidatePublicKey(p.PublicKey); err != nil {
			return nil, fileStamp{}, fmt.Errorf("pin file %s is corrupt: pin for %q: %w", s.path, name, err)
		}
	}
	return pf.Pins, stampOf(fi), nil
}

// writeFile atomically replaces the pin file: temp file in the same
// directory (mode 0600), fsync, rename, then fsync the directory.
func (s *Store) writeFile(pins map[string]Pin) error {
	data, err := json.MarshalIndent(pinFile{Version: FileVersion, Pins: pins}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode pin file: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(s.path)
	tmp, err := os.CreateTemp(dir, filepath.Base(s.path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp pin file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename

	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("chmod temp pin file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp pin file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync temp pin file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp pin file: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("replace pin file: %w", err)
	}
	// The new contents are in place; a failed directory sync only weakens
	// durability across a crash, so log it rather than fail a write that
	// other readers can already see.
	d, err := os.Open(dir)
	if err != nil {
		slog.Warn("pin file written but its directory could not be opened for fsync", "dir", dir, "error", err)
		return nil
	}
	if err := d.Sync(); err != nil {
		slog.Warn("pin file written but directory fsync failed", "dir", dir, "error", err)
	}
	d.Close()
	return nil
}
