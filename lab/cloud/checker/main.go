// The chaos harness's overlap oracle: did two members ever run the same
// project's workload at once?
//
//	checker node1=truth-node1.jsonl node2=truth-node2.jsonl ...
//
// Exit 1: a certain overlap. Exit 2: the recordings can't be judged.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/apetrov-dev/pagurus/lab/cloud/record"
)

// maxGap is how long a recording may be silent before it counts as unknown.
const maxGap = time.Second

type span struct{ from, to int64 } // CLOCK_REALTIME, ns

type errAt struct{ at, err int64 }

// errNear is the clock error that applies to [from,to]: the worst bound of the
// chrony samples within 20 s of it (a clock that was wrong a minute earlier, right
// after a reboot, says nothing about now); with none nearby, the run's worst.
func (r recording) errNear(from, to int64) int64 {
	const reach = int64(20 * time.Second)
	e, found := int64(0), false
	for _, s := range r.errs {
		if s.at >= from-reach && s.at <= to+reach {
			e, found = max(e, s.err), true
		}
	}
	if !found {
		return r.err
	}
	return e
}

type recording struct {
	member  string
	running map[string][]span // by prefix
	unknown []span
	err     int64   // the worst clock error bound of the run, ns
	errs    []errAt // the bound at each chrony sample
	samples int
}

// clockError is chrony's bound on the offset from true time.
func clockError(tracking string) (int64, bool) {
	f := strings.Split(tracking, ",")
	if len(f) < 12 {
		return 0, false
	}
	var v [3]float64
	for i, n := range []int{4, 10, 11} { // system time offset, root delay, root dispersion
		x, err := strconv.ParseFloat(f[n], 64)
		if err != nil {
			return 0, false
		}
		v[i] = x
	}
	return int64((math.Abs(v[0]) + v[1]/2 + v[2]) * 1e9), true
}

func read(member string, r io.Reader) (recording, error) {
	out := recording{member: member, running: map[string][]span{}}
	open := map[string]int64{}
	var last record.Record
	clocked := false
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var x record.Record
		if err := json.Unmarshal(sc.Bytes(), &x); err != nil {
			// torn by a hard reset; what follows the reboot is still good
			out.unknown = append(out.unknown, span{last.Real, last.Real + int64(maxGap)})
			continue
		}
		if e, ok := clockError(x.Chrony); ok {
			out.err, clocked = max(out.err, e), true
			out.errs = append(out.errs, errAt{x.Real, e})
		}
		if x.Chrony != "" || (x.Running == nil && len(x.Error) == 0) || x.Error["chrony"] != "" {
			continue
		}
		if out.samples > 0 {
			// mono is immune to clock steps; it restarts on a reboot
			d := x.Mono - last.Mono
			if d < 0 {
				d = x.Real - last.Real
			}
			if d > int64(maxGap) || x.Boot-last.Boot > d+int64(maxGap) {
				out.unknown = append(out.unknown, span{last.Real, x.Real})
				// nothing is known to have run across it: a reset host must
				// not count as running until it reports again
				for p, from := range open {
					out.running[p] = append(out.running[p], span{from, last.Real})
					delete(open, p)
				}
			}
		}
		if len(x.Error) > 0 {
			out.unknown = append(out.unknown, span{x.Real, x.Real + int64(maxGap)})
		}
		for p, names := range x.Running {
			from, on := open[p]
			switch {
			case len(names) > 0 && !on:
				open[p] = x.Real
			case len(names) == 0 && on:
				out.running[p] = append(out.running[p], span{from, x.Real})
				delete(open, p)
			}
		}
		last, out.samples = x, out.samples+1
	}
	for p, from := range open {
		out.running[p] = append(out.running[p], span{from, last.Real})
	}
	if err := sc.Err(); err != nil {
		return out, err
	}
	if out.samples == 0 {
		return out, fmt.Errorf("%s: no samples", member)
	}
	if !clocked {
		return out, fmt.Errorf("%s: no clock reading", member)
	}
	return out, nil
}

type overlap struct {
	prefix, a, b string
	at           span
	certain      bool
}

// overlaps compares every pair of members. An overlap is certain if it remains
// with both clocks wrong by their bounds, possible if only some error allows it.
func overlaps(rs []recording) []overlap {
	var out []overlap
	for i, a := range rs {
		for _, b := range rs[i+1:] {
			for prefix, as := range a.running {
				for _, x := range as {
					for _, y := range b.running[prefix] {
						at := span{max(x.from, y.from), min(x.to, y.to)}
						slack := a.errNear(at.from, at.to) + b.errNear(at.from, at.to)
						if d := at.to - at.from; d > -slack {
							out = append(out, overlap{prefix, a.member, b.member, at, d > slack})
						}
					}
				}
			}
		}
	}
	slices.SortFunc(out, func(x, y overlap) int { return int((x.at.from - y.at.from) / 1000) })
	return out
}

func stamp(ns int64) string { return time.Unix(0, ns).UTC().Format("15:04:05.000") }

func main() {
	var rs []recording
	for _, arg := range os.Args[1:] {
		member, path, ok := strings.Cut(arg, "=")
		f, err := os.Open(path)
		if !ok || err != nil {
			fmt.Fprintln(os.Stderr, "checker: want member=file:", arg, err)
			os.Exit(2)
		}
		r, err := read(member, f)
		f.Close()
		if err != nil {
			fmt.Fprintln(os.Stderr, "checker:", err)
			os.Exit(2)
		}
		rs = append(rs, r)
	}
	if len(rs) < 2 {
		fmt.Fprintln(os.Stderr, "checker: need at least two recordings")
		os.Exit(2)
	}
	for _, r := range rs {
		fmt.Printf("%s: %d samples, clock error <= %s\n", r.member, r.samples, time.Duration(r.err))
		for _, u := range r.unknown {
			to := "end"
			if u.to != math.MaxInt64 {
				to = stamp(u.to)
			}
			fmt.Printf("UNKNOWN %s %s..%s\n", r.member, stamp(u.from), to)
		}
	}
	certain, possible := 0, 0
	for _, o := range overlaps(rs) {
		kind := "POSSIBLE"
		if o.certain {
			kind, certain = "OVERLAP", certain+1
		} else {
			possible++
		}
		fmt.Printf("%s %s %s+%s from %s for %s\n", kind, o.prefix, o.a, o.b, stamp(o.at.from), time.Duration(max(0, o.at.to-o.at.from)))
	}
	fmt.Printf("checker: %d certain overlaps, %d possible\n", certain, possible)
	if certain > 0 {
		os.Exit(1)
	}
}
