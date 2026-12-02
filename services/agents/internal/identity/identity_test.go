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
