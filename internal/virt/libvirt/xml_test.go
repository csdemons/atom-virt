package libvirt

import (
	"fmt"
	"strings"
	"testing"

	"atom-virt/internal/virt"
)

func baseSpec() virt.Spec {
	return virt.Spec{
		Name:       "web-01",
		MemoryMiB:  2048,
		VCPUs:      2,
		DiskPath:   "/var/lib/atom-virt/disks/web-01.qcow2",
		DiskFormat: "qcow2",
		Network:    "default",
	}
}

func TestBuildDomainXMLBIOS(t *testing.T) {
	xml := buildDomainXML(baseSpec())

	if strings.Contains(xml, "firmware='efi'") {
		t.Fatal("a default spec must use BIOS")
	}
	if strings.Contains(xml, "<smm") {
		t.Fatal("BIOS machines must not enable SMM")
	}
	if strings.Contains(xml, "<tpm") {
		t.Fatal("no TPM was asked for")
	}
	if !strings.Contains(xml, "machine='q35'") {
		t.Fatal("q35 is required for the rest of the features")
	}
	if !strings.Contains(xml, "name='org.qemu.guest_agent.0'") {
		t.Fatal("the guest agent channel is missing")
	}
}

func TestBuildDomainXMLEFI(t *testing.T) {
	spec := baseSpec()
	spec.Firmware = virt.FirmwareEFI
	xml := buildDomainXML(spec)

	if !strings.Contains(xml, "firmware='efi'") {
		t.Fatalf("EFI firmware was not requested:\n%s", xml)
	}
	if strings.Contains(xml, "secure-boot") {
		t.Fatal("secure boot must not be enabled unless asked")
	}
	if strings.Contains(xml, "<smm") {
		t.Fatal("SMM belongs to secure boot, not to plain EFI")
	}
}

func TestBuildDomainXMLSecureBoot(t *testing.T) {
	spec := baseSpec()
	spec.Firmware = virt.FirmwareEFI
	spec.SecureBoot = true
	xml := buildDomainXML(spec)

	for _, want := range []string{
		"firmware='efi'",
		"<feature enabled='yes' name='secure-boot'/>",
		"<smm state='on'/>",
	} {
		if !strings.Contains(xml, want) {
			t.Fatalf("missing %q in:\n%s", want, xml)
		}
	}
}

func TestSecureBootImpliesEFI(t *testing.T) {
	spec := baseSpec()
	spec.SecureBoot = true // no Firmware set
	xml := buildDomainXML(spec)

	if !strings.Contains(xml, "firmware='efi'") {
		t.Fatalf("secure boot without EFI would be a lie:\n%s", xml)
	}
}

func TestBuildDomainXMLTPM(t *testing.T) {
	spec := baseSpec()
	spec.TPM = true
	xml := buildDomainXML(spec)

	if !strings.Contains(xml, "<tpm model='tpm-crb'>") {
		t.Fatalf("the TPM device is missing:\n%s", xml)
	}
	if !strings.Contains(xml, "<backend type='emulator' version='2.0'/>") {
		t.Fatalf("the TPM backend is not an emulated 2.0 device:\n%s", xml)
	}
}

func TestBuildDomainXMLPinning(t *testing.T) {
	spec := baseSpec()
	spec.VCPUs = 4
	spec.PinCPUs = "2-5"
	xml := buildDomainXML(spec)

	if !strings.Contains(xml, "<vcpu placement='static' cpuset='2,3,4,5'>4</vcpu>") {
		t.Fatalf("the vcpu set was not pinned:\n%s", xml)
	}
	for i, cpu := range []string{"2", "3", "4", "5"} {
		want := fmt.Sprintf("<vcpupin vcpu='%d' cpuset='%s'/>", i, cpu)
		if !strings.Contains(xml, want) {
			t.Fatalf("missing %q in:\n%s", want, xml)
		}
	}
}

func TestBuildDomainXMLPinningWrapsAround(t *testing.T) {
	spec := baseSpec()
	spec.VCPUs = 5
	spec.PinCPUs = "0-1"
	xml := buildDomainXML(spec)

	// 5 vCPUs over 2 CPUs: the assignment has to cycle.
	for i, cpu := range []string{"0", "1", "0", "1", "0"} {
		want := fmt.Sprintf("<vcpupin vcpu='%d' cpuset='%s'/>", i, cpu)
		if !strings.Contains(xml, want) {
			t.Fatalf("missing %q in:\n%s", want, xml)
		}
	}
}

func TestBuildDomainXMLNoPinningByDefault(t *testing.T) {
	xml := buildDomainXML(baseSpec())
	if strings.Contains(xml, "<cputune>") {
		t.Fatal("without a pin set there must be no cputune")
	}
	if strings.Contains(xml, "cpuset=") {
		t.Fatal("a default machine must be free to float across CPUs")
	}
}

func TestBuildDomainXMLHugePagesAndNUMA(t *testing.T) {
	spec := baseSpec()
	spec.HugePages = true
	spec.NUMANode = "1"
	xml := buildDomainXML(spec)

	if !strings.Contains(xml, "<memoryBacking>") || !strings.Contains(xml, "<hugepages/>") {
		t.Fatalf("hugepages were not requested:\n%s", xml)
	}
	if !strings.Contains(xml, "<numatune>") || !strings.Contains(xml, "mode='strict' nodeset='1'") {
		t.Fatalf("numa node was not pinned:\n%s", xml)
	}
}

func TestBuildDomainXMLNoNetwork(t *testing.T) {
	spec := baseSpec()
	spec.Network = "production"
	spec.NoNetwork = true
	xml := buildDomainXML(spec)

	if strings.Contains(xml, "<interface") {
		t.Fatalf("a verification machine must have no interface:\n%s", xml)
	}
	if strings.Contains(xml, "production") {
		t.Fatalf("the production network leaked into the verification domain:\n%s", xml)
	}
}

func TestBuildDomainXMLExtraDevices(t *testing.T) {
	spec := baseSpec()
	spec.ExtraDisks = []virt.Disk{
		{Path: "/data/one.qcow2", Format: "qcow2"},
		{Path: "/data/two.qcow2", Format: "qcow2"},
	}
	spec.ExtraInterfaces = []virt.Interface{
		{Network: "default"},
		{Bridge: "br0", MAC: "52:54:00:aa:bb:cc"},
	}
	xml := buildDomainXML(spec)

	for _, want := range []string{"<target dev='vdb'", "<target dev='vdc'", "/data/one.qcow2", "/data/two.qcow2"} {
		if !strings.Contains(xml, want) {
			t.Fatalf("missing %q in:\n%s", want, xml)
		}
	}
	if n := strings.Count(xml, "<interface type="); n != 3 {
		t.Fatalf("expected three interfaces (primary + two), got %d:\n%s", n, xml)
	}
	if !strings.Contains(xml, "<source bridge='br0'/>") {
		t.Fatalf("the bridge card is missing:\n%s", xml)
	}
}

func TestBuildDomainXMLPassthrough(t *testing.T) {
	spec := baseSpec()
	spec.HostDevices = []string{"0000:01:00.0", "0000:02:1f.3"}
	xml := buildDomainXML(spec)

	if n := strings.Count(xml, "<hostdev mode='subsystem' type='pci' managed='yes'>"); n != 2 {
		t.Fatalf("expected two hostdev blocks, got %d:\n%s", n, xml)
	}
	for _, want := range []string{
		"<address domain='0x0000' bus='0x01' slot='0x00' function='0x0'/>",
		"<address domain='0x0000' bus='0x02' slot='0x1f' function='0x3'/>",
	} {
		if !strings.Contains(xml, want) {
			t.Fatalf("missing %q in:\n%s", want, xml)
		}
	}
}

func TestBuildDomainXMLSkipsBadAddress(t *testing.T) {
	spec := baseSpec()
	spec.HostDevices = []string{"not-an-address"}
	xml := buildDomainXML(spec)

	if strings.Contains(xml, "<hostdev") {
		t.Fatalf("an invalid address must not become a hostdev:\n%s", xml)
	}
}

func TestBuildDomainXMLHotplugHeadroom(t *testing.T) {
	spec := baseSpec()
	spec.VCPUs = 2
	spec.MaxVCPUs = 8
	spec.MemoryMiB = 2048
	spec.MaxMemoryMiB = 8192
	xml := buildDomainXML(spec)

	if !strings.Contains(xml, "<vcpu placement='static' current='2'>8</vcpu>") {
		t.Fatalf("the vcpu ceiling is missing:\n%s", xml)
	}
	if !strings.Contains(xml, "<maxMemory slots='16' unit='MiB'>8192</maxMemory>") {
		t.Fatalf("the memory ceiling is missing:\n%s", xml)
	}

	// Without headroom nothing extra is emitted: a machine must not advertise
	// hot-plug it cannot do.
	plain := buildDomainXML(baseSpec())
	if strings.Contains(plain, "maxMemory") || strings.Contains(plain, "current=") {
		t.Fatalf("a machine without headroom must not advertise hot-plug:\n%s", plain)
	}
}

func TestBuildDomainXMLDomainType(t *testing.T) {
	spec := baseSpec()

	if !strings.Contains(buildDomainXMLWithType(spec, "kvm"), "<domain type='kvm'>") {
		t.Fatal("kvm type was not rendered")
	}
	if !strings.Contains(buildDomainXMLWithType(spec, "qemu"), "<domain type='qemu'>") {
		t.Fatal("qemu type was not rendered")
	}
	// An empty type must not produce a broken document.
	if !strings.Contains(buildDomainXMLWithType(spec, ""), "<domain type='kvm'>") {
		t.Fatal("an empty type must default to kvm")
	}
}

// TestBuildDomainXMLOwnsState pins where UEFI variables and vTPM state live: our
// paths mean the files can be backed up without root.
func TestBuildDomainXMLOwnsState(t *testing.T) {
	spec := baseSpec()
	spec.Firmware = virt.FirmwareEFI
	spec.TPM = true
	spec.NVRAMPath = "/var/lib/atom-virt/vmstate/web-01/nvram.fd"
	spec.TPMSourceDir = "/var/lib/atom-virt/vmstate/web-01/tpm"
	xml := buildDomainXML(spec)

	if !strings.Contains(xml, "<nvram>/var/lib/atom-virt/vmstate/web-01/nvram.fd</nvram>") {
		t.Fatalf("NVRAM path missing:\n%s", xml)
	}
	if !strings.Contains(xml, "<source dir='/var/lib/atom-virt/vmstate/web-01/tpm'/>") {
		t.Fatalf("vTPM source directory missing:\n%s", xml)
	}

	// Without explicit paths libvirt keeps its own, so nothing extra is emitted.
	plain := buildDomainXML(baseSpec())
	if strings.Contains(plain, "<nvram>") || strings.Contains(plain, "<source dir=") {
		t.Fatalf("a machine without owned state must not point anywhere:\n%s", plain)
	}
}

// TestBuildDomainXMLQuotas pins the cputune/memtune shape: a percentage of one
// core over a 100 ms period, and a hard limit in MiB.
func TestBuildDomainXMLQuotas(t *testing.T) {
	spec := baseSpec()
	spec.VCPUs = 2
	spec.CPUQuotaPercent = 50
	spec.MemHardLimitMiB = 1536
	xml := buildDomainXML(spec)

	if !strings.Contains(xml, "<quota>50000</quota>") || !strings.Contains(xml, "<period>100000</period>") {
		t.Fatalf("quota not rendered as a share of a core:\n%s", xml)
	}
	if !strings.Contains(xml, "<hard_limit unit='MiB'>1536</hard_limit>") {
		t.Fatalf("memory hard limit missing:\n%s", xml)
	}
	// Pinning and quota share the element, and both must survive together.
	spec.PinCPUs = "0"
	both := buildDomainXML(spec)
	if !strings.Contains(both, "<vcpupin vcpu='0' cpuset='0'/>") || !strings.Contains(both, "<quota>50000</quota>") {
		t.Fatalf("pinning and quota must coexist:\n%s", both)
	}
}

func TestBuildDomainXMLBootOrder(t *testing.T) {
	spec := baseSpec()
	spec.ISO = "/srv/iso/debian.iso"
	xml := buildDomainXML(spec)

	hd := strings.Index(xml, "<boot dev='hd'/>")
	cd := strings.Index(xml, "<boot dev='cdrom'/>")
	if hd < 0 || cd < 0 {
		t.Fatalf("both boot devices must be present:\n%s", xml)
	}
	if hd > cd {
		t.Fatal("the disk must be tried before the CD-ROM, so an installed guest boots normally")
	}
	if !strings.Contains(xml, "<bootmenu enable='yes'") {
		t.Fatal("a boot menu is needed to override the order by hand")
	}
}

func TestBuildDomainXMLEscapes(t *testing.T) {
	spec := baseSpec()
	spec.DiskPath = `/tmp/a'b"c<&>.qcow2`
	xml := buildDomainXML(spec)

	if strings.Contains(xml, `a'b"c`) {
		t.Fatalf("the disk path was not escaped:\n%s", xml)
	}
	if !strings.Contains(xml, "&amp;") {
		t.Fatalf("expected XML escaping in the disk path:\n%s", xml)
	}
}
