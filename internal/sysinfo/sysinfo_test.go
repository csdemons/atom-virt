package sysinfo

import (
	"strings"
	"testing"
)

func TestCapEff(t *testing.T) {
	// A real line from /proc/self/status of a service with CAP_NET_ADMIN.
	status := "Name:\tatom-virt\nCapInh:\t0000000000000000\nCapEff:\t0000000000001000\nCapBnd:\t0000000000001000\n"
	mask, ok := capEff(status)
	if !ok {
		t.Fatal("CapEff was not parsed")
	}
	if mask&(1<<CapNetAdminBit) == 0 {
		t.Fatalf("bit 12 must be set in %x", mask)
	}

	// No capability at all.
	if mask, ok := capEff("CapEff:\t0000000000000000\n"); !ok || mask&(1<<CapNetAdminBit) != 0 {
		t.Fatalf("unexpected mask %x ok=%v", mask, ok)
	}

	// A different capability must not be mistaken for net admin.
	other := "CapEff:\t0000000000000001\n" // bit 0, CAP_CHOWN
	if mask, _ := capEff(other); mask&(1<<CapNetAdminBit) != 0 {
		t.Fatal("CAP_CHOWN is not CAP_NET_ADMIN")
	}

	if _, ok := capEff("Name:\tx\n"); ok {
		t.Fatal("a status without CapEff must report false")
	}
	if _, ok := capEff("CapEff:\tnot-hex\n"); ok {
		t.Fatal("a malformed mask must report false")
	}
	if !strings.Contains(status, "CapEff") {
		t.Fatal("sanity: fixture is wrong")
	}
}
