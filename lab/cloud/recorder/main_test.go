package main

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/apetrov-dev/pagurus/internal/backend/incus"
	"github.com/apetrov-dev/pagurus/internal/fence/fencetest"
)

func src(prefix, cgroups string) source {
	return incus.New(incus.Options{ProjectPrefix: prefix, CgroupRoot: cgroups, RunRoot: filepath.Join(cgroups, "no-run")})
}

func TestSampleSeesThisMembersContainers(t *testing.T) {
	cg := fencetest.FakeCgroupFS(t)
	cg.Run(t, "pg-a-node1", "web")
	cg.Run(t, "pg-a-node2", "other")
	r := sample("node1", map[string]source{"pg-a": src("pg-a", cg.Root), "pg-b": src("pg-b", cg.Root)})
	if !slices.Equal(r.Running["pg-a"], []string{"web"}) || len(r.Error) != 0 {
		t.Fatalf("running %v, errors %v", r.Running, r.Error)
	}
	if got, ok := r.Running["pg-b"]; !ok || len(got) != 0 {
		t.Fatalf("pg-b must be recorded as empty, got %v %v", got, ok)
	}
}

func TestSampleNeverReportsAFailedReadAsEmpty(t *testing.T) {
	r := sample("node1", map[string]source{"pg-a": src("pg-a", filepath.Join(t.TempDir(), "gone"))})
	if _, ok := r.Running["pg-a"]; ok || r.Error["pg-a"] == "" {
		t.Fatalf("running %v, errors %v", r.Running, r.Error)
	}
}

func TestSteal(t *testing.T) {
	n, ok := steal("cpu  1 2 3 4 5 6 7 8 9 10\ncpu0 0\n")
	if !ok || n != 8 {
		t.Fatalf("steal = %d %v, want 8", n, ok)
	}
	if _, ok := steal("cpu 1 2\n"); ok {
		t.Fatal("a short line was taken")
	}
}
