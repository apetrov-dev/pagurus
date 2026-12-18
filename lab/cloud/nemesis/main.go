// The chaos harness's fault injector for the cloud lab (lab/cloud/vms.sh).
// One member at a time gets a network fault that reverts itself on that host;
// the cluster must settle again before the next one.
//
//	nemesis [-seed 1] [-dur 60s] [-faults leader-both,...] [-out timeline.jsonl]
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

type fault struct {
	name   string
	leader bool   // aimed at the leader, else at a follower
	ports  string // TCP ports cut towards and from the peers; "" for netem
	in     bool   // drop what arrives
	out    bool   // drop what leaves
	flap   bool   // on and off every 2-8 s
	// on and off are shell for the other faults; $(...) is resolved when armed
	on, off string
	both    bool // aimed at both followers: etcd loses its quorum (Mode B)
	// cloud faults are done to the VM through the cloud API, from here:
	// "suspend" (held for dur once suspended, then resumed) or "migrate" (a
	// simulated host maintenance event). On-demand VMs only: spot VMs get neither.
	cloud string
}

// cloudFaults are named with -faults; the default plan has none, as a spot lab
// can't take them.
var cloudFaults = []fault{
	{name: "leader-suspend", leader: true, cloud: "suspend"},
	{name: "leader-migrate", leader: true, cloud: "migrate"},
}

const etcd, incus = "2379,2380", "8443"

func freeze(name, unit string) fault {
	pid := "$(systemctl show -p MainPID --value " + unit + ")"
	return fault{name: name, leader: true, on: "kill -STOP " + pid, off: "kill -CONT " + pid + " || true"}
}

var faults = []fault{
	{name: "leader-etcd", leader: true, ports: etcd, in: true, out: true},
	{name: "leader-incus", leader: true, ports: incus, in: true, out: true},
	{name: "leader-both", leader: true, ports: etcd + "," + incus, in: true, out: true},
	{name: "leader-deaf", leader: true, ports: etcd + "," + incus, in: true},
	{name: "leader-mute", leader: true, ports: etcd + "," + incus, out: true},
	{name: "leader-flap", leader: true, ports: etcd + "," + incus, in: true, out: true, flap: true},
	{name: "leader-slow", leader: true},
	{name: "follower-both", ports: etcd + "," + incus, in: true, out: true},
	{name: "leader-agent-kill", leader: true, on: "systemctl kill -s KILL --kill-whom=main pagurus@whoami", off: "true"},
	freeze("leader-agent-freeze", "pagurus@whoami"),
	{name: "leader-conch-kill", leader: true, on: "pkill -KILL -x conch", off: "true"},
	freeze("leader-incusd-freeze", "incus"),
	{name: "leader-etcd-stop", leader: true, on: "systemctl stop etcd", off: "systemctl start etcd"},
	{name: "etcd-quorum-loss", on: "systemctl stop etcd", off: "systemctl start etcd", both: true},
	{name: "leader-reset", leader: true, on: "sleep 1; echo b >/proc/sysrq-trigger", off: "true"},
}

func rules(f fault, peers []string) string {
	ips := strings.Join(peers, ",")
	chain := func(hook, addr string) string {
		return fmt.Sprintf("  chain %s { type filter hook %s priority -10; ip %s { %s } tcp dport { %s } drop; ip %s { %s } tcp sport { %s } drop; }\n",
			hook, hook, addr, ips, f.ports, addr, ips, f.ports)
	}
	s := "table inet nemesis {\n"
	if f.in {
		s += chain("input", "saddr")
	}
	if f.out {
		s += chain("output", "daddr")
	}
	return s + "}\n"
}

// script arms the fault on the target as a transient unit that removes it
// after dur, or when the unit dies, whatever happens to the controller.
func script(f fault, peers []string, dur time.Duration, rng *rand.Rand) string {
	secs := int(dur.Seconds())
	on, off := "nft -f /run/nemesis.nft", "nft delete table inet nemesis"
	switch {
	case f.on != "":
		on, off = f.on, f.off
	case f.ports == "":
		on = "tc qdisc add dev $dev root netem delay 200ms 50ms loss 5%"
		off = "tc qdisc del dev $dev root"
	}
	body := fmt.Sprintf("%s; sleep %d", on, secs)
	if f.flap {
		body = ""
		for left, cut := secs, true; left > 0; cut = !cut {
			n := min(2+rng.IntN(7), left)
			if cut {
				body += fmt.Sprintf("%s; sleep %d; %s; ", on, n, off)
			} else {
				body += fmt.Sprintf("sleep %d; ", n)
			}
			left -= n
		}
		body += "true"
	}
	out := "set -eu\ndev=$(ip route show default | awk '{print $5; exit}')\n"
	if f.ports != "" {
		out += "cat >/run/nemesis.nft <<'NFT'\n" + rules(f, peers) + "NFT\n"
	}
	return out + fmt.Sprintf("systemd-run --quiet --collect --unit=nemesis -p RuntimeMaxSec=%d -p \"ExecStopPost=-/bin/sh -c '%s'\" /bin/sh -c \"%s\"\n",
		secs+30, off, body)
}

type host struct{ name, ip string }

type lab struct {
	state string
	hosts []host
}

func (l lab) sh(member, script string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh", "-F", filepath.Join(l.state, "ssh_config"), "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", member, "bash -s")
	cmd.Stdin = strings.NewReader(script)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s: %w: %s", member, err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

func (l lab) leader(from string) string {
	out, err := l.sh(from, "etcdctl --command-timeout=3s get /pagurus/v2/whoami/leader --print-value-only | jq -r .member")
	if err != nil || out == "null" {
		return ""
	}
	return out
}

// settled: the leader is the only member running the workload, and it answers.
// The error says which of those doesn't hold.
func (l lab) settled() (string, error) {
	lead := l.leader(l.hosts[0].name)
	if lead == "" {
		return "", errors.New("no leader in etcd")
	}
	on, err := l.sh(l.hosts[0].name, `timeout 20 incus list --all-projects -f json | jq -r '[.[] | select(.status=="Running" and (.project|startswith("whoami-"))) | .project[7:]] | join(" ")'`)
	if err != nil {
		return lead, fmt.Errorf("listing instances: %w", err)
	}
	if on != lead {
		return lead, fmt.Errorf("Incus shows the workload running on %q", on)
	}
	_, err = l.sh(lead, `a=$(etcdctl --command-timeout=3s get /pagurus/v2/whoami/endpoint --print-value-only | jq -r '.addresses | to_entries[0].value'); curl -fsS -m 3 "http://$a/health" >/dev/null`)
	if err != nil {
		return lead, fmt.Errorf("probing the endpoint: %w", err)
	}
	return lead, nil
}

// state is what the cluster says, for a run that did not settle.
func (l lab) report() string {
	var b strings.Builder
	for _, h := range l.hosts {
		out, err := l.sh(h.name, `timeout 15 incus list --all-projects -f csv -c e,n,s,L 2>&1; timeout 8 etcdctl --command-timeout=3s endpoint status --cluster 2>&1; timeout 8 etcdctl --command-timeout=3s get --prefix /pagurus/v2/ 2>&1`)
		fmt.Fprintf(&b, "== %s %v\n%s\n", h.name, err, out)
	}
	return b.String()
}

func (l lab) settle(limit time.Duration) (string, error) {
	for end := time.Now().Add(limit); ; time.Sleep(2 * time.Second) {
		lead, why := l.settled()
		if why == nil {
			return lead, nil
		}
		if time.Now().After(end) {
			fmt.Print(l.report())
			return lead, fmt.Errorf("not settled after %s (leader %q): %w", limit, lead, why)
		}
	}
}

// gcloud runs the cloud CLI against the lab's project (PROJECT).
func gcloud(timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	args = append([]string{"compute", "--project=" + os.Getenv("PROJECT")}, args...)
	out, err := exec.CommandContext(ctx, "gcloud", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func vmStatus(name, zone string) string {
	out, _ := gcloud(time.Minute, "instances", "describe", name, "--zone="+zone, "--format=value(status)")
	return out
}

// watchLeader notes when a member other than lead first leads, as seen from witness.
func (l lab) watchLeader(witness, lead string, start time.Time) (stop func() float64) {
	done, got := make(chan struct{}), make(chan float64, 1)
	go func() {
		var seen float64
		for {
			select {
			case <-done:
				got <- seen
				return
			case <-time.After(2 * time.Second):
			}
			if n := l.leader(witness); n != "" && n != lead && seen == 0 {
				seen = time.Since(start).Seconds()
			}
		}
	}()
	return func() float64 { close(done); return <-got }
}

// cloudFault does f to target's VM. A detached timer resumes it even if this
// process dies; a suspended VM is not billed as running but never comes back alone.
func (l lab) cloudFault(f fault, target, witness, lead string, dur time.Duration, e *entry) error {
	zone, err := gcloud(time.Minute, "instances", "list", "--filter=name="+target, "--format=value(zone.basename())")
	if err != nil || zone == "" {
		return fmt.Errorf("no zone for %s: %v %s", target, err, zone)
	}
	start := time.Now()
	stop := l.watchLeader(witness, lead, start)
	defer func() { e.NewLeaderAfter = stop() }()
	switch f.cloud {
	case "migrate":
		out, err := gcloud(10*time.Minute, "instances", "simulate-maintenance-event", target, "--zone="+zone)
		if err != nil {
			return fmt.Errorf("simulate-maintenance-event: %w: %s", err, out)
		}
		e.Note = fmt.Sprintf("the event took %s", time.Since(start).Round(time.Second))
	case "suspend":
		resume := fmt.Sprintf("sleep %d; gcloud compute --project=%s instances resume %s --zone=%s --quiet", int((dur + 12*time.Minute).Seconds()), os.Getenv("PROJECT"), target, zone)
		timer := exec.Command("sh", "-c", resume)
		timer.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := timer.Start(); err != nil {
			return err
		}
		// the command may return while the VM is still SUSPENDING (minutes)
		gcloud(10*time.Minute, "instances", "suspend", target, "--zone="+zone, "--quiet")
		for end := time.Now().Add(8 * time.Minute); vmStatus(target, zone) != "SUSPENDED"; time.Sleep(5 * time.Second) {
			if time.Now().After(end) {
				return errors.New("never reached SUSPENDED")
			}
		}
		suspended := time.Now()
		time.Sleep(dur)
		if out, err := gcloud(10*time.Minute, "instances", "resume", target, "--zone="+zone, "--quiet"); err != nil {
			return fmt.Errorf("resume: %w: %s", err, out)
		}
		e.Note = fmt.Sprintf("suspended %s, until suspension took %s", time.Since(suspended).Round(time.Second), suspended.Sub(start).Round(time.Second))
		// a resumed VM may come back with another external address; ssh_config must follow
		l.followAddress(target, zone, e)
	}
	return nil
}

// followAddress points ssh_config at target's current external address.
func (l lab) followAddress(target, zone string, e *entry) {
	ip, err := gcloud(time.Minute, "instances", "describe", target, "--zone="+zone, "--format=value(networkInterfaces[0].accessConfigs[0].natIP)")
	if err != nil || ip == "" {
		e.Note += fmt.Sprintf("; no address after resume: %v", err)
		return
	}
	path := filepath.Join(l.state, "ssh_config")
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	lines := strings.Split(string(b), "\n")
	in := false
	for i, ln := range lines {
		if strings.HasPrefix(ln, "Host ") {
			in = strings.Fields(ln)[1] == target
		}
		if f := strings.Fields(ln); in && len(f) == 2 && f[0] == "HostName" && f[1] != ip {
			e.Note += fmt.Sprintf("; address changed %s -> %s", f[1], ip)
			lines[i] = "  HostName " + ip
		}
	}
	os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600)
}

// cleanLocks removes incus-compose's image lock volume from every member. It is
// meant to exist on one member at most; when the three members first prepare at
// once, each makes its own and incus-compose then fails on every member but one
// ("More than one cluster member has a volume"), so a failover could never start the
// workload. Found 2026-12-18; run between faults and noted in the timeline, so the
// lab never hides it.
func (l lab) cleanLocks() string {
	var removed []string
	for _, h := range l.hosts {
		out, _ := l.sh(h.name, `n=0; for m in $(incus cluster list -f csv -c n); do incus storage volume delete default vol-ic-image-lock --project incus-compose-cache --target $m 2>/dev/null && n=$((n+1)); done; echo $n`)
		if n := strings.TrimSpace(out); n != "" && n != "0" {
			removed = append(removed, h.name+":"+n)
		}
		break // one member sees the whole cluster
	}
	return strings.Join(removed, ",")
}

type entry struct {
	Fault    string `json:"fault"`
	Target   string `json:"target"`
	Leader   string `json:"leader_before"`
	Injected int64  `json:"injected_ns"`
	// NewLeaderAfter is seconds from injection to another leader; 0 if none.
	NewLeaderAfter float64 `json:"new_leader_after_s,omitempty"`
	After          string  `json:"leader_after"`
	Note           string  `json:"note,omitempty"`
	LocksRemoved   string  `json:"locks_removed,omitempty"`
	SettledAfter   float64 `json:"settled_after_revert_s"`
	Error          string  `json:"error,omitempty"`
}

// plan is the run's fault order: the same seed gives the same order.
func plan(names string, rng *rand.Rand) ([]fault, error) {
	var out []fault
	if names == "" {
		out = slices.Clone(faults)
		rng.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
		return out, nil
	}
	for _, n := range strings.Split(names, ",") {
		all := slices.Concat(faults, cloudFaults)
		i := slices.IndexFunc(all, func(f fault) bool { return f.name == n })
		if i < 0 {
			return nil, fmt.Errorf("unknown fault %q", n)
		}
		out = append(out, all[i])
	}
	return out, nil
}

func readHosts(state string) ([]host, error) {
	b, err := os.ReadFile(filepath.Join(state, "hosts"))
	if err != nil {
		return nil, err
	}
	var out []host
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if f := strings.Fields(line); len(f) == 3 {
			out = append(out, host{f[0], f[1]})
		}
	}
	if len(out) < 3 {
		return nil, errors.New("want three hosts")
	}
	return out, nil
}

func run() error {
	home, _ := os.UserHomeDir()
	state := flag.String("state", filepath.Join(home, ".local/state/pagurus-cloud"), "vms.sh's STATE")
	seed := flag.Uint64("seed", 1, "order and flap phases")
	dur := flag.Duration("dur", 60*time.Second, "how long each fault lasts")
	names := flag.String("faults", "", "comma separated; default all, shuffled")
	repeat := flag.Duration("for", 0, "keep shuffling and injecting until this long has passed")
	outPath := flag.String("out", "timeline.jsonl", "fault timeline")
	flag.Parse()
	rng := rand.New(rand.NewPCG(*seed, 0))
	todo, err := plan(*names, rng)
	if err != nil {
		return err
	}
	l := lab{state: *state}
	if l.hosts, err = readHosts(*state); err != nil {
		return err
	}
	out, err := os.Create(*outPath)
	if err != nil {
		return err
	}
	defer out.Close()
	enc := json.NewEncoder(out)
	failed := 0
	began := time.Now()
	for i := 0; i < len(todo) || time.Since(began) < *repeat; i++ {
		if i > 0 && i%len(todo) == 0 {
			rng.Shuffle(len(todo), func(a, b int) { todo[a], todo[b] = todo[b], todo[a] })
		}
		f := todo[i%len(todo)]
		lead, err := l.settle(3 * time.Minute)
		if err != nil {
			return fmt.Errorf("before %s: %w", f.name, err)
		}
		var targets, peers []string
		for _, h := range l.hosts {
			if (h.name == lead) == f.leader && (len(targets) == 0 || f.both) {
				targets = append(targets, h.name)
			}
		}
		target, witness := targets[0], ""
		for _, h := range l.hosts {
			if h.name != target {
				peers = append(peers, h.ip)
				witness = h.name
			}
		}
		locks := l.cleanLocks()
		e := entry{Fault: f.name, Target: target, Leader: lead, Injected: time.Now().UnixNano(), LocksRemoved: locks}
		fmt.Printf("%s  %s on %s (leader %s)\n", time.Now().UTC().Format("15:04:05"), f.name, target, lead)
		if f.cloud != "" {
			if err := l.cloudFault(f, target, witness, lead, *dur, &e); err != nil {
				return fmt.Errorf("%s: %w", f.name, err)
			}
		} else {
			armed := script(f, peers, *dur, rng)
			for _, m := range targets {
				if _, err := l.sh(m, armed); err != nil {
					return fmt.Errorf("arming %s: %w", f.name, err)
				}
			}
			start := time.Now()
			for time.Since(start) < *dur+2*time.Second {
				if n := l.leader(witness); n != "" && n != lead && e.NewLeaderAfter == 0 {
					e.NewLeaderAfter = time.Since(start).Seconds()
				}
				time.Sleep(time.Second)
			}
		}
		reverted := time.Now()
		e.After, err = l.settle(3 * time.Minute)
		e.SettledAfter = time.Since(reverted).Seconds()
		if err != nil {
			e.Error, failed = err.Error(), failed+1
		}
		fmt.Printf("          new leader after %.0fs; settled on %q %.0fs after the revert %s\n", e.NewLeaderAfter, e.After, e.SettledAfter, e.Error)
		if err := enc.Encode(e); err != nil {
			return err
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d fault(s) left the cluster unsettled", failed)
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "nemesis:", err)
		os.Exit(1)
	}
}
