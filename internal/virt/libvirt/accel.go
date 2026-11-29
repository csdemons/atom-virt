package libvirt

import (
	"os"
	"strings"
)

// This file is deliberately free of cgo and syscall so the CPU check can be
// tested on any platform; only kvmUsable itself needs Linux.

// hasVirtualizationFlag reads the CPU flags line of /proc/cpuinfo. Without vmx
// (Intel) or svm (AMD) the kernel cannot run guests, even when /dev/kvm exists:
// that is the nested-VM case and the reason the panel falls back to TCG.
func hasVirtualizationFlag(cpuinfo string) bool {
	for _, line := range strings.Split(cpuinfo, "\n") {
		if !strings.HasPrefix(line, "flags") {
			continue
		}
		for _, flag := range strings.Fields(line) {
			if flag == "vmx" || flag == "svm" {
				return true
			}
		}
	}
	return false
}

// cpuHasVirtualization reads the host's cpuinfo.
func cpuHasVirtualization() bool {
	raw, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return false
	}
	return hasVirtualizationFlag(string(raw))
}
