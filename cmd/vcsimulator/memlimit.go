package main

import (
	"fmt"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
)

// goMemoryShare is how much of the container's memory limit the Go runtime
// is told to keep its own memory under. The rest is for what the runtime
// does not count or cannot give back in time: goroutine stacks in flight,
// the kernel's accounting of page cache and sockets, and the garbage of a
// collection that is still running.
const goMemoryShare = 85

// goMemoryLimit is the soft memory limit to give the Go runtime, in bytes,
// or 0 to leave the runtime as it is. setting is the -go-memory-limit
// value: "auto" (or nothing) takes goMemoryShare percent of the container's
// limit, and nothing when there is no container limit or GOMEMLIMIT already
// set one; "off" never sets one; a size such as 1536MiB, 2GiB or a number
// of bytes is used as it is.
func goMemoryLimit(setting string, container int64, goMemLimitEnv string) (int64, error) {
	switch strings.ToLower(strings.TrimSpace(setting)) {
	case "", "auto":
		if container <= 0 || goMemLimitEnv != "" {
			return 0, nil
		}
		return container / 100 * goMemoryShare, nil
	case "off":
		return 0, nil
	}
	n, err := parseBytes(setting)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("-go-memory-limit must be auto, off or a size such as 1536MiB or 2GiB, not %q", setting)
	}
	return n, nil
}

// parseBytes reads a size the way GOMEMLIMIT is written: a number of bytes,
// optionally with the unit B, KiB, MiB, GiB or TiB.
func parseBytes(s string) (int64, error) {
	s = strings.TrimSpace(s)
	shift := 0
	for unit, by := range map[string]int{"KiB": 10, "MiB": 20, "GiB": 30, "TiB": 40} {
		if rest, ok := strings.CutSuffix(s, unit); ok {
			s, shift = rest, by
			break
		}
	}
	if shift == 0 {
		s = strings.TrimSuffix(s, "B")
	}
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0, err
	}
	// a negative number is refused here: shifted, it can wrap to a positive one
	if n <= 0 {
		return 0, fmt.Errorf("size must be positive")
	}
	if n > (1<<62)>>shift {
		return 0, fmt.Errorf("size too large")
	}
	return n << shift, nil
}

// applyGoMemoryLimit sets the Go runtime's soft memory limit from the
// setting and the container's limit, and says in one line what it did, or
// "" when it left the runtime alone.
func applyGoMemoryLimit(setting string, container int64) (string, error) {
	limit, err := goMemoryLimit(setting, container, os.Getenv("GOMEMLIMIT"))
	if err != nil || limit == 0 {
		return "", err
	}
	debug.SetMemoryLimit(limit)
	const mib = 1 << 20
	if container > 0 {
		return fmt.Sprintf("Go memory limit %d MiB (the container's limit is %d MiB)", limit/mib, container/mib), nil
	}
	return fmt.Sprintf("Go memory limit %d MiB", limit/mib), nil
}
