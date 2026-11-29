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
//
// Both arrive as SIGTERM, and stopping the guests on `systemctl restart
// atom-virt` would turn every update into an outage. Ordering matters here:
// systemd stops the units *before* it activates shutdown.target, so an active
// target is too late a signal. What is true at that moment is that the system
// is "stopping" and that a shutdown/reboot job is queued.
func HostShuttingDown(ctx context.Context, run CommandRunner) bool {
	// A scheduled shutdown writes this file; it is the cheapest signal.
	if _, err := os.Stat("/run/systemd/shutdown/scheduled"); err == nil {
		return true
	}
	if run == nil {
		return false
	}

	// is-system-running prints "stopping" while the machine goes down. It exits
	// non-zero for "degraded" and "maintenance", so the output is what counts.
	if out, _ := run(ctx, "systemctl", "is-system-running"); strings.TrimSpace(string(out)) == "stopping" {
		return true
	}

	// A queued job for one of the shutdown targets is the other reliable sign:
	// the target itself is not active yet.
	if out, _ := run(ctx, "systemctl", "list-jobs"); hasShutdownJob(string(out)) {
		return true
	}

	// Last resort, for the case where the target is already active.
	_, err := run(ctx, "systemctl", "is-active", "--quiet", "shutdown.target")
	return err == nil
}

// hasShutdownJob looks for a queued job that leads to power off.
func hasShutdownJob(jobs string) bool {
	for _, line := range strings.Split(jobs, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || !strings.Contains(line, " start") {
			continue
		}
		for _, target := range []string{"shutdown.target", "reboot.target", "poweroff.target", "halt.target", "kexec.target"} {
			if strings.Contains(line, target) {
				return true
			}
		}
	}
	return false
}
