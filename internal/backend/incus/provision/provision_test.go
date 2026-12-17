package provision_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/apetrov-dev/pagurus/internal/backend/incus"
	"github.com/apetrov-dev/pagurus/internal/backend/incus/provision"
	"github.com/apetrov-dev/pagurus/internal/fence/fencetest"
)

var ctx = context.Background()

func TestFreshClusterIsProvisionedAndThenIdempotent(t *testing.T) {
	api := fencetest.NewFakeIncus("node1", "node2")
	delete(api.Groups, "host-node2") // node2 has no group yet
	p, err := provision.Make(ctx, api, "svc", "svc", []string{"node1", "node2"}, provision.Volumes{})
	if err != nil {
		t.Fatal(err)
	}
	var cmds []string
	for _, a := range p.Actions {
		cmds = append(cmds, a.Command)
	}
	got := strings.Join(cmds, "\n")
	for _, want := range []string{
		"incus project create svc-node1",
		"restricted.cluster.groups=host-node1",
		"incus cluster group create host-node2 && incus cluster group assign-add node2 host-node2",
		"incus project create svc-node2",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("plan lacks %q:\n%s", want, got)
		}
	}
	if !p.NeedsConfirmation() {
		t.Error("creating a cluster group must need confirmation")
	}
	if api.Mutations() != 0 {
		t.Fatal("planning changed something")
	}
	if err := p.Apply(ctx, api); err != nil {
		t.Fatal(err)
	}
	if g := api.Groups["host-node2"]; len(g) != 1 || g[0] != "node2" {
		t.Fatalf("host-node2 = %v", g)
	}
	if api.Projects["svc-node2"]["restricted.cluster.groups"] != "host-node2" || api.Projects["svc-node2"]["user.pagurus.service"] != "svc" || api.Projects["svc-node2"]["user.pagurus.managed"] != "" {
		t.Fatalf("svc-node2 config %v", api.Projects["svc-node2"])
	}
	again, err := provision.Make(ctx, api, "svc", "svc", []string{"node1", "node2"}, provision.Volumes{})
	if err != nil || len(again.Actions) != 0 || len(again.OK) != 6 {
		t.Fatalf("second run: %d actions, %d ok, err %v; want nothing to do", len(again.Actions), len(again.OK), err)
	}
}

func TestRefusesWhatItWillNotFix(t *testing.T) {
	api := fencetest.NewFakeIncus("node1", "node2")
	api.Groups["host-node1"] = []string{"node1", "node2"}
	if _, err := provision.Make(ctx, api, "svc", "svc", []string{"node1"}, provision.Volumes{}); err == nil || !strings.Contains(err.Error(), "Not changing it") {
		t.Fatalf("shared group: %v", err)
	}
	api = fencetest.NewFakeIncus("node1")
	api.Projects["svc-node1"] = map[string]string{"restricted.cluster.groups": "everyone"}
	if _, err := provision.Make(ctx, api, "svc", "svc", []string{"node1"}, provision.Volumes{}); err == nil || !strings.Contains(err.Error(), "Not changing it") {
		t.Fatalf("project pinned elsewhere: %v", err)
	}
}

func TestEmptyGroupIsFilledWithConfirmation(t *testing.T) {
	api := fencetest.NewFakeIncus("node1")
	api.Groups["host-node1"] = nil
	p, err := provision.Make(ctx, api, "svc", "svc", []string{"node1"}, provision.Volumes{})
	if err != nil || !p.NeedsConfirmation() {
		t.Fatalf("err %v, confirm %v", err, p.NeedsConfirmation())
	}
	if err := p.Apply(ctx, api); err != nil {
		t.Fatal(err)
	}
	if g := api.Groups["host-node1"]; len(g) != 1 || g[0] != "node1" {
		t.Fatalf("host-node1 = %v", g)
	}
}

// Replicated volumes: created in every member's project on that member, an
// existing one left alone, a missing pool refused.
func TestReplicatedVolumes(t *testing.T) {
	api := fencetest.NewFakeIncus("node1", "node2")
	api.Pools["zp"] = true
	api.Projects["svc-node1"] = map[string]string{"restricted.cluster.groups": "host-node1"}
	if err := api.CreateVolume(ctx, "svc-node1", "zp", "node1", "data"); err != nil {
		t.Fatal(err)
	}
	vols := provision.Volumes{Pool: "zp", Names: []string{"data"}}
	p, err := provision.Make(ctx, api, "svc", "svc", []string{"node1", "node2"}, vols)
	if err != nil {
		t.Fatal(err)
	}
	var cmds []string
	for _, a := range p.Actions {
		cmds = append(cmds, a.Command)
	}
	got := strings.Join(cmds, "\n")
	if !strings.Contains(got, "incus storage volume create zp data --project svc-node2 --target node2") {
		t.Fatalf("plan lacks node2's volume:\n%s", got)
	}
	if strings.Contains(got, "--project svc-node1 --target node1") {
		t.Fatalf("plan recreates node1's existing volume:\n%s", got)
	}
	if err := p.Apply(ctx, api); err != nil {
		t.Fatal(err)
	}
	if _, ok := api.Vols["svc-node2/zp/node2/data"]; !ok {
		t.Fatalf("node2's volume not created: %v", api.Vols)
	}
	again, err := provision.Make(ctx, api, "svc", "svc", []string{"node1", "node2"}, vols)
	if err != nil || len(again.Actions) != 0 {
		t.Fatalf("second run: %d actions, err %v", len(again.Actions), err)
	}
	if _, err := provision.Make(ctx, api, "svc", "svc", []string{"node1"}, provision.Volumes{Pool: "nope", Names: []string{"data"}}); err == nil {
		t.Fatal("a missing pool was not refused")
	}
}

// A project made before the marker was user.pagurus.service (it was
// user.pagurus.managed=true, which nothing read) gets the new key and loses
// the old one; a project marked for another service is refused.
func TestServiceMarker(t *testing.T) {
	api := fencetest.NewFakeIncus("node1")
	api.Projects["svc-node1"] = map[string]string{"restricted.cluster.groups": "host-node1", "user.pagurus.managed": "true"}
	p, err := provision.Make(ctx, api, "web", "svc", []string{"node1"}, provision.Volumes{})
	if err != nil {
		t.Fatal(err)
	}
	var cmds []string
	for _, a := range p.Actions {
		cmds = append(cmds, a.Command)
	}
	if got := strings.Join(cmds, "\n"); !strings.Contains(got, "incus project set svc-node1 user.pagurus.service=web") ||
		!strings.Contains(got, "incus project unset svc-node1 user.pagurus.managed") {
		t.Fatalf("plan:\n%s", got)
	}
	if p.NeedsConfirmation() {
		t.Error("marking a project must not need confirmation")
	}
	if err := p.Apply(ctx, api); err != nil {
		t.Fatal(err)
	}
	if c := api.Projects["svc-node1"]; c["user.pagurus.service"] != "web" || c["user.pagurus.managed"] != "" {
		t.Fatalf("svc-node1 config %v", c)
	}
	if again, err := provision.Make(ctx, api, "web", "svc", []string{"node1"}, provision.Volumes{}); err != nil || len(again.Actions) != 0 {
		t.Fatalf("second run: %v, err %v", again, err)
	}
	if _, err := provision.Make(ctx, api, "other", "svc", []string{"node1"}, provision.Volumes{}); err == nil || !strings.Contains(err.Error(), "Not changing it") {
		t.Fatalf("a project of another service: %v", err)
	}
}

// Replicated instances: a member that lacks one gets a stopped copy from the
// first member that has it; an existing one is left alone; none anywhere is
// a to-do for the operator (provision never creates the workload itself).
func TestReplicatedInstancesSeeded(t *testing.T) {
	api := fencetest.NewFakeIncus("node1", "node2", "node3")
	for _, m := range []string{"node1", "node2", "node3"} {
		api.Projects["svc-"+m] = map[string]string{"restricted.cluster.groups": "host-" + m}
	}
	api.AddInstance("svc-node2", incus.Instance{Name: "vm", Location: "node2", Type: "virtual-machine"})
	var copies []string
	vols := provision.Volumes{Instances: []string{"vm"},
		Copy: func(_ context.Context, from, to, member, name string) error {
			copies = append(copies, fmt.Sprintf("%s %s->%s on %s", name, from, to, member))
			api.AddInstance(to, incus.Instance{Name: name, Location: member, Type: "virtual-machine"})
			return nil
		}}
	p, err := provision.Make(ctx, api, "svc", "svc", []string{"node1", "node2", "node3"}, vols)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Apply(ctx, api); err != nil {
		t.Fatal(err)
	}
	want := []string{"vm svc-node2->svc-node1 on node1", "vm svc-node2->svc-node3 on node3"}
	if !slices.Equal(copies, want) {
		t.Fatalf("copies %v, want %v", copies, want)
	}
	again, err := provision.Make(ctx, api, "svc", "svc", []string{"node1", "node2", "node3"}, vols)
	if err != nil || len(again.Actions) != 0 {
		t.Fatalf("second run: %d actions, err %v", len(again.Actions), err)
	}
	// One that exists nowhere: the rest of the plan stands, plus a to-do.
	ghost, err := provision.Make(ctx, api, "svc", "svc", []string{"node1"}, provision.Volumes{Instances: []string{"ghost"}, Copy: vols.Copy})
	if err != nil || len(ghost.Actions) != 0 || len(ghost.Todo) != 1 || !strings.Contains(ghost.Todo[0], "ghost") {
		t.Fatalf("an instance that exists nowhere: actions %v, todo %v, err %v", ghost.Actions, ghost.Todo, err)
	}
}
