package pty_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	internalpty "github.com/dokipen/claude-cadence/services/agents/internal/pty"
)

// TestServeTerminal_AfterHolderReconnect verifies the terminal relay works on
// a session reattached by a new manager (an agentd restart): input reaches the
// child, output reaches the client, and the TUI repaint after the client's
// resize runs on the handed-over master fd.
func TestServeTerminal_AfterHolderReconnect(t *testing.T) {
	t.Cleanup(internalpty.SetRepaintGapForTest(300 * time.Millisecond))
	dir, err := os.MkdirTemp("", "ph")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	cfg := internalpty.PTYConfig{HolderDir: dir, HolderCommand: internalpty.HolderCommandForTest()}

	m1 := internalpty.NewPTYManager(cfg)
	// Same shape as the in-process repaint tests: the trap prints the size on
	// every SIGWINCH. Nothing reads stdin, so typed input comes back only
	// through the tty's echo, which proves it reached the PTY.
	script := `trap 'printf "[%s]" "$(stty size)"' WINCH; echo TRAP_READY; while true; do sleep 0.01; done`
	if err := m1.Create("st1", t.TempDir(), []string{"sh", "-c", script}, nil, 80, 24); err != nil {
		t.Fatalf("Create: %v", err)
	}
	// Wait until bash has installed the WINCH trap.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if b, _ := m1.ReadBuffer("st1"); strings.Contains(string(b), "TRAP_READY") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for TRAP_READY")
		}
		time.Sleep(10 * time.Millisecond)
	}
	pid, _ := m1.PID("st1")
	socket, holderPID := m1.HolderInfo("st1")
	m1.Detach()

	m2 := internalpty.NewPTYManager(cfg)
	if err := m2.Reconnect("st1", socket, pid, holderPID); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	t.Cleanup(func() { _ = m2.Destroy("st1") })

	conn, ctx := startRepaintTestServer(t, m2, "st1", true)
	if err := conn.Write(ctx, websocket.MessageBinary, []byte(`1{"columns":100,"rows":30}`)); err != nil {
		t.Fatalf("resize write: %v", err)
	}
	// Client size, then the repaint bump and restore, in order.
	readUntil(t, conn, ctx, "[30 101][30 100]")

	if err := conn.Write(ctx, websocket.MessageBinary, []byte("0typed-after-restart\r")); err != nil {
		t.Fatalf("input write: %v", err)
	}
	readUntil(t, conn, ctx, "typed-after-restart")
}

// TestServeTerminal_RepaintsAfterHolderRedial checks that an attached client
// is not left with a stale screen when agentd loses and redials its holder
// connection: the program is made to repaint (bump and restore) once the
// link is back.
func TestServeTerminal_RepaintsAfterHolderRedial(t *testing.T) {
	t.Cleanup(internalpty.SetRepaintGapForTest(300 * time.Millisecond))
	dir, err := os.MkdirTemp("", "ph")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	m := internalpty.NewPTYManager(internalpty.PTYConfig{HolderDir: dir, HolderCommand: internalpty.HolderCommandForTest()})
	script := `trap 'printf "[%s]" "$(stty size)"' WINCH; echo TRAP_READY; while true; do sleep 0.01; done`
	if err := m.Create("rd1", t.TempDir(), []string{"sh", "-c", script}, nil, 80, 24); err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { _ = m.Destroy("rd1") })
	deadline := time.Now().Add(10 * time.Second)
	for {
		if b, _ := m.ReadBuffer("rd1"); strings.Contains(string(b), "TRAP_READY") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for TRAP_READY")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// A shell-type client: no repaint on attach, so any bump seen later
	// comes from the redial.
	conn, ctx := startRepaintTestServer(t, m, "rd1", false)
	if err := conn.Write(ctx, websocket.MessageBinary, []byte(`1{"columns":100,"rows":30}`)); err != nil {
		t.Fatalf("resize write: %v", err)
	}
	readUntil(t, conn, ctx, "[30 100]")

	socket, _ := m.HolderInfo("rd1")
	if err := internalpty.DisplaceHolderClientForTest(socket); err != nil {
		t.Fatalf("displace: %v", err)
	}
	readUntil(t, conn, ctx, "[30 101][30 100]")
}

func readUntil(t *testing.T, conn *websocket.Conn, ctx context.Context, want string) {
	t.Helper()
	var got strings.Builder
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for %q: %v; got %q", want, err, got.String())
		}
		if len(data) > 1 && data[0] == '0' {
			got.Write(data[1:])
		}
		if strings.Contains(got.String(), want) {
			return
		}
	}
}
