//go:build unix

package redact

import (
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// shortFlagsInput builds the TestShortFlagsLinear workload for n repeats: a
// String input of n "-p x -a y " groups and a Tree argv of n "-p x" pairs.
func shortFlagsInput(n int) (string, []any) {
	s := "mysql " + strings.Repeat("-p x -a y ", n)
	argv := make([]any, 0, 2*n+1)
	argv = append(argv, "mysql")
	for i := 0; i < n; i++ {
		argv = append(argv, "-p", "x")
	}
	return s, argv
}

// cpuTime returns the process's user+system CPU time. Unlike wall time it
// doesn't count time spent descheduled, so an oversubscribed machine doesn't
// inflate one measurement more than another. It uses getrusage, which is why
// this file is unix-only.
func cpuTime(t *testing.T) time.Duration {
	t.Helper()
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		t.Fatalf("getrusage: %v", err)
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// timeShortFlags returns the CPU time of one String+Tree pass over a
// shortFlagsInput workload.
func timeShortFlags(t *testing.T, s string, argv []any) time.Duration {
	t.Helper()
	runtime.GC() // don't bill an earlier run's garbage to this one
	start := cpuTime(t)
	if out := String(s); strings.Contains(out, "-p x ") {
		t.Fatal("not redacted")
	}
	Tree(argv)
	return cpuTime(t) - start
}

// The short-flag scan must stay linear: a per-match prefix rescan once made it
// quadratic (32s for 40KB). An absolute wall-clock bound flaked under -race and
// on loaded machines (#784), so this compares growth instead: an 8x larger
// input takes ~8x as long when linear and ~64x when quadratic, and the
// threshold of 20 sits well clear of both. A ratio is immune to constant-factor
// slowdowns like -race or a slow machine. To keep it immune to load too, it
// measures CPU time rather than wall time, and the two sizes are timed
// interleaved, each keeping its fastest run.
//
// Under -race the race detector's per-access overhead dominates at the small
// sizes calibration picks there, so the ratio only catches heavy quadratics.
// The guard that counts is the non-race run, which is how CI runs it.
func TestShortFlagsLinear(t *testing.T) {
	const (
		growth   = 8
		maxRatio = 20.0
		// maxN caps the base-size calibration so the growth*maxN run stays
		// fast under -race on a loaded machine.
		maxN = 8000
	)
	// Grow the base size until a run is well clear of timer granularity and
	// fixed costs, so the ratio isn't dominated by them. Under -race it stops
	// at once.
	n := 250
	for {
		s, argv := shortFlagsInput(n)
		d := min(timeShortFlags(t, s, argv), timeShortFlags(t, s, argv))
		if d >= 20*time.Millisecond {
			break
		}
		if n >= maxN {
			t.Logf("calibration hit the cap: n=%d took only %v", n, d)
			break
		}
		n *= 2
	}
	smallS, smallArgv := shortFlagsInput(n)
	largeS, largeArgv := shortFlagsInput(growth * n)
	small, large := time.Duration(1<<62), time.Duration(1<<62)
	for i := 0; i < 3; i++ {
		small = min(small, timeShortFlags(t, smallS, smallArgv))
		large = min(large, timeShortFlags(t, largeS, largeArgv))
	}
	ratio := float64(large) / float64(small)
	if ratio >= maxRatio {
		t.Errorf("short-flag scan not linear: n=%d took %v, n=%d took %v (ratio %.1f, want < %.0f; linear ~%d, quadratic ~%d)",
			n, small, growth*n, large, ratio, maxRatio, growth, growth*growth)
	}
	t.Logf("n=%d: %v, n=%d: %v, ratio %.1f", n, small, growth*n, large, ratio)
}
