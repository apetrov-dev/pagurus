// Package record is the line format of the chaos harness's ground-truth recording.
package record

// Record is one line of a recording. A sample has Running or Error for every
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
