package pty

import (
	"os"
	"time"
)

// SetRepaintGapForTest overrides the gap between the repaint's two Setsize
// calls and returns a func that restores it.
func SetRepaintGapForTest(d time.Duration) func() {
	old := repaintGap
	repaintGap = d
	return func() { repaintGap = old }
}

// SetRepaintResizeWaitForTest overrides how long the repaint waits for the
// client's initial resize. Returns a restore func.
func SetRepaintResizeWaitForTest(d time.Duration) func() {
	old := repaintResizeWait
	repaintResizeWait = d
	return func() { repaintResizeWait = old }
}

// DisplaceHolderClientForTest connects to the holder at socket and hangs up.
// The connection displaces agentd's, which then redials.
func DisplaceHolderClientForTest(socket string) error {
	hc, err := dialHolder(socket)
	if err != nil {
		return err
	}
	hc.close()
	return nil
}

// HolderCommandForTest is the holder argv for tests: this test binary, whose
// TestMain dispatches HolderArg to HolderMain.
func HolderCommandForTest() []string {
	exe, err := os.Executable()
	if err != nil {
		panic(err)
	}
	return []string{exe, HolderArg}
}
