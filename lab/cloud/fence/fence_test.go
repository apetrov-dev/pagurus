package fence_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// run executes a fence script with a gcloud that prints status (or fails).
func run(t *testing.T, script, gcloud string) error {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gcloud"), []byte("#!/bin/sh\n"+gcloud+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := exec.Command("./"+script, "node1")
	c.Env = append(os.Environ(), "PATH="+bin+":/usr/bin:/bin")
	return c.Run()
}

func TestOnlyATerminatedVMIsOff(t *testing.T) {
	for gcloud, off := range map[string]bool{
		"echo TERMINATED":         true,
		"echo RUNNING":            false,
		"echo SUSPENDED":          false,
		"echo STOPPING":           false,
		"true":                    false, // no such instance
		"exit 1":                  false,
		"echo TERMINATED; exit 1": false,
	} {
		if err := run(t, "gce-is-off", gcloud); (err == nil) != off {
			t.Errorf("%q: err %v, want off=%v", gcloud, err, off)
		}
	}
}

func TestStopFailsLoudly(t *testing.T) {
	if run(t, "gce-off", `case "$*" in *list*) echo zone-a ;; *) exit 0 ;; esac`) != nil {
		t.Error("a successful stop failed")
	}
	for _, gcloud := range []string{"true", "exit 1", `case "$*" in *list*) echo zone-a ;; *) exit 1 ;; esac`} {
		if run(t, "gce-off", gcloud) == nil {
			t.Errorf("%q: reported success", gcloud)
		}
	}
}
