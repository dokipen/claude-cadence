package identity

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func TestLoadOrCreate_CreatesPrivateFileAndReuses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "hub-identity.key")
	k1, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("key file mode = %04o, want 0600", perm)
	}
	di, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if perm := di.Mode().Perm(); perm != 0o700 {
		t.Errorf("key dir mode = %04o, want 0700", perm)
	}
	data, _ := os.ReadFile(path)
	if !strings.HasSuffix(string(data), "\n") || strings.Count(string(data), "\n") != 1 {
		t.Errorf("key file should be one line: %q", data)
	}
	pub, err := base64.StdEncoding.DecodeString(k1.PublicKeyB64())
	if err != nil || len(pub) != ed25519.PublicKeySize {
		t.Fatalf("public key %q is not a base64 Ed25519 key", k1.PublicKeyB64())
	}
	if k1.Path() != path {
		t.Errorf("Path() = %q", k1.Path())
	}
	// No temp files are left behind.
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Errorf("dir holds %d entries, want only the key file", len(entries))
	}

	k2, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	k3, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if k2.PublicKeyB64() != k1.PublicKeyB64() || k3.PublicKeyB64() != k1.PublicKeyB64() {
		t.Error("reloaded key differs from the created key")
	}
}

func TestLoad_Missing(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "none.key"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Load(missing) = %v, want ErrNotExist", err)
	}
}

func TestLoad_CorruptFilesRefused(t *testing.T) {
	seed := bytes.Repeat([]byte{7}, ed25519.SeedSize)
	for name, content := range map[string]string{
		"empty":        "",
		"not base64":   "not-base64!!\n",
		"short seed":   base64.StdEncoding.EncodeToString(seed[:16]) + "\n",
		"long seed":    base64.StdEncoding.EncodeToString(append(seed, 1)) + "\n",
		"full privkey": base64.StdEncoding.EncodeToString(ed25519.NewKeyFromSeed(seed)) + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hub-identity.key")
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "corrupt") {
				t.Fatalf("Load = %v, want corrupt error", err)
			}
			// LoadOrCreate must not replace a corrupt key.
			if _, err := LoadOrCreate(path); err == nil {
				t.Fatal("LoadOrCreate accepted a corrupt key")
			}
			if got, _ := os.ReadFile(path); string(got) != content {
				t.Error("corrupt key file was modified")
			}
		})
	}
}

func TestLoad_ErrorDoesNotQuoteContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub-identity.key")
	if err := os.WriteFile(path, []byte("c2VjcmV0LXNlZWQtbWF0ZXJpYWw=\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(path)
	if err == nil || strings.Contains(err.Error(), "c2VjcmV0") {
		t.Fatalf("error = %v", err)
	}
}

func TestLoad_RefusesLoosePermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub-identity.key")
	if _, err := LoadOrCreate(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("Load = %v, want permission error", err)
	}
}

func TestLoad_RefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.key")
	if _, err := LoadOrCreate(real); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.key")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(link); err == nil {
		t.Fatal("Load followed a symlink")
	}
}

func TestLoadOrCreate_ConcurrentCallersAgree(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub-identity.key")
	const n = 16
	keys := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			k, err := LoadOrCreate(path)
			errs[i] = err
			if err == nil {
				keys[i] = k.PublicKeyB64()
			}
		}()
	}
	close(start)
	wg.Wait()
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("caller %d: %v", i, errs[i])
		}
		if keys[i] != keys[0] {
			t.Fatalf("caller %d got a different key", i)
		}
	}
	final, err := Load(path)
	if err != nil || final.PublicKeyB64() != keys[0] {
		t.Fatalf("saved key differs from the one callers got: %v", err)
	}
}

func TestSignRegister_VerifiesOverExactMessage(t *testing.T) {
	k, err := LoadOrCreate(filepath.Join(t.TempDir(), "hub-identity.key"))
	if err != nil {
		t.Fatal(err)
	}
	challenge := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0xAB}, 32))
	sigB64, err := k.SignRegister("agent-1", challenge)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := base64.StdEncoding.DecodeString(k.PublicKeyB64())
	msg := "agent-hub-register-v1\nagent-1\n" + k.PublicKeyB64() + "\n" + challenge
	if string(RegisterMessage("agent-1", k.PublicKeyB64(), challenge)) != msg {
		t.Fatal("RegisterMessage does not match the wire format")
	}
	if !ed25519.Verify(pub, []byte(msg), sig) {
		t.Fatal("signature does not verify over the documented message")
	}
	if ed25519.Verify(pub, []byte("agent-hub-register-v1\nagent-2\n"+k.PublicKeyB64()+"\n"+challenge), sig) {
		t.Fatal("signature verifies for another name")
	}
}

func TestSignRegister_RejectsBadChallenges(t *testing.T) {
	k, err := LoadOrCreate(filepath.Join(t.TempDir(), "hub-identity.key"))
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]string{
		"empty":      "",
		"not base64": "***",
		"too short":  base64.StdEncoding.EncodeToString(make([]byte, MinChallengeBytes-1)),
		"too long":   base64.StdEncoding.EncodeToString(make([]byte, MaxChallengeBytes+1)),
		// 16 zero bytes with a padding bit set: lenient decoding accepts it,
		// but it is not the canonical encoding.
		"non-canonical": "AAAAAAAAAAAAAAAAAAAAAB==",
		"unpadded":      strings.TrimRight(base64.StdEncoding.EncodeToString(make([]byte, MinChallengeBytes)), "="),
	} {
		if _, err := k.SignRegister("a", c); err == nil {
			t.Errorf("%s: challenge accepted", name)
		}
	}
	for _, n := range []int{MinChallengeBytes, MaxChallengeBytes} {
		if _, err := k.SignRegister("a", base64.StdEncoding.EncodeToString(make([]byte, n))); err != nil {
			t.Errorf("%d-byte challenge refused: %v", n, err)
		}
	}
}

// TestGoldenVector pins the key derivation and register signature to fixed
// bytes (Ed25519 is deterministic). agent-hub asserts the same vector, so the
// two sides cannot drift apart on the wire format.
func TestGoldenVector(t *testing.T) {
	seed := make([]byte, ed25519.SeedSize)
	challenge := make([]byte, 32)
	for i := range seed {
		seed[i] = byte(i + 1)  // 0x01..0x20
		challenge[i] = byte(i) // 0x00..0x1f
	}
	const (
		wantPub       = "ebVWLo/mVPlAeLES6KmLp5AfhTrmlb7X4OORC60ElmQ="
		wantChallenge = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="
		wantSig       = "6XCV6Zg941zRTeaaixxHZkXI4oOysHUaNXaNPUFja1r+s7QR1jJQNOo7jnC8Jh01sN4tD9O3ea5LzwnRlmxOBQ=="
	)
	k := newKey(seed, "")
	if got := k.PublicKeyB64(); got != wantPub {
		t.Errorf("PublicKeyB64 = %q, want %q", got, wantPub)
	}
	challengeB64 := base64.StdEncoding.EncodeToString(challenge)
	if challengeB64 != wantChallenge {
		t.Fatalf("challenge = %q, want %q", challengeB64, wantChallenge)
	}
	sig, err := k.SignRegister("golden-agent", challengeB64)
	if err != nil {
		t.Fatal(err)
	}
	if sig != wantSig {
		t.Errorf("SignRegister = %q, want %q", sig, wantSig)
	}
}

func TestLoadOrCreate_FallsBackWithoutHardLinks(t *testing.T) {
	for _, linkErr := range []error{syscall.EPERM, syscall.ENOTSUP, syscall.EXDEV, syscall.EMLINK} {
		t.Run(linkErr.Error(), func(t *testing.T) {
			prev := linkFile
			t.Cleanup(func() { linkFile = prev })
			linkFile = func(oldname, newname string) error {
				return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: linkErr}
			}
			dir := t.TempDir()
			path := filepath.Join(dir, "hub-identity.key")
			k1, err := LoadOrCreate(path)
			if err != nil {
				t.Fatalf("LoadOrCreate: %v", err)
			}
			fi, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if perm := fi.Mode().Perm(); perm != 0o600 {
				t.Errorf("mode = %04o, want 0600", perm)
			}
			k2, err := Load(path)
			if err != nil || k2.PublicKeyB64() != k1.PublicKeyB64() {
				t.Fatalf("reload = (%v, %v), want the created key", k2, err)
			}
			// The temp file is cleaned up.
			entries, _ := os.ReadDir(dir)
			if len(entries) != 1 {
				t.Errorf("dir holds %d entries, want only the key", len(entries))
			}
		})
	}
}

func TestLoadOrCreate_FallbackLosesRaceToExistingKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub-identity.key")
	winner, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	// Another caller created the key before our exclusive create (the
	// no-hard-links path): the create must fail with fs.ErrExist, which
	// LoadOrCreate answers by loading the winner's key.
	if err := createExclusive(path, make([]byte, ed25519.SeedSize)); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("createExclusive over an existing key = %v, want fs.ErrExist", err)
	}
	k, err := LoadOrCreate(path)
	if err != nil || k.PublicKeyB64() != winner.PublicKeyB64() {
		t.Fatalf("LoadOrCreate = (%v, %v), want the existing key", k, err)
	}
}

func TestLoadOrCreate_RealLinkErrorNotMasked(t *testing.T) {
	prev := linkFile
	t.Cleanup(func() { linkFile = prev })
	linkFile = func(string, string) error { return syscall.EIO }
	path := filepath.Join(t.TempDir(), "hub-identity.key")
	if _, err := LoadOrCreate(path); err == nil || !errors.Is(err, syscall.EIO) {
		t.Fatalf("LoadOrCreate = %v, want the EIO link error", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("key file created despite a real link error: %v", err)
	}
}

func TestKeyFormattingHidesPrivateKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub-identity.key")
	k, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	seedB64 := strings.TrimSpace(string(raw))
	var logs bytes.Buffer
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("x", "key", k)
	for _, s := range []string{fmt.Sprint(k), fmt.Sprintf("%v %+v %#v %s", k, k, k, k), logs.String()} {
		if strings.Contains(s, seedB64) || strings.Contains(s, "priv") {
			t.Errorf("formatted key leaks private material: %s", s)
		}
		if !strings.Contains(s, k.PublicKeyB64()) {
			t.Errorf("formatted key should show the public key: %s", s)
		}
	}
}
