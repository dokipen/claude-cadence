package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"

	"github.com/dokipen/claude-cadence/services/agents/internal/config"
	"github.com/dokipen/claude-cadence/services/agents/internal/identity"
)

// identityCmd is the subcommand that prints this agentd's hub identity.
const identityCmd = "identity"

// errNoIdentityFile means the config sets neither hub.identity_file nor
// session.dir, so there is nowhere to keep an identity key.
var errNoIdentityFile = errors.New("no hub identity key: set hub.identity_file or session.dir in the config")

// runIdentity implements `agentd identity [--config PATH]`: it loads (or
// creates) the hub identity key from the config and prints its public key to
// stdout, for pinning or checking the agent name on the hub. The key file
// path goes to stderr. Returns the exit code.
func runIdentity(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("agentd "+identityCmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "path to config file (default: $AGENTD_CONFIG)")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "usage: agentd %s [--config PATH]\n\nPrints this agentd's hub identity public key, creating the key if it does not exist yet.\nRun it as the agentd service user: as root it only prints an existing key.\n", identityCmd)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fs.Usage()
		return 2
	}
	path := *configPath
	if path == "" {
		path = os.Getenv("AGENTD_CONFIG")
	}
	if path == "" {
		fmt.Fprintln(stderr, "config path required: use --config flag or AGENTD_CONFIG env var")
		return 1
	}
	cfg, err := config.Load(path)
	if err != nil {
		fmt.Fprintf(stderr, "failed to load config: %v\n", err)
		return 1
	}
	var key *identity.Key
	if geteuid() == 0 {
		key, err = loadHubIdentityAsRoot(cfg)
	} else {
		key, err = loadHubIdentity(cfg)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintln(stdout, key.PublicKeyB64())
	fmt.Fprintf(stderr, "identity file: %s\n", key.Path())
	return 0
}

// geteuid is os.Geteuid, a variable so tests can run `agentd identity` as root.
var geteuid = os.Geteuid

// loadHubIdentityAsRoot is `agentd identity` under euid 0: it prints an
// existing key but never creates one, since a key created by root is
// root-owned (mode 0600) and the agentd service could not read it.
func loadHubIdentityAsRoot(cfg *config.Config) (*identity.Key, error) {
	path := cfg.HubIdentityFile()
	if path == "" {
		return nil, errNoIdentityFile
	}
	key, err := identity.Load(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("refusing to create the hub identity key %s as root: the key would be root-owned and agentd could not read it. Run `agentd identity` as the agentd service user", path)
	}
	return key, err
}

// loadHubIdentity loads or creates the hub identity key the config points at.
// It returns errNoIdentityFile when the config has no place for one.
func loadHubIdentity(cfg *config.Config) (*identity.Key, error) {
	path := cfg.HubIdentityFile()
	if path == "" {
		return nil, errNoIdentityFile
	}
	return identity.LoadOrCreate(path)
}

// startupHubIdentity resolves the identity key for the hub client at startup.
// No configured location is allowed (with a warning) for compatibility; a key
// that cannot be loaded or created is an error, since starting without it
// would lock this agent out of a hub that pinned its name.
func startupHubIdentity(cfg *config.Config) (*identity.Key, error) {
	key, err := loadHubIdentity(cfg)
	if errors.Is(err, errNoIdentityFile) {
		slog.Warn("no hub identity key: the hub cannot bind this agent's name to a key, so any holder of the hub token can register as this agent. Set hub.identity_file or session.dir",
			"name", cfg.Hub.Name)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	slog.Info("hub identity loaded", "public_key", key.PublicKeyB64(), "identity_file", key.Path())
	return key, nil
}
