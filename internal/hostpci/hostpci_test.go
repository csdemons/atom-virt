package hostpci

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// fixture creates a sysfs-like tree with one GPU, one NIC and a host bridge.
//
// PCI addresses contain ':' and Windows forbids that in file names, so the
// directory-based tests run only on Linux - which is the only place this reader
// is used anyway.
func fixture(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("sysfs directory names cannot contain ':' on Windows")
	}
	root := t.TempDir()

	mk := func(address, vendor, device, class, driver, group string) {
		dir := filepath.Join(root, address)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		write := func(name, value string) {
			if value == "" {
				return
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		write("vendor", vendor)
		write("device", device)
		write("class", class)
		write("iommu_group", group)
		if driver != "" {
			if err := os.Symlink("/sys/bus/pci/drivers/"+driver, filepath.Join(dir, "driver")); err != nil {
				t.Fatal(err)
			}
		}
	}

	mk("0000:01:00.0", "0x10de", "0x1f02", "0x030000", "nvidia", "12")
	mk("0000:02:00.0", "0x8086", "0x1533", "0x020000", "igb", "13")
	mk("0000:00:00.0", "0x8086", "0x3e30", "0x060000", "", "")
	return root
}

func TestList(t *testing.T) {
	devices, err := List(fixture(t))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(devices) != 3 {
		t.Fatalf("expected three devices, got %d", len(devices))
	}

	gpu := devices[0] // sorted by address: 0000:00:00.0 first
	if gpu.Address != "0000:00:00.0" {
		t.Fatalf("unsorted: %v", devices)
	}
	if gpu.Passthrough {
		t.Fatal("a host bridge must not be offered for passthrough")
	}

	var nvidia, nic Device
	for _, d := range devices {
		switch d.Address {
		case "0000:01:00.0":
			nvidia = d
		case "0000:02:00.0":
			nic = d
		}
	}
	if nvidia.Vendor != "10de" || nvidia.DeviceID != "1f02" {
		t.Fatalf("vendor/device not normalised: %+v", nvidia)
	}
	if nvidia.ClassLabel != "VGA" || !nvidia.Passthrough {
		t.Fatalf("GPU not recognised: %+v", nvidia)
	}
	if nvidia.Driver != "nvidia" {
		t.Fatalf("driver = %q", nvidia.Driver)
	}
	if nvidia.IOMMUGroup != 12 {
		t.Fatalf("iommu group = %d", nvidia.IOMMUGroup)
	}
	if nic.ClassLabel != "Ethernet" {
		t.Fatalf("NIC class = %q", nic.ClassLabel)
	}
}

func TestValidAddress(t *testing.T) {
	good := []string{"0000:01:00.0", "0000:af:1f.7"}
	for _, a := range good {
		if !ValidAddress(a) {
			t.Errorf("%q must be valid", a)
		}
	}
	bad := []string{"", "01:00.0", "0000:01:00", "0000:01:00.10", "0000-01-00.0"}
	for _, a := range bad {
		if ValidAddress(a) {
			t.Errorf("%q must be rejected", a)
		}
	}
}

func TestParseAddress(t *testing.T) {
	domain, bus, slot, function, err := ParseAddress("0000:01:1f.3")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if domain != "0x0000" || bus != "0x01" || slot != "0x1f" || function != "0x3" {
		t.Fatalf("unexpected parts: %s %s %s %s", domain, bus, slot, function)
	}
	if _, _, _, _, err := ParseAddress("nonsense"); err == nil {
		t.Fatal("nonsense must be rejected")
	}
}

func TestIOMMUEnabled(t *testing.T) {
	if !IOMMUEnabled(fixture(t)) {
		t.Fatal("the fixture has iommu_group files, so IOMMU is on")
	}
	if IOMMUEnabled(t.TempDir()) {
		t.Fatal("an empty tree has no IOMMU")
	}
}

// TestClassAndEligibility covers the pure classification rules, which run on
// any platform.
func TestClassAndEligibility(t *testing.T) {
	cases := []struct {
		class    string
		label    string
		passable bool
	}{
		{"030000", "VGA", true},
		{"020000", "Ethernet", true},
		{"010802", "NVMe", true},
		{"060000", "", false},
		{"060401", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		d := Device{Class: c.class}
		if got := classLabel(c.class); got != c.label {
			t.Errorf("classLabel(%q) = %q, want %q", c.class, got, c.label)
		}
		if got := passthroughOK(d); got != c.passable {
			t.Errorf("passthroughOK(%q) = %v, want %v", c.class, got, c.passable)
		}
	}
}

func TestListMissingRoot(t *testing.T) {
	devices, err := List(filepath.Join(t.TempDir(), "absent"))
	if err != nil {
		t.Fatalf("a missing sysfs must not be an error: %v", err)
	}
	if len(devices) != 0 {
		t.Fatalf("expected no devices, got %v", devices)
	}
}
