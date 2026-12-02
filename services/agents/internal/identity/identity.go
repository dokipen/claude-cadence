// Package identity holds agentd's hub identity key: a persisted Ed25519 key
// that agentd proves possession of when it registers with agent-hub, so the
// hub can bind (pin) the agent name to it (#798). The private key never
// leaves this package: it is not logged, printed or marshaled.
package identity

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// SignContext prefixes every register proof, so a signature made for
// registration can never be valid for any other purpose.
const SignContext = "agent-hub-register-v1\n"

// Bounds on a decoded register challenge. The hub sends 32 random bytes;
// anything outside these bounds is refused before signing.
const (
	MinChallengeBytes = 16
	MaxChallengeBytes = 1024
)

// maxKeyFileBytes bounds the key file read: a valid file is 45 bytes.
const maxKeyFileBytes = 4096

// Key is a loaded hub identity key.
type Key struct {
	priv   ed25519.PrivateKey
	pubB64 string
	path   string
}

// Load reads the identity key at path. A missing file returns an error
// matching fs.ErrNotExist. A corrupt file, a non-regular file or a file
// readable by group or others is refused.
func Load(path string) (*Key, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("hub identity: open %s: %w", path, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("hub identity: stat %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("hub identity: %s is not a regular file", path)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return nil, fmt.Errorf("hub identity: %s has mode %04o; it holds a private key and must not be readable by group or others (chmod 600 %s)", path, perm, path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxKeyFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("hub identity: read %s: %w", path, err)
	}
	// The error never quotes the content: it is the private key.
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("hub identity: %s is corrupt (want one line of base64 holding a %d-byte Ed25519 seed); move it aside to generate a new key, then release the agent name's pin on the hub", path, ed25519.SeedSize)
	}
	return newKey(seed, path), nil
}

// LoadOrCreate loads the identity key at path, generating and saving a new
// one (mode 0600, parent dir 0700 if missing) when the file does not exist.
// Concurrent callers agree on one key: the file appears atomically with its
// content, and a caller that loses the race loads the winner's key.
func LoadOrCreate(path string) (*Key, error) {
	k, err := Load(path)
	if err == nil || !errors.Is(err, fs.ErrNotExist) {
		return k, err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("hub identity: create dir %s: %w", dir, err)
	}
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, fmt.Errorf("hub identity: generate key: %w", err)
	}
	// Write to a private temp file, then hard-link it into place: the link
	// fails if the file exists, and never exposes a partly written key.
	tmp, err := os.CreateTemp(dir, ".hub-identity-*.tmp") // mode 0600
	if err != nil {
		return nil, fmt.Errorf("hub identity: create %s: %w", path, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	_, werr := tmp.WriteString(base64.StdEncoding.EncodeToString(seed) + "\n")
	if werr == nil {
		werr = tmp.Sync()
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return nil, fmt.Errorf("hub identity: write %s: %w", tmpName, werr)
	}
	if err := linkFile(tmpName, path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return Load(path)
		}
		if !linkUnsupported(err) {
			return nil, fmt.Errorf("hub identity: save %s: %w", path, err)
		}
		// No hard links here (some network, FUSE and FAT filesystems):
		// create the file exclusively and write it in place instead.
		if err := createExclusive(path, seed); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return Load(path)
			}
			return nil, fmt.Errorf("hub identity: save %s: %w", path, err)
		}
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return newKey(seed, path), nil
}

// linkFile hard-links the finished temp key into place; a variable so tests
// can simulate a filesystem without hard links.
var linkFile = os.Link

// linkUnsupported reports whether a link error means the filesystem cannot
// hard-link, as opposed to a real failure.
func linkUnsupported(err error) bool {
	return errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.EXDEV) ||
		errors.Is(err, syscall.EMLINK) ||
		errors.Is(err, errors.ErrUnsupported)
}

// createExclusive writes seed to a new file at path (mode 0600), failing with
// fs.ErrExist if the file already exists. Unlike the link path, a crash
// mid-write can leave a short file, which Load then refuses as corrupt.
func createExclusive(path string, seed []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.WriteString(base64.StdEncoding.EncodeToString(seed) + "\n")
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(path)
		return werr
	}
	return nil
}

func newKey(seed []byte, path string) *Key {
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	return &Key{priv: priv, pubB64: base64.StdEncoding.EncodeToString(pub), path: path}
}

// PublicKeyB64 returns the public key as canonical standard base64 (padded,
// produced by the encoder, so it is the one encoding Strict decoding accepts),
// as sent to the hub.
func (k *Key) PublicKeyB64() string { return k.pubB64 }

// Path returns the key file path.
func (k *Key) Path() string { return k.path }

// String, GoString and LogValue show only the public key, so printing or
// logging a Key cannot leak the private key.
func (k *Key) String() string { return "hub identity " + k.pubB64 }

// GoString implements fmt.GoStringer; see String.
func (k *Key) GoString() string { return k.String() }

// LogValue implements slog.LogValuer; see String.
func (k *Key) LogValue() slog.Value { return slog.StringValue(k.pubB64) }

// RegisterMessage returns the bytes signed in a register proof: SignContext,
// then name, public key and challenge (the base64 strings exactly as sent on
// the wire), separated by newlines.
func RegisterMessage(name, publicKeyB64, challengeB64 string) []byte {
	return []byte(SignContext + name + "\n" + publicKeyB64 + "\n" + challengeB64)
}

// SignRegister checks that challengeB64 is a well-formed challenge and returns
// the base64 signature of RegisterMessage(name, k.PublicKeyB64(), challengeB64).
func (k *Key) SignRegister(name, challengeB64 string) (string, error) {
	// Strict: the challenge string is signed verbatim, so only its one
	// canonical encoding is accepted (no stray padding bits).
	c, err := base64.StdEncoding.Strict().DecodeString(challengeB64)
	if err != nil {
		return "", fmt.Errorf("hub identity: challenge is not valid base64")
	}
	if len(c) < MinChallengeBytes || len(c) > MaxChallengeBytes {
		return "", fmt.Errorf("hub identity: challenge is %d bytes, want %d to %d", len(c), MinChallengeBytes, MaxChallengeBytes)
	}
	sig := ed25519.Sign(k.priv, RegisterMessage(name, k.pubB64, challengeB64))
	return base64.StdEncoding.EncodeToString(sig), nil
}
