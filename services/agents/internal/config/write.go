package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// BackupSuffix is appended to the config path to name the single backup kept
// by Write and Revert.
const BackupSuffix = ".bak"

// ErrNoBackup is returned by Revert when there is no backup to restore.
var ErrNoBackup = errors.New("no config backup to restore")

// ValidationError reports a submitted config that was rejected. Nothing was
// written. Its message names fields and may echo the submitter's own non-secret
// values (e.g. an invalid auth.mode); it never contains a stored or merged
// secret. Do not add secret fields to validation messages.
type ValidationError struct{ msg string }

func (e *ValidationError) Error() string { return e.msg }

func invalid(format string, args ...any) error {
	return &ValidationError{msg: fmt.Sprintf(format, args...)}
}

// WriteResult describes a successful Write or Revert.
type WriteResult struct {
	// Config is the validated config now on disk (defaults applied).
	Config *Config
	// BackupCreated is true when the previous config was saved to the backup.
	BackupCreated bool
}

// Write validates doc, a config document in the shape of Config.Redacted (a
// JSON object, or any YAML, keyed by the yaml tags), and atomically replaces
// the config file at path with it, keeping the previous file as
// path+BackupSuffix.
//
// Secret values redacted to RedactedPlaceholder are resolved against the raw
// config currently on disk, so a config read back from the redacted report
// can be edited and saved without re-entering secrets. A placeholder that
// cannot be resolved is rejected; the placeholder is never written.
//
// Any rejection returns a *ValidationError and leaves the file untouched.
// Callers must serialize Write and Revert for the same path.
func Write(path string, doc []byte) (*WriteResult, error) {
	path, err := resolvePath(path)
	if err != nil {
		return nil, err
	}

	var in Config
	if err := decode(doc, &in, true, true); err != nil {
		return nil, invalid("%v", err)
	}

	// The stored config only supplies secret values; it does not need to be
	// valid, and may be missing entirely.
	var stored *Config
	if raw, err := os.ReadFile(path); err == nil {
		var c Config
		if decode(raw, &c, false, false) == nil {
			stored = &c
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("reading current config: %w", err)
	}

	if err := MergeSecrets(&in, stored); err != nil {
		return nil, err
	}

	out, err := yaml.Marshal(&in)
	if err != nil {
		return nil, fmt.Errorf("encoding config: %w", err)
	}
	if bytes.Contains(out, []byte(RedactedPlaceholder)) {
		return nil, invalid("config contains an unresolved %s placeholder", RedactedPlaceholder)
	}

	cfg, err := ParseStrict(out)
	if err != nil {
		return nil, invalid("%v", err)
	}

	backup, err := replaceWithBackup(path, out)
	if err != nil {
		return nil, err
	}
	return &WriteResult{Config: cfg, BackupCreated: backup}, nil
}

// Revert restores the backup written by the last Write or Revert. The backup
// is validated first (with the same rules agentd applies at startup); the
// config it replaces becomes the new backup, so a revert can itself be
// undone. The backup's bytes are restored verbatim. Callers must serialize
// Write and Revert for the same path.
func Revert(path string) (*WriteResult, error) {
	path, err := resolvePath(path)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path + BackupSuffix)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoBackup
	}
	if err != nil {
		return nil, fmt.Errorf("reading config backup: %w", err)
	}
	cfg, err := parse(data, true)
	if err != nil {
		return nil, invalid("backup is not a valid config: %v", err)
	}
	backup, err := replaceWithBackup(path, data)
	if err != nil {
		return nil, err
	}
	return &WriteResult{Config: cfg, BackupCreated: backup}, nil
}

// resolvePath follows symlinks so a symlinked config is written through to its
// target rather than replaced by a regular file. A missing file is allowed.
func resolvePath(path string) (string, error) {
	if path == "" {
		return "", errors.New("config path not set")
	}
	real, err := filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) {
		return path, nil
	}
	if err != nil {
		return "", fmt.Errorf("resolving config path: %w", err)
	}
	return real, nil
}

// MergeSecrets resolves RedactedPlaceholder values in in against stored, the
// raw config on disk (nil if none). Dedicated secret fields equal to the
// placeholder take the stored value. Free-form fields that Redacted scrubs
// (profile command/repo/description, vault.address, hub.url) keep the stored
// value when they equal its redacted form. Any placeholder left unresolved
// is rejected with a *ValidationError naming the field, never its value.
func MergeSecrets(in, stored *Config) error {
	var (
		sAuth  AuthConfig
		sVault VaultConfig
		sHub   HubConfig
		sProf  map[string]Profile
	)
	if stored != nil {
		sAuth = stored.Auth
		if stored.Vault != nil {
			sVault = *stored.Vault
		}
		if stored.Hub != nil {
			sHub = *stored.Hub
		}
		sProf = stored.Profiles
	}

	if err := mergeSecret(&in.Auth.Token, sAuth.Token, "auth.token"); err != nil {
		return err
	}
	if v := in.Vault; v != nil {
		if err := mergeScrubbed(&v.Address, sVault.Address, "vault.address"); err != nil {
			return err
		}
		for _, f := range []struct {
			dst  *string
			src  string
			name string
		}{
			{&v.Token, sVault.Token, "vault.token"},
			{&v.RoleID, sVault.RoleID, "vault.role_id"},
			{&v.SecretID, sVault.SecretID, "vault.secret_id"},
		} {
			if err := mergeSecret(f.dst, f.src, f.name); err != nil {
				return err
			}
		}
	}
	if h := in.Hub; h != nil {
		if err := mergeScrubbed(&h.URL, sHub.URL, "hub.url"); err != nil {
			return err
		}
		if err := mergeSecret(&h.Token, sHub.Token, "hub.token"); err != nil {
			return err
		}
		if err := mergeScrubbed(&h.APIURL, sHub.APIURL, "hub.api_url"); err != nil {
			return err
		}
	}
	if err := checkDestinations(in, stored); err != nil {
		return err
	}
	for name, p := range in.Profiles {
		sp := sProf[name]
		prefix := fmt.Sprintf("profiles.%s.", name)
		// inherit_env lets sessions see agentd's own credentials (#759), so
		// like the credential destinations it is changed only on the host.
		if !slices.Equal(p.InheritEnv, sp.InheritEnv) {
			return invalid("%sinherit_env cannot be changed remotely; edit the config on the agentd host", prefix)
		}
		if err := mergeSecret(&p.VaultSecret, sp.VaultSecret, prefix+"vault_secret"); err != nil {
			return err
		}
		if err := mergeScrubbed(&p.Command, sp.Command, prefix+"command"); err != nil {
			return err
		}
		if err := mergeScrubbed(&p.Repo, sp.Repo, prefix+"repo"); err != nil {
			return err
		}
		if err := mergeScrubbed(&p.Description, sp.Description, prefix+"description"); err != nil {
			return err
		}
		in.Profiles[name] = p
	}
	return nil
}

// checkDestinations refuses remote changes to where agentd sends credentials:
// hub.url, hub.api_url and vault.address (including adding or removing either
// section). hub.api_url is where session agents send HUB_API_TOKEN.
// Credentials may come from env vars agentd always consults (VAULT_TOKEN,
// *_env_var), which no submitted value can be checked against, so a new
// destination could receive them on restart. The credential env var names are
// fixed too (see CredentialEnvVars). Changing the hub section would
// also cut off the connection these RPCs arrive on. Make such changes locally.
func checkDestinations(in, stored *Config) error {
	var storedHub, inHub, storedHubAPI, inHubAPI, storedVault, inVault string
	var storedHasHub, inHasHub, storedHasVault, inHasVault bool
	if stored != nil && stored.Hub != nil {
		storedHub, storedHubAPI, storedHasHub = stored.Hub.URL, stored.Hub.APIURL, true
	}
	if in.Hub != nil {
		inHub, inHubAPI, inHasHub = in.Hub.URL, in.Hub.APIURL, true
	}
	if stored != nil && stored.Vault != nil {
		storedVault, storedHasVault = stored.Vault.Address, true
	}
	if in.Vault != nil {
		inVault, inHasVault = in.Vault.Address, true
	}
	if storedHasHub != inHasHub || storedHub != inHub || storedHubAPI != inHubAPI {
		return invalid("hub: the hub section, hub.api_url and hub.url cannot be changed remotely; edit the config on the agentd host")
	}
	// The identity key proves this agent's name to the hub (#798): pointing
	// it at another key file (say, another agentd's on this host) would let a
	// remote writer change which name this agentd can claim.
	if inHasHub && stored != nil && in.HubIdentityFile() != stored.HubIdentityFile() {
		return invalid("hub.identity_file: the hub identity key path (hub.identity_file, or session.dir when it is unset) cannot be changed remotely; edit the config on the agentd host")
	}
	if storedHasVault != inHasVault || storedVault != inVault {
		return invalid("vault: the vault section and vault.address cannot be changed remotely; edit the config on the agentd host")
	}
	// The *_env_var names are the variables agentd strips from session env
	// (#759): renaming one remotely would let sessions inherit the old one.
	storedCred := (&Config{}).CredentialEnvVars()
	if stored != nil {
		storedCred = stored.CredentialEnvVars()
	}
	if !slices.Equal(storedCred, in.CredentialEnvVars()) {
		return invalid("auth.token_env_var, hub.token_env_var, vault.token_env_var and vault.secret_id_env_var cannot be changed remotely; edit the config on the agentd host")
	}
	return nil
}

// mergeSecret replaces a whole-value placeholder with the stored secret.
func mergeSecret(dst *string, stored, field string) error {
	if !strings.Contains(*dst, RedactedPlaceholder) {
		return nil
	}
	if *dst != RedactedPlaceholder || stored == "" {
		return invalid("%s: %s placeholder has no stored value to preserve; enter the value", field, RedactedPlaceholder)
	}
	*dst = stored
	return nil
}

// mergeScrubbed keeps the stored raw value of a free-form field when the
// submitted value is exactly the stored value's redacted form (unchanged).
func mergeScrubbed(dst *string, stored, field string) error {
	if !strings.Contains(*dst, RedactedPlaceholder) {
		return nil
	}
	if stored == "" || scrubString(stored) != *dst {
		return invalid("%s: edited value contains a %s placeholder; enter the full value", field, RedactedPlaceholder)
	}
	*dst = stored
	return nil
}

// replaceWithBackup atomically replaces path with data. The current file, if
// any, is first saved to path+BackupSuffix (also atomically). The new config
// keeps the current config's permission bits (0600 for a new config); the
// backup is limited to the owner bits since it holds old secrets. Files are fsynced
// before rename, and the directory is fsynced after.
//
// Only one backup generation is kept. If the final rename fails after the
// backup was rotated, the backup holds the (unchanged) current config and the
// older backup is lost; the live config is never left partially written.
func replaceWithBackup(path string, data []byte) (backupCreated bool, err error) {
	dir := filepath.Dir(path)

	mode := os.FileMode(0o600)
	if fi, statErr := os.Stat(path); statErr == nil {
		mode = fi.Mode().Perm()
	}

	tmp, err := writeTemp(dir, data, mode)
	if err != nil {
		return false, err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()

	current, err := os.ReadFile(path)
	switch {
	case err == nil:
		bakTmp, werr := writeTemp(dir, current, mode&0o700)
		if werr != nil {
			return false, werr
		}
		if rerr := os.Rename(bakTmp, path+BackupSuffix); rerr != nil {
			_ = os.Remove(bakTmp)
			return false, fmt.Errorf("saving config backup: %w", rerr)
		}
		backupCreated = true
	case errors.Is(err, fs.ErrNotExist):
		err = nil
	default:
		return false, fmt.Errorf("reading current config: %w", err)
	}

	if err = os.Rename(tmp, path); err != nil {
		return backupCreated, fmt.Errorf("replacing config: %w", err)
	}
	syncDir(dir)
	return backupCreated, nil
}

// writeTemp writes data to a new temp file in dir with the given permission
// bits and fsyncs it. The file is created 0600 (os.CreateTemp) and only then
// chmodded, so it is never more open than mode while being written.
func writeTemp(dir string, data []byte, mode os.FileMode) (string, error) {
	f, err := os.CreateTemp(dir, ".agentd-config-*.tmp")
	if err != nil {
		return "", fmt.Errorf("creating temp config: %w", err)
	}
	name := f.Name()
	fail := func(err error) (string, error) {
		_ = f.Close()
		_ = os.Remove(name)
		return "", fmt.Errorf("writing temp config: %w", err)
	}
	if err := f.Chmod(mode); err != nil {
		return fail(err)
	}
	if _, err := f.Write(data); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", fmt.Errorf("writing temp config: %w", err)
	}
	return name, nil
}

// syncDir fsyncs a directory so renames within it are durable. Best effort:
// not every platform supports syncing a directory handle.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}
