package incus_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apetrov-dev/pagurus/internal/backend/incus"
	"github.com/apetrov-dev/pagurus/internal/fence/fencetest"
)

func cgDriver(cg *fencetest.CgroupFS) *incus.Driver {
	return runDriver(cg, filepath.Join(cg.Root, "no-incus-run"))
}

// runDriver: a driver whose Incus run directory (qemu pidfiles) is runRoot.
func runDriver(cg *fencetest.CgroupFS, runRoot string) *incus.Driver {
	return incus.New(incus.Options{ProjectPrefix: "p", CgroupRoot: cg.Root, RunRoot: runRoot, API: fencetest.NewFakeIncus("node1")})
}

// TestLocalRunningReadsOnlyThisProjectsPopulatedCgroups: the self-fence's
// ground truth. Other projects' containers, emptied cgroups and stray files
// are not "ours, running".
func TestLocalRunningReadsOnlyThisProjectsPopulatedCgroups(t *testing.T) {
	cg := fencetest.FakeCgroupFS(t)
	cg.Run(t, "p-node1", "web")
	cg.Run(t, "p-node1", "db")
	cg.Run(t, "p-node2", "web") // another member's project
	cg.Run(t, "p-node1", "gone")
	cg.SetPopulated(t, "p-node1", "gone", false)
	if err := os.WriteFile(filepath.Join(cg.Root, "lxc.payload.p-node1_file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := cgDriver(cg).LocalRunning("node1")
	if err != nil || !slices.Equal(got, []string{"db", "web"}) {
		t.Fatalf("LocalRunning = %v %v, want [db web]", got, err)
	}
}

func TestLocalRunningRefusesAnUnreadableEventsFile(t *testing.T) {
	cg := fencetest.FakeCgroupFS(t)
	cg.Run(t, "p-node1", "web")
	if err := os.WriteFile(filepath.Join(cg.Root, "lxc.payload.p-node1_web", "cgroup.events"), []byte("frozen 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := cgDriver(cg).LocalRunning("node1"); err == nil {
		t.Fatal("a cgroup.events without populated was taken as an answer")
	}
	if _, err := incus.New(incus.Options{ProjectPrefix: "p", CgroupRoot: filepath.Join(t.TempDir(), "nope"), API: fencetest.NewFakeIncus("node1")}).LocalRunning("node1"); err == nil {
		t.Fatal("a missing cgroup root was taken as nothing running")
	}
}

func TestKillWritesCgroupKillAndWaits(t *testing.T) {
	cg := fencetest.FakeCgroupFS(t)
	cg.Run(t, "p-node1", "web")
	d := cgDriver(cg)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := d.Kill(ctx, "node1"); err != nil {
		t.Fatal(err)
	}
	if !cg.Killed("p-node1", "web") {
		t.Fatal("cgroup.kill not written")
	}
	if left, _ := d.LocalRunning("node1"); len(left) != 0 {
		t.Fatalf("still running: %v", left)
	}
}

func TestKillGivesUpAtTheDeadline(t *testing.T) {
	cg := fencetest.FakeCgroupFS(t)
	cg.SetKillWorks(false)
	cg.Run(t, "p-node1", "web")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	err := cgDriver(cg).Kill(ctx, "node1")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Kill = %v, want the deadline", err)
	}
}

func TestCheckCgroup2(t *testing.T) {
	if err := incus.New(incus.Options{CgroupRoot: t.TempDir(), API: fencetest.NewFakeIncus("node1")}).CheckCgroup2(); err == nil {
		t.Fatal("a plain directory passed as a cgroup2 mount")
	}
	if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err == nil {
		if err := incus.New(incus.Options{API: fencetest.NewFakeIncus("node1")}).CheckCgroup2(); err != nil {
			t.Fatalf("the host's cgroup2 mount: %v", err)
		}
	}
}

func TestMemberOnlineAndRunning(t *testing.T) {
	api := fencetest.NewFakeIncus("node1", "node2")
	api.Members["node2"] = "Offline"
	d := incus.New(incus.Options{ProjectPrefix: "p", CgroupRoot: t.TempDir(), API: api})
	if on, err := d.MemberOnline(context.Background(), "node1"); err != nil || !on {
		t.Fatalf("node1: %v %v", on, err)
	}
	if on, err := d.MemberOnline(context.Background(), "node2"); err != nil || on {
		t.Fatalf("node2: %v %v", on, err)
	}
	r := incus.Running([]incus.Instance{{Name: "a", Status: incus.StatusRunning}, {Name: "b", Status: incus.StatusStopped}})
	if !slices.Equal(r, []string{"a"}) {
		t.Fatalf("Running = %v", r)
	}
}

func TestRunKillsTheGroupAtTheDeadline(t *testing.T) {
	out, err := incus.Run(context.Background(), "sh", "-c", "echo hi")
	if err != nil || string(out) != "hi\n" {
		t.Fatalf("Run: %q %v", out, err)
	}
	if _, err := incus.Run(context.Background(), "sh", "-c", "echo oops >&2; exit 3"); err == nil {
		t.Fatal("a failing command succeeded")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := incus.Run(ctx, "sh", "-c", "sleep 30 & sleep 30"); err == nil {
		t.Fatal("a command past its deadline succeeded")
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("Run returned %v after a 300ms deadline: the group was not killed", took)
	}
}

// fakeProc writes /proc/<pid>/cmdline under root.
func fakeProc(t *testing.T, root string, pid int, argv ...string) {
	t.Helper()
	d := filepath.Join(root, strconv.Itoa(pid))
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "cmdline"), []byte(strings.Join(argv, "\x00")+"\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A cgroup-kill leaves the containers' proxy devices (incusd forkproxy, on
// the host) holding the published ports; Kill must take them down too, and
// nothing else: not another container's proxy, not other incusd processes.
func TestKillTakesDownTheKilledContainersProxyDevices(t *testing.T) {
	cg := fencetest.FakeCgroupFS(t)
	cg.Run(t, "p-node1", "web")
	cg.SetProcs(t, "p-node1", "web", 4100, 4101)
	cg.Run(t, "p-node2", "web") // not ours: its proxy must live
	cg.SetProcs(t, "p-node2", "web", 5100)
	proc := t.TempDir()
	fakeProc(t, proc, 900, "incusd", "forkproxy", "--", "1056", "4", "tcp:0.0.0.0:8150", "4100", "3", "tcp:127.0.0.1:80", "", "", "0644")
	fakeProc(t, proc, 901, "incusd", "forkproxy", "--", "4101", "4", "tcp:127.0.0.1:9000", "1056", "3", "tcp:0.0.0.0:9000", "", "", "0644") // bind=instance
	fakeProc(t, proc, 902, "incusd", "forkproxy", "--", "1056", "4", "tcp:0.0.0.0:8151", "5100", "3", "tcp:127.0.0.1:80", "", "", "0644")
	fakeProc(t, proc, 903, "incusd", "--group", "incus-admin")
	fakeProc(t, proc, 904, "sleep", "4100", "x", "y", "z", "4100", "4100")
	if err := os.WriteFile(filepath.Join(proc, "self"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	var got []int
	d := incus.New(incus.Options{ProjectPrefix: "p", CgroupRoot: cg.Root, ProcRoot: proc, API: fencetest.NewFakeIncus("node1"),
		KillPID: func(pid int) error { got = append(got, pid); return nil }})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := d.Kill(ctx, "node1"); err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if !slices.Equal(got, []int{900, 901}) {
		t.Fatalf("killed %v, want the two proxies of p-node1_web [900 901]", got)
	}
}

// A proxy that will not die (or a procfs that cannot be read) never fails
// the fence: the workload itself is stopped.
func TestKillSucceedsWhenProxyCleanupFails(t *testing.T) {
	cg := fencetest.FakeCgroupFS(t)
	cg.Run(t, "p-node1", "web")
	cg.SetProcs(t, "p-node1", "web", 4100)
	proc := t.TempDir()
	fakeProc(t, proc, 900, "incusd", "forkproxy", "--", "1056", "4", "tcp:0.0.0.0:8150", "4100", "3", "tcp:127.0.0.1:80")
	d := incus.New(incus.Options{ProjectPrefix: "p", CgroupRoot: cg.Root, ProcRoot: proc, API: fencetest.NewFakeIncus("node1"),
		KillPID: func(int) error { return errors.New("EPERM") }})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := d.Kill(ctx, "node1"); err != nil {
		t.Fatalf("Kill = %v: a failed proxy cleanup failed the fence", err)
	}
}

// TestLocalRunningSeesVMs: a VM's qemu has no payload cgroup (it runs in
// incus.service's), so cgroupfs alone reported a running VM as stopped: the
// startup fence and the stray guard were blind to it, and
// pagurus_local_running read 0 for a leading VM.
func TestLocalRunningSeesVMs(t *testing.T) {
	cg := fencetest.FakeCgroupFS(t)
	cg.Run(t, "p-node1", "web")
	run := t.TempDir()
	fencetest.FakeQemu(t, run, "p-node1", "vm")
	fencetest.FakeQemu(t, run, "p-node2", "vm") // another member's project
	// A pidfile left pointing at a process that is not qemu (PID reuse).
	plain := exec.Command("sleep", "1000")
	if err := plain.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = plain.Process.Kill(); _, _ = plain.Process.Wait() })
	stale := filepath.Join(run, "p-node1_old")
	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "qemu.pid"), []byte(strconv.Itoa(plain.Process.Pid)), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := runDriver(cg, run).LocalRunning("node1")
	if err != nil || !slices.Equal(got, []string{"vm", "web"}) {
		t.Fatalf("LocalRunning = %v %v, want [vm web]", got, err)
	}
}

// TestLocalRunningVMGone: once its qemu exits, the VM is not running, even
// though Incus may not have removed the pidfile yet.
func TestLocalRunningVMGone(t *testing.T) {
	cg := fencetest.FakeCgroupFS(t)
	run := t.TempDir()
	q := fencetest.FakeQemu(t, run, "p-node1", "vm")
	_ = q.Cmd.Process.Kill()
	for deadline := time.Now().Add(5 * time.Second); q.Alive(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("fake qemu did not die")
		}
	}
	got, err := runDriver(cg, run).LocalRunning("node1")
	if err != nil || len(got) != 0 {
		t.Fatalf("LocalRunning = %v %v, want nothing", got, err)
	}
}

// TestKillLeavesVMsToQemuKill: cgroup-kill has no cgroup to kill a VM by, so
// it must neither wait on one nor touch it (qemu-kill is the VM fence).
func TestKillLeavesVMsToQemuKill(t *testing.T) {
	cg := fencetest.FakeCgroupFS(t)
	cg.Run(t, "p-node1", "web")
	run := t.TempDir()
	q := fencetest.FakeQemu(t, run, "p-node1", "vm")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := runDriver(cg, run).Kill(ctx, "node1"); err != nil {
		t.Fatalf("Kill = %v, want the containers killed and the VM left alone", err)
	}
	if !cg.Killed("p-node1", "web") {
		t.Fatal("container not killed")
	}
	if !q.Alive() {
		t.Fatal("cgroup-kill killed a VM's qemu")
	}
}

// TestFreezeStopsOnlyThisProjectsCopy: fence-self's first move freezes this
// member's containers and stops its VMs' qemu, and touches nothing else.
func TestFreezeStopsOnlyThisProjectsCopy(t *testing.T) {
	cg := fencetest.FakeCgroupFS(t)
	cg.Run(t, "p-node1", "web")
	cg.Run(t, "p-node1", "gone")
	cg.SetPopulated(t, "p-node1", "gone", false)
	cg.Run(t, "p-node2", "web") // another member's project
	run := t.TempDir()
	vm := fencetest.FakeQemu(t, run, "p-node1", "vm")
	other := fencetest.FakeQemu(t, run, "p-node2", "vm")

	froze, err := runDriver(cg, run).Freeze("node1")
	if err != nil || !slices.Equal(froze, []string{"vm", "web"}) {
		t.Fatalf("Freeze = %v %v, want [vm web]", froze, err)
	}
	if !cg.Frozen("p-node1", "web") {
		t.Fatal("container not frozen")
	}
	if cg.Frozen("p-node1", "gone") || cg.Frozen("p-node2", "web") {
		t.Fatal("froze a stopped container or another member's")
	}
	if procState(t, vm.Cmd.Process.Pid) != 'T' {
		t.Fatal("qemu not stopped")
	}
	if procState(t, other.Cmd.Process.Pid) == 'T' {
		t.Fatal("stopped another member's qemu")
	}
	// Frozen is not stopped: the self chain's confirm still sees it running,
	// and its kill still takes.
	if got, _ := runDriver(cg, run).LocalRunning("node1"); !slices.Equal(got, []string{"vm", "web"}) {
		t.Fatalf("LocalRunning after Freeze = %v, want [vm web]", got)
	}
	_ = vm.Cmd.Process.Kill()
	for deadline := time.Now().Add(5 * time.Second); vm.Alive(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a stopped qemu survived SIGKILL")
		}
	}
}

// procState is the state letter in /proc/<pid>/stat.
func procState(t *testing.T, pid int) byte {
	t.Helper()
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		t.Fatal(err)
	}
	i := strings.LastIndexByte(string(b), ')')
	return b[i+2]
}

// TestFreezeThenKillOnRealCgroups runs against the kernel's cgroup2, in a
// cgroup delegated to the test user (PAGURUS_TEST_CGROUP, e.g. a
// `systemd-run --user --scope -p Delegate=yes` scope's own directory): a
// frozen copy stops executing, still counts as running, and cgroup.kill still
// empties it. Skipped without one.
func TestFreezeThenKillOnRealCgroups(t *testing.T) {
	root := os.Getenv("PAGURUS_TEST_CGROUP")
	if root == "" {
		t.Skip("PAGURUS_TEST_CGROUP not set")
	}
	dir, err := os.MkdirTemp(root, "lxc.payload.p-node1_web")
	if err != nil {
		t.Fatal(err)
	}
	// MkdirTemp appends a random suffix; Incus's names are <project>_<instance>.
	name := strings.TrimPrefix(filepath.Base(dir), "lxc.payload.p-node1_")
	t.Cleanup(func() { _ = os.Remove(dir) })
	tick := filepath.Join(t.TempDir(), "tick")
	cmd := exec.Command("sh", "-c", `i=0; while :; do i=$((i+1)); echo $i > "$0"; sleep 0.01; done`, tick)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	if err := os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte(strconv.Itoa(cmd.Process.Pid)), 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	d := incus.New(incus.Options{ProjectPrefix: "p", CgroupRoot: root, RunRoot: t.TempDir(), API: fencetest.NewFakeIncus("node1")})

	start := time.Now()
	froze, err := d.Freeze("node1")
	if err != nil || !slices.Equal(froze, []string{name}) {
		t.Fatalf("Freeze = %v %v, want [%s]", froze, err, name)
	}
	for !strings.Contains(readFile(t, filepath.Join(dir, "cgroup.events")), "frozen 1") {
		if time.Since(start) > 2*time.Second {
			t.Fatal("not frozen after 2s")
		}
		time.Sleep(time.Millisecond)
	}
	t.Logf("frozen %v after Freeze", time.Since(start).Round(time.Microsecond))
	n1 := readFile(t, tick)
	time.Sleep(300 * time.Millisecond)
	if n2 := readFile(t, tick); n1 != n2 {
		t.Fatalf("a frozen copy kept running: tick %q -> %q", strings.TrimSpace(n1), strings.TrimSpace(n2))
	}
	if got, _ := d.LocalRunning("node1"); !slices.Equal(got, []string{name}) {
		t.Fatalf("LocalRunning = %v: a frozen copy must count as running", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	kstart := time.Now()
	if err := d.Kill(ctx, "node1"); err != nil {
		t.Fatalf("cgroup.kill of a frozen copy: %v", err)
	}
	t.Logf("frozen copy killed in %v", time.Since(kstart).Round(time.Microsecond))
	if got, _ := d.LocalRunning("node1"); len(got) != 0 {
		t.Fatalf("LocalRunning after Kill = %v", got)
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
