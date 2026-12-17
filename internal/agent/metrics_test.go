package agent

import (
	"strings"
	"testing"
	"time"
)

// gaugeSum adds a gauge over every member's agent.
func (h *harness) gaugeSum(name string) float64 {
	var s float64
	for _, m := range h.cfg.Members {
		s += h.nodes[m].agent.m.Get(name)
	}
	return s
}

func (h *harness) waitGauge(what string, d time.Duration, cond func() bool) {
	h.t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if cond() {
			return
		}
	}
	var b strings.Builder
	for _, m := range h.cfg.Members {
		_ = h.nodes[m].agent.m.Write(&b)
	}
	h.t.Fatalf("metrics never showed: %s\n%s", what, b.String())
}

// TestMetricsShowTheFourConditions: the gauges behind the four alert rules
// (deploy/grafana/pagurus-rules.yaml) move as the rules assume.
func TestMetricsShowTheFourConditions(t *testing.T) {
	h := newHarness(t, nil)
	h.startAll()
	h.waitRunning("node1", 15*time.Second)
	node1 := h.nodes["node1"].agent.m
	h.waitGauge("steady state", 5*time.Second, func() bool {
		return node1.Get("pagurus_role") == 1 && node1.Get("pagurus_local_running") == 1 &&
			h.gaugeSum("pagurus_local_running") == 1 && h.gaugeSum("pagurus_fit") == 3 &&
			node1.Get("pagurus_lease_remaining_seconds") > 0 && node1.Get("pagurus_self_chain_verified") == 1
	})
	if node1.Counter("pagurus_terms_total") != 1 {
		t.Fatalf("terms_total %v", node1.Counter("pagurus_terms_total"))
	}

	// 1 and 3: a copy on node3 that node3 cannot stop. Two members' cgroupfs
	// show the workload; node3 goes unfit.
	h.sim.mu.Lock()
	h.sim.tolerate = true
	h.sim.m["node3"].running, h.sim.m["node3"].stopFail, h.sim.m["node3"].killFail = true, true, true
	h.sim.mu.Unlock()
	node3 := h.nodes["node3"].agent.m
	h.waitGauge("two running (rule 1)", 5*time.Second, func() bool { return h.gaugeSum("pagurus_local_running") >= 2 })
	h.waitGauge("node3 unfit (rule 3)", 10*time.Second, func() bool { return node3.Get("pagurus_fit") == 0 })
	if node3.Counter("pagurus_fence_runs_total", "chain", "self", "kind", "incus-stop", "result", "failed") == 0 {
		t.Fatal("no failed self-fence counted on node3")
	}
	// The leader's audit cannot stop it either (stopFail): clear the fault.
	h.sim.set("node3", func(m *simMember) { m.running, m.stopFail, m.killFail = false, false, false })
	h.waitGauge("node3 fit again", 10*time.Second, func() bool { return node3.Get("pagurus_fit") == 1 })

	// 2 and 4: the leader partitioned under fence.unverified=block. Nobody
	// runs, and the new leader is blocked on node1.
	h.partition("node1", true)
	h.waitGauge("nobody running (rule 4)", 15*time.Second, func() bool { return h.gaugeSum("pagurus_local_running") == 0 })
	h.waitGauge("fence blocked (rule 2)", 20*time.Second, func() bool { return h.gaugeSum("pagurus_fence_blocked") == 1 })
	h.partition("node1", false)
	h.waitGauge("unblocked after the heal", 20*time.Second, func() bool {
		return h.gaugeSum("pagurus_fence_blocked") == 0 && h.gaugeSum("pagurus_local_running") == 1
	})
}
