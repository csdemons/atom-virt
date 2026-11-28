// Package sysinfo answers small questions about the process privileges.
package sysinfo

import (
	"context"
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

// CommandRunner runs one command. It is a parameter rather than a global so the
// shutdown decision can be tested without systemd.
type CommandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

// HostShuttingDown tells a host shutdown apart from a restart of the panel.
// Both arrive as SIGTERM, and stopping the guests on `systemctl restart
// atom-virt` would turn every update into an outage.
func HostShuttingDown(ctx context.Context, run CommandRunner) bool {
	// A scheduled shutdown writes this file; it is the cheapest signal.
	if _, err := os.Stat("/run/systemd/shutdown/scheduled"); err == nil {
		return true
	}
	if run == nil {
		return false
	}
	// During a shutdown systemd activates shutdown.target. A restart of one unit
	// does not.
	_, err := run(ctx, "systemctl", "is-active", "--quiet", "shutdown.target")
	return err == nil
}
