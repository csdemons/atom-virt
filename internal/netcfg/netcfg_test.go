package netcfg

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const addrJSON = `[
 {"ifname":"eno1","operstate":"UP","address":"aa:bb:cc:dd:ee:01","addr_info":[{"family":"inet","local":"10.0.0.10","prefixlen":24}]},
 {"ifname":"eno2","operstate":"UP","address":"aa:bb:cc:dd:ee:02"},
 {"ifname":"eno3","operstate":"DOWN"}
]`

type fakeRunner struct {
	mu      sync.Mutex // the expiry timer calls Run from another goroutine
	log     []string
	respond func(name string, args []string) (string, error)
}

func (f *fakeRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	line := name + " " + strings.Join(args, " ")
	f.mu.Lock()
	f.log = append(f.log, line)
	f.mu.Unlock()

	// State reads are answered first so a test only has to describe the
	// commands it wants to fail.
	if name == "ip" && len(args) >= 2 && args[0] == "-j" && args[1] == "addr" {
		return []byte(addrJSON), nil
	}
	if name == "ip" && len(args) >= 3 && args[0] == "-j" && args[1] == "route" {
		return []byte(`[{"dst":"default","gateway":"10.0.0.1","dev":"eno1"}]`), nil
	}
	if f.respond != nil {
		out, err := f.respond(name, args)
		return []byte(out), err
	}
	return nil, nil
}

func (f *fakeRunner) called(substr string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, line := range f.log {
		if strings.Contains(line, substr) {
			return true
		}
	}
	return false
}

func newTestManager(t *testing.T, run Runner, window time.Duration) (*Manager, string) {
	t.Helper()
	dir := t.TempDir()
	conf := filepath.Join(dir, "interfaces.atom-virt")
	return New(run, dir, conf, window), conf
}

// TestPendingSurvivesRestart covers the failure that used to leave a host
// unreachable: the confirmation window lived in memory, so a panel restart in
// the middle of it stranded the new addressing with no way back.
func TestPendingSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	run := &fakeRunner{}
	m, conf := newTestManager(t, run, time.Minute)
	dir := filepath.Dir(conf)

	tx, err := m.Apply(ctx, Request{Kind: KindBridge, Name: "br9", Ports: []string{"eno2"}})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "net-pending.json")); err != nil {
		t.Fatalf("the pending change was not recorded: %v", err)
	}

	// A fresh manager over the same directory is what a restart looks like.
	run2 := &fakeRunner{}
	m2 := New(run2, dir, conf, time.Minute)
	recovered, rolled, err := m2.RecoverPending(ctx, true)
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if !rolled {
		t.Fatal("an unconfirmed change must be rolled back on restart")
	}
	if recovered.ID != tx.ID || recovered.State != StateRolledBack {
		t.Fatalf("unexpected transaction: %+v", recovered)
	}
	if _, err := os.Stat(filepath.Join(dir, "net-pending.json")); !os.IsNotExist(err) {
		t.Fatal("the pending file was left behind")
	}
	if !run2.called("link del br9") {
		t.Fatalf("the bridge was not removed: %v", run2.log)
	}
}

// TestConfirmedChangeLeavesNothingToRecover is the other half: a confirmed
// change must never be rolled back later by the guard.
func TestConfirmedChangeLeavesNothingToRecover(t *testing.T) {
	ctx := context.Background()
	run := &fakeRunner{}
	m, conf := newTestManager(t, run, time.Minute)
	dir := filepath.Dir(conf)

	tx, err := m.Apply(ctx, Request{Kind: KindBridge, Name: "br10", Ports: []string{"eno2"}})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if _, err := m.Confirm(ctx, tx.ID); err != nil {
		t.Fatalf("confirm: %v", err)
	}

	m2 := New(&fakeRunner{}, dir, conf, time.Minute)
	if _, rolled, err := m2.RecoverPending(ctx, true); err != nil {
		t.Fatalf("recover: %v", err)
	} else if rolled {
		t.Fatal("a confirmed change must not be rolled back")
	}
}

// TestGuardWaitsForTheWindow keeps the guard from fighting an operator who is
// still inside the confirmation window.
func TestGuardWaitsForTheWindow(t *testing.T) {
	ctx := context.Background()
	m, conf := newTestManager(t, &fakeRunner{}, time.Minute)
	dir := filepath.Dir(conf)

	if _, err := m.Apply(ctx, Request{Kind: KindBridge, Name: "br11", Ports: []string{"eno2"}}); err != nil {
		t.Fatalf("apply: %v", err)
	}

	m2 := New(&fakeRunner{}, dir, conf, time.Minute)
	if _, rolled, err := m2.RecoverPending(ctx, false); err != nil {
		t.Fatalf("recover: %v", err)
	} else if rolled {
		t.Fatal("the guard must not act before the deadline")
	}
}

// TestRollbackRecordExistsBeforeCommands is the crash case: the process may die
// between two ip commands, so the record has to be on disk before the first one.
func TestRollbackRecordExistsBeforeCommands(t *testing.T) {
	ctx := context.Background()
	conf := filepath.Join(t.TempDir(), "interfaces.atom-virt")
	dir := filepath.Dir(conf)
	pendingPath := filepath.Join(dir, "net-pending.json")

	var seenBeforeCommand bool
	run := &fakeRunner{respond: func(name string, args []string) (string, error) {
		if name == "ip" && len(args) > 1 && args[0] == "link" && args[1] == "add" {
			if _, err := os.Stat(pendingPath); err == nil {
				seenBeforeCommand = true
			}
		}
		return "", nil
	}}
	m := New(run, dir, conf, time.Minute)

	if _, err := m.Apply(ctx, Request{Kind: KindBridge, Name: "br12", Ports: []string{"eno2"}}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !seenBeforeCommand {
		t.Fatal("the rollback record must exist before the first ip command runs")
	}
}

// TestRollbackHoldsTheTransaction covers the window the review found: while the
// undo commands run, the change must stay busy, otherwise a second change can
// start on a host that is being put back together.
func TestRollbackHoldsTheTransaction(t *testing.T) {
	ctx := context.Background()

	var m *Manager
	var applyErr error
	started := make(chan struct{})
	run := &fakeRunner{respond: func(name string, args []string) (string, error) {
		// During the undo, try to apply another change.
		if name == "ip" && len(args) > 0 && args[0] == "link" && len(args) > 2 && args[1] == "del" {
			select {
			case <-started:
			default:
				close(started)
				_, applyErr = m.Apply(ctx, Request{Kind: KindVLAN, Parent: "eno1", VLANID: 9})
			}
		}
		return "", nil
	}}

	m, _ = newTestManager(t, run, time.Minute)
	tx, err := m.Apply(ctx, Request{Kind: KindBridge, Name: "br20", Ports: []string{"eno2"}})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if _, err := m.Rollback(ctx, tx.ID); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if applyErr == nil {
		t.Fatal("a change started while the rollback was still running")
	}
	if !errors.Is(applyErr, ErrBusy) {
		t.Fatalf("want ErrBusy, got %v", applyErr)
	}
	// After the rollback the manager accepts work again.
	if _, err := m.Apply(ctx, Request{Kind: KindVLAN, Parent: "eno1", VLANID: 10}); err != nil {
		t.Fatalf("apply after rollback: %v", err)
	}
}

// TestBondRefusesManagementPort is the kama scenario in a test: the port that
// carries the panel's own address must not be silently swallowed by a bond.
func TestBondRefusesManagementPort(t *testing.T) {
	ctx := context.Background()
	m, _ := newTestManager(t, &fakeRunner{}, time.Minute)

	_, err := m.Apply(ctx, Request{Kind: KindBond, Name: "bond0", Ports: []string{"eno1"}})
	if err == nil {
		t.Fatal("a bond took the management port without asking")
	}
	if !errors.Is(err, ErrProtected) {
		t.Fatalf("want ErrProtected, got %v", err)
	}

	// A free port is fine: the check is about management, not about bonds.
	tx, err := m.Apply(ctx, Request{Kind: KindBond, Name: "bond0", Ports: []string{"eno2"}})
	if err != nil {
		t.Fatalf("bond on a free port: %v", err)
	}
	if _, err := m.Rollback(ctx, tx.ID); err != nil {
		t.Fatalf("rollback: %v", err)
	}
}

// TestManagementPortsListsTheAddressHolder checks the information the panel
// shows: which links the panel considers its own.
func TestManagementPortsListsTheAddressHolder(t *testing.T) {
	ctx := context.Background()
	m, _ := newTestManager(t, &fakeRunner{}, time.Minute)

	ports := m.ManagementPorts(ctx)
	found := false
	for _, p := range ports {
		if p == "eno1" {
			found = true
		}
		if p == "lo" {
			t.Fatal("loopback is not a management port to protect")
		}
	}
	if !found {
		t.Fatalf("eno1 carries 10.0.0.10 and the default route: %v", ports)
	}
}

// TestRollbackJournalsFailure covers the requirement that a failed undo leaves a
// trace: the operator may be on the console, with no panel to ask.
func TestRollbackJournalsFailure(t *testing.T) {
	ctx := context.Background()
	run := &fakeRunner{respond: func(name string, args []string) (string, error) {
		joined := strings.Join(args, " ")
		// The link refuses to be deleted and is still there afterwards.
		if strings.HasPrefix(joined, "link del") {
			return "operation not permitted", errors.New("exit 1")
		}
		if strings.HasPrefix(joined, "link show dev") {
			return "9: br7: <BROADCAST> mtu 1500", nil
		}
		return "", nil
	}}
	m, conf := newTestManager(t, run, time.Minute)

	tx, err := m.Apply(ctx, Request{Kind: KindBridge, Name: "br7", Ports: []string{"eno2"}})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	rolled, err := m.Rollback(ctx, tx.ID)
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if rolled.Error == "" {
		t.Fatal("a failed undo must be reported, not hidden")
	}

	journal := filepath.Join(filepath.Dir(conf), "net-journal.log")
	raw, readErr := os.ReadFile(journal)
	if readErr != nil {
		t.Fatalf("no journal after a failed rollback: %v", readErr)
	}
	if !strings.Contains(string(raw), "br7") || !strings.Contains(string(raw), "operation not permitted") {
		t.Fatalf("the journal does not explain what failed: %s", raw)
	}
}

// TestMoveManagement is the one-operation move: the address leaves the port and
// lands on the new bond inside the same transaction, and the undo puts it back.
func TestMoveManagement(t *testing.T) {
	ctx := context.Background()
	run := &fakeRunner{}
	m, _ := newTestManager(t, run, time.Minute)

	tx, err := m.Apply(ctx, Request{
		Kind: KindBond, Name: "bond0", Ports: []string{"eno1"}, MoveManagement: true,
	})
	if err != nil {
		t.Fatalf("move management: %v", err)
	}
	if len(tx.Moved) != 1 || tx.Moved[0].CIDR != "10.0.0.10/24" || tx.Moved[0].From != "eno1" {
		t.Fatalf("the address was not captured: %+v", tx.Moved)
	}
	if !run.called("addr add 10.0.0.10/24 dev bond0") {
		t.Fatalf("the address did not move to the bond: %v", run.log)
	}
	if !run.called("addr del 10.0.0.10/24 dev eno1") {
		t.Fatalf("the address stayed on the enslaved port: %v", run.log)
	}

	if _, err := m.Rollback(ctx, tx.ID); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if !run.called("addr del 10.0.0.10/24 dev bond0") {
		t.Fatalf("the rollback left the address on the bond: %v", run.log)
	}
	if !run.called("addr add 10.0.0.10/24 dev eno1") {
		t.Fatalf("the rollback did not return the address: %v", run.log)
	}
}

func TestInterfaces(t *testing.T) {
	m, _ := newTestManager(t, &fakeRunner{}, time.Minute)
	ifaces, err := m.Interfaces(context.Background())
	if err != nil {
		t.Fatalf("interfaces: %v", err)
	}
	if len(ifaces) != 3 {
		t.Fatalf("want 3 interfaces, got %d", len(ifaces))
	}
	if ifaces[0].Name != "eno1" || len(ifaces[0].Addresses) != 1 || ifaces[0].Addresses[0] != "10.0.0.10/24" {
		t.Fatalf("unexpected first interface: %+v", ifaces[0])
	}
}

func TestPlanVLAN(t *testing.T) {
	m, _ := newTestManager(t, &fakeRunner{}, time.Minute)
	plan, err := m.Plan(context.Background(), Request{Kind: KindVLAN, Parent: "eno1", VLANID: 100})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if plan.Request.Name != "eno1.100" {
		t.Fatalf("vlan name was not derived: %q", plan.Request.Name)
	}
	joined := strings.Join(plan.Preview, "\n")
	if !strings.Contains(joined, "ip link add link eno1 name eno1.100 type vlan id 100") {
		t.Fatalf("unexpected preview:\n%s", joined)
	}
	if !strings.Contains(joined, "ip link set eno1.100 up") {
		t.Fatalf("the interface is not brought up:\n%s", joined)
	}
	if len(plan.Warnings) == 0 {
		t.Fatal("a host network change must carry a warning")
	}
}

func TestPlanValidation(t *testing.T) {
	m, _ := newTestManager(t, &fakeRunner{}, time.Minute)
	cases := []struct {
		name string
		req  Request
	}{
		{"vlan on a missing parent", Request{Kind: KindVLAN, Parent: "eno9", VLANID: 10}},
		{"vlan id out of range", Request{Kind: KindVLAN, Parent: "eno1", VLANID: 5000}},
		{"bridge without ports", Request{Kind: KindBridge, Name: "vmbr0"}},
		{"bridge on a missing port", Request{Kind: KindBridge, Name: "vmbr0", Ports: []string{"eno9"}}},
		{"port is the bridge itself", Request{Kind: KindBridge, Name: "eno1", Ports: []string{"eno1"}}},
		{"bad bond mode", Request{Kind: KindBond, Name: "bond0", Ports: []string{"eno2"}, Mode: "roundrobin"}},
		{"address on a missing interface", Request{Kind: KindAddress, Interface: "eno9", Address: "10.0.0.5/24"}},
		{"gateway outside the subnet", Request{Kind: KindAddress, Interface: "eno1", Address: "10.0.0.5/24", Gateway: "192.168.1.1"}},
		{"unknown kind", Request{Kind: "switch"}},
	}
	for _, c := range cases {
		if _, err := m.Plan(context.Background(), c.req); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: want ErrInvalid, got %v", c.name, err)
		}
	}
}

func TestApplyAndConfirm(t *testing.T) {
	run := &fakeRunner{}
	m, conf := newTestManager(t, run, time.Minute)

	tx, err := m.Apply(context.Background(), Request{Kind: KindVLAN, Parent: "eno1", VLANID: 100})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if tx.State != StatePending {
		t.Fatalf("state = %s, want pending", tx.State)
	}
	if !run.called("link add link eno1 name eno1.100 type vlan id 100") {
		t.Fatalf("the vlan was not created: %v", run.log)
	}
	if _, ok := m.Pending(); !ok {
		t.Fatal("a pending change was not recorded")
	}

	confirmed, err := m.Confirm(context.Background(), tx.ID)
	if err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if confirmed.State != StateConfirmed {
		t.Fatalf("state = %s, want confirmed", confirmed.State)
	}
	if _, ok := m.Pending(); ok {
		t.Fatal("the window did not close")
	}

	raw, err := os.ReadFile(conf)
	if err != nil {
		t.Fatalf("the config fragment was not written: %v", err)
	}
	if !strings.Contains(string(raw), "vlan-raw-device eno1") {
		t.Fatalf("unexpected fragment:\n%s", raw)
	}
	if len(m.Objects()) != 1 {
		t.Fatalf("the object was not persisted: %+v", m.Objects())
	}
}

func TestApplyRollback(t *testing.T) {
	run := &fakeRunner{}
	m, conf := newTestManager(t, run, time.Minute)

	tx, err := m.Apply(context.Background(), Request{Kind: KindBridge, Name: "vmbr0", Ports: []string{"eno1"}})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if _, err := m.Rollback(context.Background(), tx.ID); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if !run.called("ip link del vmbr0") {
		t.Fatalf("the bridge was not removed on rollback: %v", run.log)
	}
	if _, ok := m.Pending(); ok {
		t.Fatal("the change is still pending after a rollback")
	}
	if _, err := os.Stat(conf); err == nil {
		t.Fatal("a rolled back change must not be persisted")
	}
}

func TestRollbackRestoresAddress(t *testing.T) {
	run := &fakeRunner{}
	m, _ := newTestManager(t, run, time.Minute)

	tx, err := m.Apply(context.Background(), Request{
		Kind: KindAddress, Interface: "eno1", Address: "10.0.0.50/24", Gateway: "10.0.0.1",
	})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !run.called("addr add 10.0.0.50/24 dev eno1") {
		t.Fatalf("the new address was not set: %v", run.log)
	}

	if _, err := m.Rollback(context.Background(), tx.ID); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if !run.called("addr del 10.0.0.50/24 dev eno1") {
		t.Fatalf("the new address was not removed: %v", run.log)
	}
	if !run.called("addr add 10.0.0.10/24 dev eno1") {
		t.Fatalf("the old address was not restored: %v", run.log)
	}
	if !run.called("route replace default via 10.0.0.1 dev eno1") {
		t.Fatalf("the old gateway was not restored: %v", run.log)
	}
}

func TestWindowExpires(t *testing.T) {
	run := &fakeRunner{}
	m, _ := newTestManager(t, run, 200*time.Millisecond)

	tx, err := m.Apply(context.Background(), Request{Kind: KindVLAN, Parent: "eno1", VLANID: 7})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := m.Pending(); !ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, ok := m.Pending(); ok {
		t.Fatal("the change did not expire")
	}
	if !run.called("ip link del eno1.7") {
		t.Fatalf("expiry did not roll the change back: %v", run.log)
	}
	_ = tx
}

func TestBusyWhilePending(t *testing.T) {
	m, _ := newTestManager(t, &fakeRunner{}, time.Minute)
	if _, err := m.Apply(context.Background(), Request{Kind: KindVLAN, Parent: "eno1", VLANID: 10}); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if _, err := m.Apply(context.Background(), Request{Kind: KindVLAN, Parent: "eno1", VLANID: 11}); !errors.Is(err, ErrBusy) {
		t.Fatalf("second apply: want ErrBusy, got %v", err)
	}
}

func TestFailedStepUndoesEverything(t *testing.T) {
	run := &fakeRunner{respond: func(name string, args []string) (string, error) {
		if name == "ip" && len(args) > 0 && args[0] == "link" && len(args) > 2 && args[1] == "set" && args[2] == "eno1" {
			return "RTNETLINK answers: Device or resource busy", errors.New("exit status 2")
		}
		return "", nil
	}}
	m, _ := newTestManager(t, run, time.Minute)

	if _, err := m.Apply(context.Background(), Request{Kind: KindBridge, Name: "vmbr0", Ports: []string{"eno1"}}); err == nil {
		t.Fatal("a failing step must fail the whole apply")
	}
	if !run.called("ip link del vmbr0") {
		t.Fatalf("a half-applied change was left behind: %v", run.log)
	}
	if _, ok := m.Pending(); ok {
		t.Fatal("a failed apply must not leave a pending transaction")
	}
}
