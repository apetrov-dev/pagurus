package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/apetrov-dev/pagurus/lab/cloud/record"
)

// 1 ms of clock error
const tracking = "A,b,3,1,0.001,0,0,0,0,0,0,0,1,Normal"

// rec writes one sample per step ('1' running, '0' not, 'e' unreadable,
// '_' no sample), 100 ms apart from start.
func rec(t *testing.T, start time.Duration, steps string) recording {
	t.Helper()
	b := &strings.Builder{}
	enc := json.NewEncoder(b)
	enc.Encode(record.Record{Chrony: tracking})
	for i, s := range steps {
		at := int64(start + time.Duration(i)*100*time.Millisecond)
		x := record.Record{Real: at, Mono: at, Boot: at, Running: map[string][]string{"p": {}}}
		switch s {
		case '1':
			x.Running["p"] = []string{"web"}
		case 'e':
			x.Running, x.Error = nil, map[string]string{"p": "denied"}
		case '_':
			continue
		}
		enc.Encode(x)
	}
	r, err := read("m", strings.NewReader(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestOverlaps(t *testing.T) {
	for name, c := range map[string]struct {
		a, b    string
		start   time.Duration
		n       int
		certain bool
	}{
		"planted":            {a: "01111110", b: "00111000", n: 1, certain: true},
		"handover":           {a: "1111000000", b: "0000000111"},
		"within clock error": {a: "11110000", b: "00001111", n: 1},
	} {
		got := overlaps([]recording{rec(t, c.start, c.a), rec(t, c.start, c.b)})
		if len(got) != c.n || (c.n > 0 && got[0].certain != c.certain) {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestSilenceAndReadErrorsAreUnknown(t *testing.T) {
	for _, steps := range []string{"00" + strings.Repeat("_", 15) + "00", "00e00"} {
		if r := rec(t, 0, steps); len(r.unknown) != 1 {
			t.Errorf("%q: unknown %v", steps, r.unknown)
		}
	}
}

// A host that is reset leaves "running" as its last word. What another member
// runs while it is down is not an overlap.
func TestAResetHostStopsCountingAsRunning(t *testing.T) {
	a := rec(t, 0, "111"+strings.Repeat("_", 30)+"00")
	b := rec(t, 0, "000000000011111111110000000000000000")
	if got := overlaps([]recording{a, b}); len(got) != 0 || len(a.unknown) != 1 {
		t.Fatalf("overlaps %+v, unknown %v", got, a.unknown)
	}
}

func TestNothingToJudge(t *testing.T) {
	if _, err := read("m", strings.NewReader("")); err == nil {
		t.Fatal("an empty recording was accepted")
	}
}

func TestErrorBoundIsLocalInTime(t *testing.T) {
	s := int64(time.Second)
	a := recording{member: "a", err: 60 * s, errs: []errAt{{0, 60 * s}, {100 * s, 1000}},
		running: map[string][]span{"w": {{100 * s, 105 * s}}}}
	b := recording{member: "b", err: 1000, errs: []errAt{{100 * s, 1000}},
		running: map[string][]span{"w": {{103 * s, 110 * s}}}}
	got := overlaps([]recording{a, b})
	if len(got) != 1 || !got[0].certain {
		t.Fatalf("a 2 s overlap long after a's bad minute must be certain, got %+v", got)
	}
}
