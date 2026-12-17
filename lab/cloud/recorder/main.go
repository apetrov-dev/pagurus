// The chaos harness's ground-truth recorder: it writes what runs on this host to
// a local file, asking neither incusd nor the network, so a partitioned member
// is still seen.
//
//	recorder -member node1 -prefixes pg-whoami,pg-ledger -out /var/tmp/truth.jsonl
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/apetrov-dev/pagurus/internal/backend/incus"
)

// Record is one line of the recording. A sample has Running or Error for every
// prefix: a failed read must never look like "nothing running".
type Record struct {
	Real int64 `json:"real_ns"`
	Mono int64 `json:"mono_ns"`
	// Boot advances while the host is suspended and Mono doesn't.
	Boot    int64               `json:"boot_ns"`
	Running map[string][]string `json:"running,omitempty"`
	Error   map[string]string   `json:"error,omitempty"`
	// Chrony is `chronyc -c tracking` as it came, for the checker's error bars.
	Chrony string `json:"chrony,omitempty"`
	// Steal is the steal field of /proc/stat's cpu line, in clock ticks since boot.
	Steal *uint64 `json:"steal_ticks,omitempty"`
}

type source interface {
	LocalRunning(member string) ([]string, error)
}

func clock(id int32) int64 {
	var t unix.Timespec
	if err := unix.ClockGettime(id, &t); err != nil {
		panic(err)
	}
	return t.Nano()
}

func now() Record {
	return Record{Real: clock(unix.CLOCK_REALTIME), Mono: clock(unix.CLOCK_MONOTONIC), Boot: clock(unix.CLOCK_BOOTTIME)}
}

func sample(member string, sources map[string]source) Record {
	r := now()
	r.Running, r.Error = map[string][]string{}, map[string]string{}
	for prefix, s := range sources {
		names, err := s.LocalRunning(member)
		if err != nil {
			r.Error[prefix] = err.Error()
			continue
		}
		r.Running[prefix] = append([]string{}, names...)
	}
	return r
}

func steal(stat string) (uint64, bool) {
	line, _, _ := strings.Cut(stat, "\n")
	f := strings.Fields(line)
	if len(f) < 9 || f[0] != "cpu" {
		return 0, false
	}
	n, err := strconv.ParseUint(f[8], 10, 64)
	return n, err == nil
}

func health(ctx context.Context) Record {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "chronyc", "-c", "tracking").Output()
	r := now()
	r.Chrony = strings.TrimSpace(string(out))
	if err != nil {
		r.Error = map[string]string{"chrony": err.Error()}
	}
	if b, err := os.ReadFile("/proc/stat"); err == nil {
		if n, ok := steal(string(b)); ok {
			r.Steal = &n
		}
	}
	return r
}

func write(w io.Writer, r Record) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n')) // one write per line: a crash loses whole lines
	return err
}

func record(ctx context.Context, f *os.File, member string, sources map[string]source, every time.Duration) error {
	tick := time.NewTicker(every)
	defer tick.Stop()
	// chronyc and fsync can block, so neither runs in the sampling loop.
	healthc := make(chan Record)
	syncErr := make(chan error, 1)
	go func() {
		for {
			select {
			case healthc <- health(ctx):
			case <-ctx.Done():
				return
			}
			select {
			case <-time.After(10 * time.Second):
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		// a hard reset is one of the faults: keep at most a second in the page cache
		for {
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
				return
			}
			if err := f.Sync(); err != nil {
				syncErr <- err
				return
			}
		}
	}()
	for {
		var r Record
		select {
		case <-ctx.Done():
			return f.Sync()
		case err := <-syncErr:
			return err
		case r = <-healthc:
		case <-tick.C:
			r = sample(member, sources)
		}
		if err := write(f, r); err != nil {
			return err
		}
	}
}

func run() error {
	member := flag.String("member", "", "this host's member name")
	prefixes := flag.String("prefixes", "", "project prefixes to watch, comma separated")
	out := flag.String("out", "", "file to append to")
	every := flag.Duration("every", 100*time.Millisecond, "sampling interval")
	cgroups := flag.String("cgroup-root", "", "cgroup2 mount (default /sys/fs/cgroup)")
	runRoot := flag.String("run-root", "", "Incus run directory (default /run/incus)")
	flag.Parse()
	if *member == "" || *prefixes == "" || *out == "" || *every <= 0 {
		return errors.New("-member, -prefixes, -out and a positive -every are required")
	}
	sources := map[string]source{}
	for _, p := range strings.Split(*prefixes, ",") {
		sources[p] = incus.New(incus.Options{ProjectPrefix: p, CgroupRoot: *cgroups, RunRoot: *runRoot})
	}
	f, err := os.OpenFile(*out, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return record(ctx, f, *member, sources, *every)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "recorder:", err)
		os.Exit(1)
	}
}
