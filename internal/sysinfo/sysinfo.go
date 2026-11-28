// Package sysinfo answers small questions about the process privileges.
package sysinfo

import (
	"os"
	"strconv"
	"strings"
)

// CapNetAdminBit is CAP_NET_ADMIN in the kernel capability bitmap.
const CapNetAdminBit = 12

// NetAdmin reports whether the process may change host networking: root, or a
// service that was granted CAP_NET_ADMIN (as the packaged unit does).
func NetAdmin() bool {
	if os.Geteuid() == 0 {
		return true
	}
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return false
	}
	mask, ok := capEff(string(raw))
	if !ok {
		return false
	}
	return mask&(1<<CapNetAdminBit) != 0
}

// capEff extracts the effective capability bitmap from /proc/self/status.
func capEff(status string) (uint64, bool) {
	for _, line := range strings.Split(status, "\n") {
		if !strings.HasPrefix(line, "CapEff:") {
			continue
		}
		value := strings.TrimSpace(strings.TrimPrefix(line, "CapEff:"))
		mask, err := strconv.ParseUint(value, 16, 64)
		if err != nil {
			return 0, false
		}
		return mask, true
	}
	return 0, false
}
