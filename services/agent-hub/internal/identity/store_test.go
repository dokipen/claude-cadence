package identity

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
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
