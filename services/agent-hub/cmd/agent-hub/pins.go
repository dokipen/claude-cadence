package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"text/tabwriter"

	"github.com/dokipen/claude-cadence/services/agent-hub/internal/config"
	"github.com/dokipen/claude-cadence/services/agent-hub/internal/identity"
)

const pinsUsage = `usage: agent-hub pins [--config PATH | --pin-file PATH] <command>

Manage agent identity pins (agent name -> ed25519 public key).

Commands:
  list                    list pinned agent names, keys and pin times
  release NAME            remove NAME's pin; its next registration pins anew
  pin NAME PUBKEY_B64     pin NAME to PUBKEY_B64 (base64 32-byte ed25519 key),
                          replacing any existing pin

The pin file is agent_identity.pin_file from --config (or AGENT_HUB_CONFIG),
or the path given with --pin-file. A running hub sees changes immediately.
Run as the hub's service user so the file keeps its owner and mode.
`

// runPins implements "agent-hub pins ..." and returns the process exit code.
func runPins(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("pins", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, pinsUsage) }
	configPath := fs.String("config", "", "path to agent-hub config file")
	pinFile := fs.String("pin-file", "", "path to the agent identity pin file")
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

	store, err := identity.NewFileStore(path)
	if err != nil {
		fmt.Fprintf(stderr, "agent-hub pins: %v\n", err)
		return 1
	}

	switch cmd {
	case "list":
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
		err = store.Set(name, key)
		if err == nil {
			fmt.Fprintf(stdout, "pinned %s to %s\n", name, identity.Fingerprint(key))
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "agent-hub pins %s: %v\n", cmd, err)
		return 1
	}
	return 0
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
