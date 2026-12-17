package incus_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/apetrov-dev/pagurus/internal/backend/incus"
	"github.com/apetrov-dev/pagurus/internal/fence/fencetest"
)

func TestDriverVolumes(t *testing.T) {
	api := fencetest.NewFakeIncus("node1", "node2")
	api.Projects["svc-node1"], api.Projects["svc-node2"] = map[string]string{}, map[string]string{}
	api.Pools["zp"] = true
	var calls []string
	drv := incus.New(incus.Options{ProjectPrefix: "svc", API: api, Pool: "zp",
		RunCLI: func(_ context.Context, name string, args ...string) ([]byte, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return nil, nil
		}})
	ctx := context.Background()
	if err := api.CreateVolume(ctx, "svc-node1", "zp", "node1", "data"); err != nil {
		t.Fatal(err)
	}
	if vs, err := drv.ListVolumes(ctx, "node1"); err != nil || !slices.Equal(vs, []string{"data"}) {
		t.Fatalf("ListVolumes = %v, %v", vs, err)
	}
	if vs, _ := drv.ListVolumes(ctx, "node2"); len(vs) != 0 {
		t.Fatalf("node2 lists node1's volume: %v", vs)
	}
	if err := drv.SnapshotVolume(ctx, "node1", "data", "s1"); err != nil {
		t.Fatal(err)
	}
	if s, err := drv.VolumeSnapshots(ctx, "node1", "data"); err != nil || !slices.Equal(s, []string{"s1"}) {
		t.Fatalf("VolumeSnapshots = %v, %v", s, err)
	}
	if err := drv.DeleteVolumeSnapshot(ctx, "node1", "data", "s1"); err != nil {
		t.Fatal(err)
	}
	if err := drv.RefreshVolume(ctx, "node1", "node2", "data"); err != nil {
		t.Fatal(err)
	}
	if err := drv.CopyVolume(ctx, "node2", "data", "data-orphaned-7-20261015T220000Z"); err != nil {
		t.Fatal(err)
	}
	if err := drv.Exec(ctx, "node1", "app-1", []string{"sqlite3", "/data/app.db", ".backup /data/x"}); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"incus storage volume copy zp/data zp/data --project svc-node1 --target node1 --target-project svc-node2 --destination-target node2 --refresh",
		"incus storage volume copy zp/data zp/data-orphaned-7-20261015T220000Z --project svc-node2 --target node2 --destination-target node2",
		"incus exec app-1 --project svc-node1 -- sqlite3 /data/app.db .backup /data/x",
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("CLI calls:\n%s\nwant:\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
	}
	// Without a pool (an instances-only service) a volume call is refused;
	// ListVolumes then lists instances only (TestDriverInstanceUnits).
	if _, err := incus.New(incus.Options{ProjectPrefix: "svc", API: api}).VolumeSnapshots(ctx, "node1", "data"); err == nil {
		t.Fatal("a driver without a pool read a volume")
	}
}

// A volume never attached (volatile.idmap.last empty: fresh from provision,
// or pulled) gets the containers' map before the first start, so Incus does
// not shift it by +1000000. A stamped volume is left alone; VMs only: nothing.
func TestEnsureVolumeIdmap(t *testing.T) {
	const m1 = `[{"Isuid":true,"Isgid":false,"Hostid":1000000,"Nsid":0,"Maprange":1000000000}]`
	ctx := context.Background()
	setup := func(insts ...incus.Instance) (*fencetest.FakeIncus, *incus.Driver) {
		api := fencetest.NewFakeIncus("node1")
		api.Projects["svc-node1"] = map[string]string{}
		api.Pools["zp"] = true
		api.Insts["svc-node1"] = insts
		if err := api.CreateVolume(ctx, "svc-node1", "zp", "node1", "data"); err != nil {
			t.Fatal(err)
		}
		return api, incus.New(incus.Options{ProjectPrefix: "svc", API: api, Pool: "zp"})
	}
	ct := func(name, idmap string) incus.Instance {
		return incus.Instance{Name: name, Type: "container", Location: "node1", Status: "Stopped",
			Expanded: map[string]string{"volatile.idmap.next": idmap}}
	}
	last := func(api *fencetest.FakeIncus) string {
		c, err := api.VolumeConfig(ctx, "svc-node1", "zp", "node1", "data")
		if err != nil {
			t.Fatal(err)
		}
		return c[incus.IdmapLastKey]
	}

	api, drv := setup(ct("app-1", m1), ct("app-2", m1))
	if got, err := drv.EnsureVolumeIdmap(ctx, "node1", "data"); err != nil || got != m1 || last(api) != m1 {
		t.Fatalf("empty volume: stamped %q, err %v, now %q; want %q", got, err, last(api), m1)
	}
	if got, err := drv.EnsureVolumeIdmap(ctx, "node1", "data"); err != nil || got != "" {
		t.Fatalf("stamped volume touched again: %q, %v", got, err)
	}

	api, drv = setup(ct("app-1", m1))
	_ = api.SetVolumeConfig(ctx, "svc-node1", "zp", "node1", "data", incus.IdmapLastKey, "[other]")
	if got, err := drv.EnsureVolumeIdmap(ctx, "node1", "data"); err != nil || got != "" || last(api) != "[other]" {
		t.Fatalf("a set volume was changed: %q, %v, now %q", got, err, last(api))
	}

	api, drv = setup(incus.Instance{Name: "vm", Type: "virtual-machine", Location: "node1"})
	if got, err := drv.EnsureVolumeIdmap(ctx, "node1", "data"); err != nil || got != "" || last(api) != "" {
		t.Fatalf("VMs only: %q, %v, now %q", got, err, last(api))
	}

	_, drv = setup(ct("app-1", m1), ct("app-2", "[different]"))
	if _, err := drv.EnsureVolumeIdmap(ctx, "node1", "data"); err == nil {
		t.Fatal("containers with different maps: no error")
	}
}

// A replicated instance is the unit "instance/<name>": its snapshots go
// through the instance API, its pull and orphan copy through `incus copy`
// (stateless, boot.autostart pinned false), and with no pool configured (an
// instances-only service) no volume call is made at all.
func TestDriverInstanceUnits(t *testing.T) {
	api := fencetest.NewFakeIncus("node1", "node2")
	api.AddInstance("svc-node1", incus.Instance{Name: "vm", Location: "node1", Type: "virtual-machine"})
	api.AddInstance("svc-node2", incus.Instance{Name: "vm", Location: "node2", Type: "virtual-machine"})
	var calls []string
	drv := incus.New(incus.Options{ProjectPrefix: "svc", API: api,
		RunCLI: func(_ context.Context, name string, args ...string) ([]byte, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return nil, nil
		}})
	ctx := context.Background()
	if vs, err := drv.ListVolumes(ctx, "node1"); err != nil || !slices.Equal(vs, []string{"instance/vm"}) {
		t.Fatalf("ListVolumes = %v, %v; want [instance/vm] with no pool", vs, err)
	}
	if err := drv.SnapshotVolume(ctx, "node1", "instance/vm", "pagurus-7-20261026T120000000Z"); err != nil {
		t.Fatal(err)
	}
	if s, err := drv.VolumeSnapshots(ctx, "node1", "instance/vm"); err != nil || !slices.Equal(s, []string{"pagurus-7-20261026T120000000Z"}) {
		t.Fatalf("VolumeSnapshots = %v, %v", s, err)
	}
	if s, _ := drv.VolumeSnapshots(ctx, "node2", "instance/vm"); len(s) != 0 {
		t.Fatalf("node2's vm lists node1's snapshot: %v", s)
	}
	if err := drv.DeleteVolumeSnapshot(ctx, "node1", "instance/vm", "pagurus-7-20261026T120000000Z"); err != nil {
		t.Fatal(err)
	}
	if _, err := drv.VolumeSnapshots(ctx, "node1", "instance/nope"); !incus.IsNotFound(err) {
		t.Fatalf("a missing instance: err %v, want not found", err)
	}
	if err := drv.RefreshVolume(ctx, "node1", "node2", "instance/vm"); err != nil {
		t.Fatal(err)
	}
	if err := drv.CopyVolume(ctx, "node2", "instance/vm", "instance/vm-orphaned-7-20261026T120000000Z"); err != nil {
		t.Fatal(err)
	}
	if s, err := drv.EnsureVolumeIdmap(ctx, "node2", "instance/vm"); err != nil || s != "" {
		t.Fatalf("EnsureVolumeIdmap on an instance = %q, %v; want a no-op", s, err)
	}
	want := []string{
		"incus copy vm vm --project svc-node1 --target-project svc-node2 --refresh --stateless -c boot.autostart=false",
		"incus copy vm vm-orphaned-7-20261026T120000000Z --project svc-node2 --target node2 --stateless -c boot.autostart=false",
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("CLI calls:\n%s\nwant:\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
	}
}
