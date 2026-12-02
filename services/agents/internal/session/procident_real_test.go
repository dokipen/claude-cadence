//go:build linux || darwin

package session

import (
	"os"
	"testing"
)

func TestReadProcIdentity_Self(t *testing.T) {
	a, err := readProcIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := readProcIdentity(os.Getpid())
	if a.StartToken == "" || a.StartToken != b.StartToken || a.Zombie {
		t.Errorf("unstable/invalid identity: %+v %+v", a, b)
	}
}
