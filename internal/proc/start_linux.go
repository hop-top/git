package proc

import (
	"fmt"
	"os"
	"strings"
)

// startTime is when pid started, in the kernel's own terms; ok is false when
// there is no such process, or only what is left of one.
func startTime(pid int) (string, bool) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", false
	}
	// "<pid> (<name>) <state> ...", where the name may hold anything.
	stat := string(data)
	fields := strings.Fields(stat[strings.LastIndexByte(stat, ')')+1:])
	if len(fields) < 20 || fields[0] == "Z" || fields[0] == "X" {
		return "", false
	}
	return fields[19], true
}
