package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"text/tabwriter"

	"github.com/dokipen/claude-cadence/services/agent-hub/internal/config"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/identity"
)

const pinsUsage = `usage: agent-hub pins [--config PATH | --pin-file PATH] [--force] <command>

Manage agent identity pins (agent name -> ed25519 public key).

Commands:
  list                    list pinned agent names, keys and pin times
                          (read-only: creates nothing)
  release NAME            remove NAME's pin; its next registration pins anew
  pin NAME PUBKEY_B64     pin NAME to PUBKEY_B64 (base64 32-byte ed25519 key),
                          replacing any existing pin

The pin file is agent_identity.pin_file from --config (or AGENT_HUB_CONFIG),
or the path given with --pin-file. A running hub sees changes immediately.

Run release and pin as the hub's service user (for example
"sudo -u agent-hub agent-hub pins ..."), so the file keeps the owner and mode
the hub can read and write. They refuse to run as any other user unless
--force is given. A write waits up to 5s for the pin file lock.
`

// Seams for the ownership check, replaced in tests.
var (
	currentEUID = os.Geteuid
	pathOwner   = statOwner
)

// runPins implements "agent-hub pins ..." and returns the process exit code.
func runPins(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("pins", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, pinsUsage) }
	configPath := fs.String("config", "", "path to agent-hub config file")
	pinFile := fs.String("pin-file", "", "path to the agent identity pin file")
	force := fs.Bool("force", false, "modify the pin file even when not running as its owner")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	path, err := resolvePinFile(*configPath, *pinFile)
	if err != nil {
		fmt.Fprintf(stderr, "agent-hub pins: %v\n", err)
		return 1
	}

	rest := fs.Args()
	if len(rest) == 0 {
		fs.Usage()
		return 2
	}
	cmd, cmdArgs := rest[0], rest[1:]
	want := map[string]int{"list": 0, "release": 1, "pin": 2}
	n, ok := want[cmd]
	if !ok {
		fmt.Fprintf(stderr, "agent-hub pins: unknown command %q\n", cmd)
		fs.Usage()
		return 2
	}
	if len(cmdArgs) != n {
		fmt.Fprintf(stderr, "agent-hub pins %s: expected %d argument(s), got %d\n", cmd, n, len(cmdArgs))
		fs.Usage()
		return 2
	}

	if cmd != "list" && !*force {
		if err := checkPinFileOwner(path); err != nil {
			fmt.Fprintf(stderr, "agent-hub pins %s: %v\n", cmd, err)
			return 1
		}
	}

	// NewFileStore only reads: it creates neither the file, its directory
	// nor the lock file. Only release and pin write.
	store, err := identity.NewFileStore(path)
	if err != nil {
		fmt.Fprintf(stderr, "agent-hub pins: %v\n", err)
		return 1
	}

	switch cmd {
	case "list":
		if _, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) {
			fmt.Fprintf(stderr, "agent-hub pins: note: pin file does not exist: %s\n", path)
		}
		err = pinsList(store, stdout)
	case "release":
		err = store.Release(cmdArgs[0])
		if errors.Is(err, identity.ErrNotPinned) {
			err = fmt.Errorf("agent %q is not pinned", cmdArgs[0])
		}
		if err == nil {
			fmt.Fprintf(stdout, "released %s; its next registration with an identity pins that key\n", cmdArgs[0])
		}
	case "pin":
		name, key := cmdArgs[0], cmdArgs[1]
		var oldKey string
		var replaced bool
		oldKey, replaced, err = store.Replace(name, key)
		if err == nil {
			if replaced && oldKey != key {
				fmt.Fprintf(stderr, "agent-hub pins: replacing %s's key: old %s, new %s\n",
					name, identity.Fingerprint(oldKey), identity.Fingerprint(key))
			}
			fmt.Fprintf(stdout, "pinned %s to %s\n", name, identity.Fingerprint(key))
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "agent-hub pins %s: %v\n", cmd, err)
		return 1
	}
	return 0
}

// checkPinFileOwner refuses when the effective uid differs from the owner of
// the pin file or, if it does not exist yet, of its nearest existing
// ancestor directory. Writing as another user (typically root) would leave a
// file or lock file the hub's service user cannot use.
//
// It compares the euid against the file's current owner, so it guards against
// creating or rewriting files as the wrong user, but it cannot detect a file
// that is already owned by the wrong user: running as that same wrong user
// passes the check.
func checkPinFileOwner(path string) error {
	p := path
	for {
		owner, err := pathOwner(p)
		if err == nil {
			euid := currentEUID()
			if uint32(euid) != owner {
				return fmt.Errorf("%s is owned by uid %d but this runs as uid %d; run as the hub service user "+
					"(for example: sudo -u agent-hub agent-hub pins ...), or pass --force", p, owner, euid)
			}
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("check owner of %s: %w", p, err)
		}
		parent := filepath.Dir(p)
		if parent == p {
			return nil
		}
		p = parent
	}
}

// statOwner returns the uid that owns path.
func statOwner(path string) (uint32, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("cannot read owner of %s", path)
	}
	return st.Uid, nil
}

// resolvePinFile returns the pin file path from --pin-file, or from the
// config named by --config / AGENT_HUB_CONFIG.
func resolvePinFile(configPath, pinFile string) (string, error) {
	if configPath != "" && pinFile != "" {
		return "", errors.New("use either --config or --pin-file, not both")
	}
	if pinFile != "" {
		return pinFile, nil
	}
	if configPath == "" {
		configPath = os.Getenv("AGENT_HUB_CONFIG")
	}
	if configPath == "" {
		return "", errors.New("no pin file: use --pin-file, --config, or AGENT_HUB_CONFIG")
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return "", err
	}
	if cfg.AgentIdentity.PinFile == "" {
		return "", fmt.Errorf("agent_identity.pin_file is not set in %s (pins are in memory only)", configPath)
	}
	return cfg.AgentIdentity.PinFile, nil
}

func pinsList(store *identity.Store, stdout io.Writer) error {
	entries, err := store.List()
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		fmt.Fprintln(stdout, "no pins")
		return nil
	}
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tPUBLIC_KEY\tPINNED_AT")
	for _, e := range entries {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", e.Name, e.PublicKey, e.PinnedAt)
	}
	return tw.Flush()
}
