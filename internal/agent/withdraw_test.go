package agent

import (
	"os/exec"
	"testing"
	"time"
)

// A withdrawal decided while still campaigning must not end a term that
// started meanwhile: lead clears localStopped as the term begins, so follow's
// eligibility check, run just after, read the term's own state as "local
// instances not confirmed stopped" and signalled conch, ending the fresh term
// (12 times in 7 days live, 2026-10-26). withdraw signals only while no term
// has begun.
func TestWithdrawSparesAStartedTerm(t *testing.T) {
	cfg := testConfig(t, nil)
	rt := &simRT{c: newSim(t, "node1"), me: "node1"}
	a := New(Options{Config: cfg, Backend: simBackend(cfg, rt), Member: "node1", ProcOutput: procOutput()})
	// One waiter per process: exec.Cmd.Wait must not run twice.
	spawn := func() <-chan struct{} {
		cmd := exec.Command("sleep", "30")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
		a.mu.Lock()
		a.conch = cmd
		a.mu.Unlock()
		return done
	}
	exited := func(done <-chan struct{}) bool {
		select {
		case <-done:
			return true
		case <-time.After(300 * time.Millisecond):
			return false
		}
	}

	term := spawn()
	a.mu.Lock()
	a.termActive, a.termRan, a.localStopped = true, true, false // as lead leaves it
	a.mu.Unlock()
	if a.withdraw("not eligible: local instances not confirmed stopped") {
		t.Fatal("withdraw signalled conch while its term runs")
	}
	if exited(term) {
		t.Fatal("conch exited: the term was ended by a withdrawal")
	}

	a.mu.Lock()
	a.termActive, a.termRan = false, false
	a.mu.Unlock()
	camp := spawn()
	if !a.withdraw("campaign delay changed") {
		t.Fatal("withdraw did not signal a conch that is only campaigning")
	}
	if !exited(camp) {
		t.Fatal("a campaigning conch was not stopped")
	}
}

// eligible remembers a passed project check for ProjectCheckTTL, and only a
// pass: a member whose pin breaks stops campaigning within the TTL and does
// not take over.
func TestEligibleRemembersAPassedProjectCheck(t *testing.T) {
	ttl := ProjectCheckTTL
	ProjectCheckTTL = 1500 * time.Millisecond
	t.Cleanup(func() { ProjectCheckTTL = ttl })
	h := newHarness(t, nil)
	h.startAll()
	h.waitRunning("node1", 10*time.Second)
	checks := func() int {
		h.sim.mu.Lock()
		defer h.sim.mu.Unlock()
		return h.sim.m["node2"].checks
	}
	before := checks()
	time.Sleep(3 * time.Second) // 10 ticks, 2 TTLs
	if n := checks() - before; n < 1 || n > 3 {
		t.Errorf("node2 checked its project %d times in 3s, want 2 (once per TTL, not per tick)", n)
	}
	h.sim.set("node2", func(sm *simMember) { sm.pinBroken = true })
	time.Sleep(ProjectCheckTTL + 3*h.cfg.EligibleInterval.D())
	before = checks()
	time.Sleep(3 * h.cfg.EligibleInterval.D())
	if n := checks() - before; n < 2 {
		t.Errorf("node2 checked a failing project %d times in 3 ticks: a failure must not be remembered", n)
	}
	h.nodes["node1"].crash()
	h.waitRunning("node3", 20*time.Second)
	h.sim.mu.Lock()
	starts := h.sim.m["node2"].starts
	h.sim.mu.Unlock()
	if starts != 0 {
		t.Fatalf("node2 started the workload %d times with a broken pin", starts)
	}
}
