package main

import (
	"os"
	"strconv"
	"strings"
)

// machineMemory is a figure of this machine's memory in bytes, 0 where it is not known: MemTotal, or MemAvailable, which is what
// new programs could have without swap.
func machineMemory(what string) int64 {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for line := range strings.Lines(string(raw)) {
		if f := strings.Fields(line); len(f) > 1 && f[0] == what+":" {
			kilobytes, _ := strconv.ParseInt(f[1], 10, 64)
			return kilobytes << 10
		}
	}
	return 0
}
