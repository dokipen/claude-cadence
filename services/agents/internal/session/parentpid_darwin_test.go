//go:build darwin

package session

import (
	"os"
	"testing"
)

func TestParsePSParentOutput(t *testing.T) {
	ppid, id, err := parsePSParentOutput("  412 Ss   Mon Jan  2 15:04:05 2006\n")
	if err != nil || ppid != 412 || id.StartToken != "1136214245" || id.Zombie {
		t.Errorf("got %d %+v %v", ppid, id, err)
	}
	if _, id, err := parsePSParentOutput("9 Z Mon Jan  2 15:04:05 2006"); err != nil || !id.Zombie {
		t.Errorf("zombie: %+v %v", id, err)
	}
	for _, bad := range []string{"", "412", "x Ss Mon Jan  2 15:04:05 2006", "412 Ss garbage"} {
		if _, _, err := parsePSParentOutput(bad); err == nil {
			t.Errorf("parsePSParentOutput(%q) accepted", bad)
		}
	}
}

func TestReadProcParent_Self(t *testing.T) {
	ppid, id, err := readProcParent(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	self, err := readProcIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if ppid != os.Getppid() || id != self {
		t.Errorf("readProcParent(self) = %d %+v, want ppid %d identity %+v", ppid, id, os.Getppid(), self)
	}
}
