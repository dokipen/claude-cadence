package identity

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func newKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return base64.StdEncoding.EncodeToString(pub)
}

// stores returns a fresh in-memory and file-backed store so each behaviour is
// checked against both backends.
func stores(t *testing.T) map[string]*Store {
	t.Helper()
	fs, err := NewFileStore(filepath.Join(t.TempDir(), "state", "pins.json"))
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	return map[string]*Store{"memory": NewMemoryStore(), "file": fs}
}

func TestStore_TOFUAndMismatch(t *testing.T) {
	for kind, s := range stores(t) {
		t.Run(kind, func(t *testing.T) {
			k1, k2 := newKey(t), newKey(t)

			pinned, err := s.CheckOrPin("a", k1)
			if err != nil || !pinned {
				t.Fatalf("first CheckOrPin = (%v, %v), want (true, nil)", pinned, err)
			}
			pinned, err = s.CheckOrPin("a", k1)
			if err != nil || pinned {
				t.Fatalf("same-key CheckOrPin = (%v, %v), want (false, nil)", pinned, err)
			}
			_, err = s.CheckOrPin("a", k2)
			if !errors.Is(err, ErrIdentityMismatch) {
				t.Fatalf("other-key CheckOrPin err = %v, want ErrIdentityMismatch", err)
			}
			var me *MismatchError
			if !errors.As(err, &me) || me.PinnedKey != k1 || me.Name != "a" {
				t.Fatalf("mismatch error = %#v, want name a, pinned key k1", err)
			}
			key, ok, err := s.Lookup("a")
			if err != nil || !ok || key != k1 {
				t.Fatalf("Lookup = (%q, %v, %v), want (k1, true, nil)", key, ok, err)
			}
			if _, ok, _ := s.Lookup("b"); ok {
				t.Fatal("Lookup(b) reported pinned")
			}
		})
	}
}

func TestStore_ReleaseThenRepin(t *testing.T) {
	for kind, s := range stores(t) {
		t.Run(kind, func(t *testing.T) {
			k1, k2 := newKey(t), newKey(t)
			if _, err := s.CheckOrPin("a", k1); err != nil {
				t.Fatal(err)
			}
			if err := s.Release("a"); err != nil {
				t.Fatalf("Release: %v", err)
			}
			if err := s.Release("a"); !errors.Is(err, ErrNotPinned) {
				t.Fatalf("second Release err = %v, want ErrNotPinned", err)
			}
			pinned, err := s.CheckOrPin("a", k2)
			if err != nil || !pinned {
				t.Fatalf("CheckOrPin after release = (%v, %v), want (true, nil)", pinned, err)
			}
		})
	}
}

func TestStore_SetReplaces(t *testing.T) {
	for kind, s := range stores(t) {
		t.Run(kind, func(t *testing.T) {
			k1, k2 := newKey(t), newKey(t)
			if _, err := s.CheckOrPin("a", k1); err != nil {
				t.Fatal(err)
			}
			if err := s.Set("a", k2); err != nil {
				t.Fatalf("Set: %v", err)
			}
			if _, err := s.CheckOrPin("a", k1); !errors.Is(err, ErrIdentityMismatch) {
				t.Fatalf("old key err = %v, want mismatch", err)
			}
			if _, err := s.CheckOrPin("a", k2); err != nil {
				t.Fatalf("new key: %v", err)
			}
			if err := s.Set("a", "not-a-key"); err == nil {
				t.Fatal("Set accepted an invalid key")
			}
			list, err := s.List()
			if err != nil || len(list) != 1 || list[0].Name != "a" || list[0].PublicKey != k2 || list[0].PinnedAt == "" {
				t.Fatalf("List = %+v, %v", list, err)
			}
		})
	}
}

func TestValidatePublicKey(t *testing.T) {
	if _, err := ValidatePublicKey(newKey(t)); err != nil {
		t.Fatalf("valid key rejected: %v", err)
	}
	for _, bad := range []string{"", "!!!", base64.StdEncoding.EncodeToString(make([]byte, 31)), base64.StdEncoding.EncodeToString(make([]byte, 33))} {
		if _, err := ValidatePublicKey(bad); err == nil {
			t.Errorf("ValidatePublicKey(%q) accepted", bad)
		}
	}
}

func TestFileStore_PersistsAcrossInstancesWithMode0600(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "pins.json")
	s1, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	k := newKey(t)
	if _, err := s1.CheckOrPin("a", k); err != nil {
		t.Fatal(err)
	}

	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("pin file mode = %o, want 600", st.Mode().Perm())
	}
	dst, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if dst.Mode().Perm() != 0o700 {
		t.Errorf("pin dir mode = %o, want 700", dst.Mode().Perm())
	}

	var pf struct {
		Version int `json:"version"`
		Pins    map[string]struct {
			PublicKey string `json:"public_key"`
			PinnedAt  string `json:"pinned_at"`
		} `json:"pins"`
	}
	data, _ := os.ReadFile(path)
	if err := json.Unmarshal(data, &pf); err != nil {
		t.Fatalf("pin file not JSON: %v", err)
	}
	if pf.Version != 1 || pf.Pins["a"].PublicKey != k || pf.Pins["a"].PinnedAt == "" {
		t.Fatalf("unexpected pin file contents: %s", data)
	}

	s2, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s2.CheckOrPin("a", newKey(t)); !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("second instance err = %v, want mismatch", err)
	}
	// A change through one instance is seen by the other without reload.
	if err := s2.Release("a"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s1.Lookup("a"); ok {
		t.Fatal("release via second instance not visible to first")
	}
}

func TestFileStore_CorruptFileErrors(t *testing.T) {
	for name, content := range map[string]string{
		"garbage":     "{not json",
		"empty":       "",
		"bad version": `{"version":2,"pins":{}}`,
		"bad key":     `{"version":1,"pins":{"a":{"public_key":"xx","pinned_at":"2026-01-01T00:00:00Z"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "pins.json")
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := NewFileStore(path); err == nil {
				t.Fatal("NewFileStore accepted a corrupt file")
			}
			// Bypass the constructor's fail-fast read to check each operation.
			s := &Store{path: path, now: time.Now}
			if _, err := s.CheckOrPin("a", newKey(t)); err == nil {
				t.Fatal("CheckOrPin succeeded on a corrupt file")
			}
			if _, _, err := s.Lookup("a"); err == nil {
				t.Fatal("Lookup succeeded on a corrupt file")
			}
		})
	}
}

func TestStore_ConcurrentCheckOrPinPinsExactlyOne(t *testing.T) {
	for kind, s := range stores(t) {
		t.Run(kind, func(t *testing.T) {
			const n = 16
			keys := make([]string, n)
			for i := range keys {
				keys[i] = newKey(t)
			}
			// For the file backend, half the goroutines use a second store
			// instance so the flock (not just the mutex) is exercised.
			other := s
			if s.Persistent() {
				var err error
				other, err = NewFileStore(s.Path())
				if err != nil {
					t.Fatal(err)
				}
			}

			var wg sync.WaitGroup
			var mu sync.Mutex
			winners := 0
			mismatches := 0
			for i := 0; i < n; i++ {
				st := s
				if i%2 == 1 {
					st = other
				}
				wg.Add(1)
				go func(st *Store, key string) {
					defer wg.Done()
					pinned, err := st.CheckOrPin("race", key)
					mu.Lock()
					defer mu.Unlock()
					switch {
					case err == nil && pinned:
						winners++
					case errors.Is(err, ErrIdentityMismatch):
						mismatches++
					default:
						t.Errorf("unexpected result (%v, %v)", pinned, err)
					}
				}(st, keys[i])
			}
			wg.Wait()
			if winners != 1 || mismatches != n-1 {
				t.Fatalf("winners=%d mismatches=%d, want 1 and %d", winners, mismatches, n-1)
			}
		})
	}
}

func TestValidatePublicKey_RejectsNonCanonical(t *testing.T) {
	valid := newKey(t)
	if _, err := ValidatePublicKey(valid); err != nil {
		t.Fatalf("valid key rejected: %v", err)
	}
	// 32 bytes encode to 43 data characters + "="; the last data character
	// carries two zero padding bits. Setting one decodes leniently to the
	// same key but is not the canonical encoding.
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	last := strings.IndexByte(alphabet, valid[42])
	nonCanonical := valid[:42] + string(alphabet[last|1]) + "="
	if raw, err := base64.StdEncoding.DecodeString(nonCanonical); err != nil || len(raw) != 32 {
		t.Fatalf("test setup: lenient decode of %q failed: %v", nonCanonical, err)
	}
	for _, bad := range []string{
		nonCanonical,
		strings.TrimSuffix(valid, "="),   // missing padding
		valid[:20] + "\n" + valid[20:],   // embedded newline (ignored by the decoder)
		valid[:20] + "\r\n" + valid[20:], // embedded CRLF
	} {
		if _, err := ValidatePublicKey(bad); err == nil {
			t.Errorf("ValidatePublicKey(%q) accepted a non-canonical encoding", bad)
		}
	}
}

func TestValidateAgentName(t *testing.T) {
	for _, ok := range []string{"a", "host-1.example", "bob's box", "ünïcode", strings.Repeat("x", MaxAgentNameLen)} {
		if err := ValidateAgentName(ok); err != nil {
			t.Errorf("ValidateAgentName(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", strings.Repeat("x", MaxAgentNameLen+1), "a\nb", "a\rb", "a\x00b", "a\tb",
		"a‮b", "a​b", "a b", "a b", "\xff"} {
		if err := ValidateAgentName(bad); !errors.Is(err, ErrInvalidAgentName) {
			t.Errorf("ValidateAgentName(%q) = %v, want ErrInvalidAgentName", bad, err)
		}
	}
	s := NewMemoryStore()
	if err := s.Set("a\nb", newKey(t)); !errors.Is(err, ErrInvalidAgentName) {
		t.Errorf("Set with newline name = %v, want ErrInvalidAgentName", err)
	}
	if _, err := s.CheckOrPin("a\nb", newKey(t)); !errors.Is(err, ErrInvalidAgentName) {
		t.Errorf("CheckOrPin with newline name = %v, want ErrInvalidAgentName", err)
	}
}

func TestFileStore_ReadsCreateNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	path := filepath.Join(dir, "pins.json")
	s, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.List(); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Lookup("a"); err != nil || ok {
		t.Fatalf("Lookup = (%v, %v)", ok, err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reads created %s (stat err %v)", dir, err)
	}
}

func TestFileStore_LookupUsesCacheUntilFileChanges(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	path := filepath.Join(t.TempDir(), "pins.json")
	s1, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	k := newKey(t)
	if err := s1.Set("a", k); err != nil {
		t.Fatal(err)
	}
	// Make the file unreadable: a cached lookup only stats it.
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if key, ok, err := s1.Lookup("a"); err != nil || !ok || key != k {
		t.Fatalf("cached Lookup = (%q, %v, %v), want k", key, ok, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}

	// A write through a second instance (the CLI) changes the file's stamp,
	// so the first instance reloads.
	s2, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.Release("a"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s1.Lookup("a"); err != nil || ok {
		t.Fatalf("Lookup after release via second instance = (%v, %v), want unpinned", ok, err)
	}
	k2 := newKey(t)
	if err := s2.Set("a", k2); err != nil {
		t.Fatal(err)
	}
	if key, _, _ := s1.Lookup("a"); key != k2 {
		t.Fatalf("Lookup after re-pin via second instance = %q, want k2", key)
	}

	// Corruption is noticed on the next lookup (fail closed).
	if err := os.WriteFile(path, []byte("{garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s1.Lookup("a"); err == nil {
		t.Fatal("Lookup succeeded on a corrupted file")
	}
}

func TestFileStore_LockTimeout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pins.json")
	s, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	s.lockTimeout = 100 * time.Millisecond

	f, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	if err := s.Set("a", newKey(t)); !errors.Is(err, ErrStoreBusy) {
		t.Fatalf("Set while locked = %v, want ErrStoreBusy", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Set waited %s, want about 100ms", d)
	}
	// Reads need no lock.
	if _, _, err := s.Lookup("a"); err != nil {
		t.Fatalf("Lookup while locked: %v", err)
	}

	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	if err := s.Set("a", newKey(t)); err != nil {
		t.Fatalf("Set after unlock: %v", err)
	}
}

func TestFileStore_LockFileSymlinkRefused(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pins.json")
	target := filepath.Join(dir, "elsewhere")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path+".lock"); err != nil {
		t.Fatal(err)
	}
	s, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Set("a", newKey(t)); err == nil {
		t.Fatal("Set followed a symlinked lock file")
	}
}

func TestFileStore_OversizedFileRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pins.json")
	if err := os.WriteFile(path, make([]byte, MaxPinFileSize+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileStore(path); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("NewFileStore on oversized file = %v, want size limit error", err)
	}
}

func TestStore_MaxPins(t *testing.T) {
	s := NewMemoryStore()
	k := newKey(t)
	for i := 0; i < MaxPins; i++ {
		s.mem[fmt.Sprintf("agent-%d", i)] = Pin{PublicKey: k}
	}
	if _, err := s.CheckOrPin("new", k); !errors.Is(err, ErrTooManyPins) {
		t.Fatalf("CheckOrPin past the cap = %v, want ErrTooManyPins", err)
	}
	if err := s.Set("new", k); !errors.Is(err, ErrTooManyPins) {
		t.Fatalf("Set past the cap = %v, want ErrTooManyPins", err)
	}
	// Existing names can still be re-pinned and checked.
	if err := s.Set("agent-1", newKey(t)); err != nil {
		t.Fatalf("re-pin at the cap: %v", err)
	}
	if _, err := s.CheckOrPin("agent-2", k); err != nil {
		t.Fatalf("CheckOrPin of an existing pin at the cap: %v", err)
	}
}

func TestStore_ReplaceReportsOldKey(t *testing.T) {
	s := NewMemoryStore()
	k1, k2 := newKey(t), newKey(t)
	if old, replaced, err := s.Replace("a", k1); err != nil || replaced || old != "" {
		t.Fatalf("first Replace = (%q, %v, %v)", old, replaced, err)
	}
	if old, replaced, err := s.Replace("a", k2); err != nil || !replaced || old != k1 {
		t.Fatalf("second Replace = (%q, %v, %v), want k1 replaced", old, replaced, err)
	}
}
