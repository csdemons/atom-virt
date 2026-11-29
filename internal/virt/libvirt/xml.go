package libvirt

import (
	"encoding/xml"
	"fmt"
	"strings"

	"atom-virt/internal/hostpci"
	"atom-virt/internal/virt"
)

// This file holds the domain XML renderer. It has no cgo and no libvirt
// dependency on purpose: the shape of the XML is where most mistakes happen, so
// it must be testable on any machine, not only on a KVM host.

func esc(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

// buildDomainXML renders the domain definition for a new machine.
func buildDomainXML(spec virt.Spec) string {
	return buildDomainXMLWithType(spec, "kvm")
}

// buildDomainXMLWithType renders the domain with an explicit libvirt domain
// type: "kvm" for hardware acceleration, "qemu" for pure emulation.
func buildDomainXMLWithType(spec virt.Spec, domainType string) string {
	if domainType == "" {
		domainType = "kvm"
	}
	efi := spec.Firmware == virt.FirmwareEFI || spec.SecureBoot

	var b strings.Builder
	fmt.Fprintf(&b, "<domain type='%s'>\n", domainType)
	fmt.Fprintf(&b, "  <name>%s</name>\n", esc(spec.Name))
	fmt.Fprintf(&b, "  <memory unit='MiB'>%d</memory>\n", spec.MemoryMiB)
	fmt.Fprintf(&b, "  <currentMemory unit='MiB'>%d</currentMemory>\n", spec.MemoryMiB)
	if spec.MaxMemoryMiB > spec.MemoryMiB {
		// The ceiling for hot-plug. It reserves nothing by itself, but without it
		// libvirt refuses to grow a running guest.
		fmt.Fprintf(&b, "  <maxMemory slots='16' unit='MiB'>%d</maxMemory>\n", spec.MaxMemoryMiB)
	}
	if spec.HugePages {
		// The host must have hugepages reserved; without them the domain fails
		// to start rather than silently using normal pages.
		b.WriteString("  <memoryBacking>\n    <hugepages/>\n  </memoryBacking>\n")
	}

	// Pin the vCPU set when asked: placement=static plus explicit vcpupin keeps
	// the mapping visible in the XML instead of leaving it to libvirt's default.
	var pinned []int
	if spec.PinCPUs != "" {
		pinned, _ = virt.ParseCPUSet(spec.PinCPUs)
	}
	if len(pinned) > 0 {
		fmt.Fprintf(&b, "  <vcpu placement='static' cpuset='%s'>%d</vcpu>\n", esc(virt.CPUSetString(pinned)), spec.VCPUs)
	} else if spec.MaxVCPUs > spec.VCPUs {
		// current is what the guest starts with; the element text is the ceiling
		// QEMU may hot-add up to.
		fmt.Fprintf(&b, "  <vcpu placement='static' current='%d'>%d</vcpu>\n", spec.VCPUs, spec.MaxVCPUs)
	} else {
		fmt.Fprintf(&b, "  <vcpu placement='static'>%d</vcpu>\n", spec.VCPUs)
	}
	// cputune carries two different things: where the vCPUs run (pinning) and how
	// much they may use (quota). Both live in the same element, so it is emitted
	// when either is set.
	if len(pinned) > 0 || spec.CPUQuotaPercent > 0 {
		b.WriteString("  <cputune>\n")
		for i := 0; i < spec.VCPUs && len(pinned) > 0; i++ {
			fmt.Fprintf(&b, "    <vcpupin vcpu='%d' cpuset='%d'/>\n", i, pinned[i%len(pinned)])
		}
		if spec.CPUQuotaPercent > 0 {
			// A quote of one core over a 100 ms period: 50% is half a core.
			quota := 1000 * spec.CPUQuotaPercent
			fmt.Fprintf(&b, "    <quota>%d</quota>\n    <period>100000</period>\n", quota)
		}
		b.WriteString("  </cputune>\n")
	}
	if spec.MemHardLimitMiB > 0 {
		fmt.Fprintf(&b, "  <memtune>\n    <hard_limit unit='MiB'>%d</hard_limit>\n  </memtune>\n", spec.MemHardLimitMiB)
	}
	if spec.NUMANode != "" {
		fmt.Fprintf(&b, "  <numatune>\n    <memory mode='strict' nodeset='%s'/>\n  </numatune>\n", esc(spec.NUMANode))
	}

	if efi {
		// firmware='efi' lets libvirt pick OVMF from its firmware descriptors,
		// so the paths stay out of our code and keep working after a package
		// update renames the files.
		b.WriteString("  <os firmware='efi'>\n")
		b.WriteString("    <type arch='x86_64' machine='q35'>hvm</type>\n")
		if spec.NVRAMPath != "" {
			// Our own variable store instead of libvirt's root-owned one: the
			// panel can then back it up and restore it without privileges.
			fmt.Fprintf(&b, "    <nvram>%s</nvram>\n", esc(spec.NVRAMPath))
		}
		if spec.SecureBoot {
			b.WriteString("    <firmware>\n      <feature enabled='yes' name='secure-boot'/>\n    </firmware>\n")
		}
	} else {
		b.WriteString("  <os>\n    <type arch='x86_64' machine='q35'>hvm</type>\n")
	}
	b.WriteString("    <boot dev='hd'/>\n")
	if spec.ISO != "" {
		// Disk first, CD-ROM second: an empty disk falls through to the ISO, and
		// an installed guest boots straight from the disk with the ISO still
		// attached. The boot menu gives a way to override that by hand.
		b.WriteString("    <boot dev='cdrom'/>\n")
		b.WriteString("    <bootmenu enable='yes' timeout='3000'/>\n")
	}
	b.WriteString("  </os>\n")

	b.WriteString("  <features>\n    <acpi/>\n    <apic/>\n")
	if spec.SecureBoot {
		// OVMF needs SMM to enforce secure boot; without it the firmware
		// silently falls back to insecure mode and the setting lies.
		b.WriteString("    <smm state='on'/>\n")
	}
	b.WriteString("  </features>\n")

	// host-model, never host-passthrough: passthrough pins the domain to this
	// exact CPU and makes live migration to another node impossible later.
	b.WriteString("  <cpu mode='host-model'/>\n")
	b.WriteString("  <clock offset='utc'/>\n")
	b.WriteString("  <on_poweroff>destroy</on_poweroff>\n")
	b.WriteString("  <on_reboot>restart</on_reboot>\n")
	b.WriteString("  <on_crash>destroy</on_crash>\n")
	b.WriteString("  <devices>\n")

	fmt.Fprintf(&b, "    <disk type='file' device='disk'>\n")
	fmt.Fprintf(&b, "      <driver name='qemu' type='%s' cache='none' io='native' discard='unmap'/>\n", esc(spec.DiskFormat))
	fmt.Fprintf(&b, "      <source file='%s'/>\n", esc(spec.DiskPath))
	b.WriteString("      <target dev='vda' bus='virtio'/>\n    </disk>\n")

	// Data disks follow the boot disk: vdb, vdc, ... in the order given.
	for i, disk := range spec.ExtraDisks {
		target := disk.Target
		if target == "" {
			target = fmt.Sprintf("vd%s", string(rune('b'+i)))
		}
		format := disk.Format
		if format == "" {
			format = "qcow2"
		}
		fmt.Fprintf(&b, "    <disk type='file' device='disk'>\n")
		fmt.Fprintf(&b, "      <driver name='qemu' type='%s' cache='none' io='native' discard='unmap'/>\n", esc(format))
		fmt.Fprintf(&b, "      <source file='%s'/>\n", esc(disk.Path))
		fmt.Fprintf(&b, "      <target dev='%s' bus='virtio'/>\n    </disk>\n", esc(target))
	}

	if spec.ISO != "" {
		b.WriteString("    <disk type='file' device='cdrom'>\n")
		b.WriteString("      <driver name='qemu' type='raw'/>\n")
		fmt.Fprintf(&b, "      <source file='%s'/>\n", esc(spec.ISO))
		b.WriteString("      <target dev='sda' bus='sata'/>\n      <readonly/>\n    </disk>\n")
	}

	network := spec.Network
	if network == "" && spec.Bridge == "" {
		network = "default"
	}
	switch {
	case spec.NoNetwork:
		// No interface element at all: the machine has no way onto any network.
	case network != "":
		b.WriteString("    <interface type='network'>\n")
		fmt.Fprintf(&b, "      <source network='%s'/>\n", esc(network))
		b.WriteString("      <model type='virtio'/>\n")
		if spec.MAC != "" {
			fmt.Fprintf(&b, "      <mac address='%s'/>\n", esc(spec.MAC))
		}
		b.WriteString("    </interface>\n")
	default:
		b.WriteString("    <interface type='bridge'>\n")
		fmt.Fprintf(&b, "      <source bridge='%s'/>\n", esc(spec.Bridge))
		b.WriteString("      <model type='virtio'/>\n")
		if spec.MAC != "" {
			fmt.Fprintf(&b, "      <mac address='%s'/>\n", esc(spec.MAC))
		}
		b.WriteString("    </interface>\n")
	}

	// Additional network cards, in the order given.
	for _, nic := range spec.ExtraInterfaces {
		kind := "network"
		if nic.Network == "" {
			kind = "bridge"
		}
		fmt.Fprintf(&b, "    <interface type='%s'>\n", kind)
		if kind == "network" {
			fmt.Fprintf(&b, "      <source network='%s'/>\n", esc(nic.Network))
		} else {
			fmt.Fprintf(&b, "      <source bridge='%s'/>\n", esc(nic.Bridge))
		}
		b.WriteString("      <model type='virtio'/>\n")
		if nic.MAC != "" {
			fmt.Fprintf(&b, "      <mac address='%s'/>\n", esc(nic.MAC))
		}
		b.WriteString("    </interface>\n")
	}

	// VNC listens on loopback only: the console is meant to be reached through
	// atom-virt's websocket proxy, not directly.
	b.WriteString("    <graphics type='vnc' port='-1' autoport='yes' listen='127.0.0.1'>\n")
	b.WriteString("      <listen type='address' address='127.0.0.1'/>\n    </graphics>\n")
	b.WriteString("    <video>\n      <model type='qxl'/>\n    </video>\n")
	b.WriteString("    <console type='pty'>\n      <target type='serial' port='0'/>\n    </console>\n")
	b.WriteString("    <channel type='unix'>\n      <target type='virtio' name='org.qemu.guest_agent.0'/>\n    </channel>\n")
	if spec.TPM {
		// swtpm-backed emulated TPM 2.0: what Windows 11 and measured boot want.
		if spec.TPMSourceDir == "" {
			b.WriteString("    <tpm model='tpm-crb'>\n      <backend type='emulator' version='2.0'/>\n    </tpm>\n")
		} else {
			// State in our data directory, for the same reason as NVRAM: it has
			// to be readable by the service to get into a backup.
			b.WriteString("    <tpm model='tpm-crb'>\n      <backend type='emulator' version='2.0'>\n")
			fmt.Fprintf(&b, "        <source dir='%s'/>\n", esc(spec.TPMSourceDir))
			b.WriteString("      </backend>\n    </tpm>\n")
		}
	}
	// PCI passthrough: the device is detached from the host driver and handed to
	// the guest. managed='yes' lets libvirt take care of the detach/reattach.
	for _, address := range spec.HostDevices {
		domain, bus, slot, function, err := hostpci.ParseAddress(address)
		if err != nil {
			continue // validation happens before this point
		}
		b.WriteString("    <hostdev mode='subsystem' type='pci' managed='yes'>\n")
		b.WriteString("      <source>\n")
		fmt.Fprintf(&b, "        <address domain='%s' bus='%s' slot='%s' function='%s'/>\n",
			domain, bus, slot, function)
		b.WriteString("      </source>\n    </hostdev>\n")
	}

	b.WriteString("    <memballoon model='virtio'/>\n")
	b.WriteString("    <rng model='virtio'>\n      <backend model='random'>/dev/urandom</backend>\n    </rng>\n")
	b.WriteString("  </devices>\n</domain>\n")
	return b.String()
}
