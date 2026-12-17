package main

import (
	"math/rand/v2"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

func order(seed uint64) (names []string) {
	p, _ := plan("", rand.New(rand.NewPCG(seed, 0)))
	for _, f := range p {
		names = append(names, f.name)
	}
	return names
}

func TestSameSeedSamePlan(t *testing.T) {
	if !slices.Equal(order(7), order(7)) || slices.Equal(order(7), order(8)) {
		t.Fatal(order(7), order(8))
	}
}

func TestEveryFaultRevertsItselfAndSparesSSH(t *testing.T) {
	for _, f := range faults {
		s := script(f, []string{"10.1.0.2", "10.1.0.3"}, time.Minute, rand.New(rand.NewPCG(1, 0)))
		if !strings.Contains(s, "RuntimeMaxSec=90") || !strings.Contains(s, "ExecStopPost=") {
			t.Errorf("%s: no self-revert:\n%s", f.name, s)
		}
		if slices.Contains(strings.Split(f.ports, ","), "22") || strings.Contains(f.on, "ssh") {
			t.Errorf("%s cuts ssh", f.name)
		}
		c := exec.Command("sh", "-n")
		c.Stdin = strings.NewReader(s)
		if out, err := c.CombinedOutput(); err != nil {
			t.Errorf("%s: %s", f.name, out)
		}
	}
}
