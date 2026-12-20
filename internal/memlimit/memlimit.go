// Package memlimit makes the Go runtime respect the container's memory limit.
// It sets a soft limit (GOMEMLIMIT semantics) below the cgroup limit so the
// garbage collector works harder before the kernel kills the process.
package memlimit

import (
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
)

// MinHeadroom is the least room left between the soft and the hard limit,
// for memory the Go heap does not count (stacks, the kernel's socket buffers).
const MinHeadroom = 32 << 20

// Hard reads the cgroup memory limit under root (normally /sys/fs/cgroup):
// cgroup v2 memory.max, else cgroup v1 memory/memory.limit_in_bytes. ok is false
// when there is no limit or no file.
func Hard(root string) (bytes int64, ok bool) {
	for _, f := range []string{"memory.max", filepath.Join("memory", "memory.limit_in_bytes")} {
		raw, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			continue
		}
		v := strings.TrimSpace(string(raw))
		if v == "max" {
			return 0, false
		}
		n, err := strconv.ParseInt(v, 10, 64)
		// cgroup v1 writes a huge number for "no limit".
		if err != nil || n <= 0 || n >= math.MaxInt64/2 {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

// Soft is the soft limit for a hard limit: a fifth below it, and at least
// MinHeadroom below it.
func Soft(hard int64) int64 {
	room := max(hard/5, MinHeadroom)
	return max(hard-room, hard/2)
}

// Apply sets the runtime's soft limit from the cgroup limit under root. It
// only ever lowers the limit: a GOMEMLIMIT that is already lower stays. It
// returns the hard limit (0 when there is none) and the limit now in force.
func Apply(root string) (hard, soft int64) {
	current := debug.SetMemoryLimit(-1)
	hard, ok := Hard(root)
	if !ok {
		return 0, current
	}
	if s := Soft(hard); s < current {
		debug.SetMemoryLimit(s)
		return hard, s
	}
	return hard, current
}
