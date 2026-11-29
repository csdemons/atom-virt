package sysinfo

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestHostShuttingDown(t *testing.T) {
	ctx := context.Background()

	// The real reboot case: units are stopped before shutdown.target exists, but
	// the system already reports "stopping".
	stopping := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "systemctl" && len(args) > 0 && args[0] == "is-system-running" {
			return []byte("stopping\n"), nil
		}
		return nil, errors.New("inactive")
	}
	if !HostShuttingDown(ctx, stopping) {
		t.Fatal("is-system-running=stopping means the host is going down")
	}

	// A queued shutdown job counts too, because the target is not active yet.
	queued := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "systemctl" && len(args) > 0 && args[0] == "list-jobs" {
			return []byte("12 shutdown.target start waiting\n1 graphical.target start waiting\n"), nil
		}
		return nil, errors.New("inactive")
	}
	if !HostShuttingDown(ctx, queued) {
		t.Fatal("a queued shutdown job means the host is going down")
	}

	// Only the service is being restarted: the system runs and no shutdown job is
	// queued.
	restart := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "systemctl" && len(args) > 0 && args[0] == "is-system-running":
			return []byte("running\n"), nil
		case name == "systemctl" && len(args) > 0 && args[0] == "list-jobs":
			return []byte("5 atom-virt.service start running\n"), nil
		}
		return nil, errors.New("inactive")
	}
	if HostShuttingDown(ctx, restart) {
		t.Fatal("a unit restart must not look like a host shutdown")
	}

	// Last resort still works.
	active := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "systemctl" && args[len(args)-1] == "shutdown.target" {
			return []byte("active\n"), nil
		}
		return nil, errors.New("inactive")
	}
	if !HostShuttingDown(ctx, active) {
		t.Fatal("an active shutdown.target means the host is going down")
	}

	if HostShuttingDown(ctx, nil) {
		t.Fatal("no runner and no scheduled shutdown means not shutting down")
	}
}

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
