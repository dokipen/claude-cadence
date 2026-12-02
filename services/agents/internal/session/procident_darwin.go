//go:build darwin

package session

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// psTimeout bounds a single ps(1) invocation so a wedged ps cannot stall the
// cleaner or API paths that judge session liveness.
const psTimeout = 2 * time.Second

// psLstartLayout is the C-locale lstart format, e.g. "Mon Jan  2 15:04:05 2006".
const psLstartLayout = "Mon Jan _2 15:04:05 2006"

// readProcIdentity uses ps(1) to read the process state and start time. ps
// runs with LC_ALL=C and TZ=UTC so the lstart text is locale- and
// timezone-independent; it is then normalised to Unix-epoch seconds.
func readProcIdentity(pid int) (ProcIdentity, error) {
	ctx, cancel := context.WithTimeout(context.Background(), psTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/ps", "-o", "stat=,lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = []string{"LC_ALL=C", "TZ=UTC"}
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return ProcIdentity{}, fmt.Errorf("ps timed out after %s: %w", psTimeout, ctx.Err())
	}
	if err != nil {
		return ProcIdentity{}, err
	}
	return parsePSOutput(string(out))
}

// readBootID returns kern.bootsessionuuid, a UUID fixed for each boot. It
// falls back to kern.boottime seconds, which is derived from the wall clock
// and can shift when the clock is stepped, so it is only used when the UUID
// is unavailable.
func readBootID() (string, error) {
	if id, err := syscall.Sysctl("kern.bootsessionuuid"); err == nil {
		if id = strings.TrimSpace(id); id != "" {
			return id, nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), psTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/sbin/sysctl", "-n", "kern.boottime")
	cmd.Env = []string{"LC_ALL=C"}
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "", fmt.Errorf("sysctl timed out after %s: %w", psTimeout, ctx.Err())
	}
	if err != nil {
		return "", err
	}
	return parseBootTime(string(out))
}

// parseBootTime extracts the seconds from `sysctl -n kern.boottime` output,
// e.g. "{ sec = 1785157983, usec = 636013 } Mon Jul 27 09:13:03 2026", and
// returns them as "boottime:<sec>".
func parseBootTime(out string) (string, error) {
	_, rest, ok := strings.Cut(out, "sec = ")
	if !ok {
		return "", fmt.Errorf("unexpected kern.boottime %q", strings.TrimSpace(out))
	}
	sec, _, _ := strings.Cut(rest, ",")
	sec = strings.TrimSpace(sec)
	if !isNumericToken(sec) {
		return "", fmt.Errorf("unexpected kern.boottime %q", strings.TrimSpace(out))
	}
	return "boottime:" + sec, nil
}

// parsePSOutput parses `ps -o stat=,lstart=` output produced under LC_ALL=C
// and TZ=UTC, e.g. "Ss   Mon Jan  2 15:04:05 2006", into a ProcIdentity whose
// StartToken is the start time as decimal Unix-epoch seconds.
func parsePSOutput(out string) (ProcIdentity, error) {
	fields := strings.Fields(out)
	if len(fields) < 2 {
		return ProcIdentity{}, fmt.Errorf("unexpected ps output %q", strings.TrimSpace(out))
	}
	lstart := strings.Join(fields[1:], " ")
	t, err := time.ParseInLocation(psLstartLayout, lstart, time.UTC)
	if err != nil {
		return ProcIdentity{}, fmt.Errorf("unexpected ps lstart %q: %w", lstart, err)
	}
	return ProcIdentity{
		StartToken: strconv.FormatInt(t.Unix(), 10),
		Zombie:     strings.HasPrefix(fields[0], "Z"),
	}, nil
}
