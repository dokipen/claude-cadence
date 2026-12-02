// Package identity stores the agent name -> ed25519 public key pins the hub
// uses to authenticate agentd registrations (issue #798).
//
// The first registration that proves possession of a key pins it to the agent
// name (trust on first use). Later registrations for that name must prove
// possession of the same key until an operator releases or re-pins the name.
//
// A Store is either file-backed or in-memory. A file-backed store treats the
// file as the source of truth: every operation takes an exclusive flock on
// "<path>.lock", reads the file, applies its change, and replaces the file
// atomically. That lets the operator CLI ("agent-hub pins ...") and a running
// hub share the file without a restart. An in-memory store does not survive
// a restart.
package identity

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"
)

// FileVersion is the pin file format version.
const FileVersion = 1

// ErrIdentityMismatch is returned when an agent name is pinned to a different
// public key than the one presented.
var ErrIdentityMismatch = errors.New("agent name is bound to a different identity key")

// ErrNotPinned is returned by Release when the name has no pin.
var ErrNotPinned = errors.New("agent name is not pinned")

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

// Store holds agent identity pins.
type Store struct {
	path string // empty: in-memory

	mu  sync.Mutex
	mem map[string]Pin

	now func() time.Time
}

// NewMemoryStore returns a store that keeps pins in memory only.
func NewMemoryStore() *Store {
	return &Store{mem: make(map[string]Pin), now: time.Now}
}

// NewFileStore returns a store backed by the pin file at path. The file need
// not exist yet; its parent directory is created (mode 0700) on first write.
// The existing file, if any, is read once to fail fast on corruption.
func NewFileStore(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("pin file path is empty")
	}
	s := &Store{path: path, now: time.Now}
	if _, err := s.List(); err != nil {
		return nil, err
	}
	return s, nil
}

// Path returns the pin file path, or "" for an in-memory store.
func (s *Store) Path() string { return s.path }

// Persistent reports whether pins survive a restart.
func (s *Store) Persistent() bool { return s.path != "" }

// ValidatePublicKey decodes a standard-base64 ed25519 public key and checks
// that it is exactly ed25519.PublicKeySize bytes.
func ValidatePublicKey(b64 string) (ed25519.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("public key is not valid base64: %w", err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("public key is %d bytes, want %d", len(raw), ed25519.PublicKeySize)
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
// matches ErrIdentityMismatch.
func (s *Store) CheckOrPin(name, pubKey string) (pinnedNow bool, err error) {
	if _, err := ValidatePublicKey(pubKey); err != nil {
		return false, err
	}
	err = s.update(func(pins map[string]Pin) (bool, error) {
		if p, ok := pins[name]; ok {
			if p.PublicKey != pubKey {
				return false, &MismatchError{Name: name, PinnedKey: p.PublicKey}
			}
			return false, nil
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
	if name == "" {
		return errors.New("agent name is empty")
	}
	if _, err := ValidatePublicKey(pubKey); err != nil {
		return err
	}
	return s.update(func(pins map[string]Pin) (bool, error) {
		pins[name] = Pin{PublicKey: pubKey, PinnedAt: s.now().UTC().Format(time.RFC3339)}
		return true, nil
	})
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

// view runs fn over the current pins without modifying them.
func (s *Store) view(fn func(map[string]Pin)) error {
	return s.update(func(pins map[string]Pin) (bool, error) {
		fn(pins)
		return false, nil
	})
}

// update runs fn over the current pins under the store's locks and, if fn
// reports a change, persists the result. fn's error aborts without writing.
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

	pins, err := s.readFile()
	if err != nil {
		return err
	}
	changed, err := fn(pins)
	if err != nil || !changed {
		return err
	}
	return s.writeFile(pins)
}

// lockFile takes an exclusive flock on "<path>.lock", creating the parent
// directory and lock file as needed.
func (s *Store) lockFile() (func(), error) {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return nil, fmt.Errorf("create pin file directory: %w", err)
	}
	f, err := os.OpenFile(s.path+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open pin lock file: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock pin file: %w", err)
	}
	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

// readFile reads the pin file. A missing file is an empty pin set; an
// unreadable or malformed file is an error (fail closed).
func (s *Store) readFile() (map[string]Pin, error) {
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return make(map[string]Pin), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read pin file: %w", err)
	}
	var pf pinFile
	if err := json.Unmarshal(data, &pf); err != nil {
		return nil, fmt.Errorf("pin file %s is corrupt: %w", s.path, err)
	}
	if pf.Version != FileVersion {
		return nil, fmt.Errorf("pin file %s has unsupported version %d (want %d)", s.path, pf.Version, FileVersion)
	}
	if pf.Pins == nil {
		pf.Pins = make(map[string]Pin)
	}
	for name, p := range pf.Pins {
		if name == "" {
			return nil, fmt.Errorf("pin file %s is corrupt: empty agent name", s.path)
		}
		if _, err := ValidatePublicKey(p.PublicKey); err != nil {
			return nil, fmt.Errorf("pin file %s is corrupt: pin for %q: %w", s.path, name, err)
		}
	}
	return pf.Pins, nil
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
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
	return nil
}
