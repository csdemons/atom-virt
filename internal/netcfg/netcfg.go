// Package netcfg changes host networking with a safety net.
//
// Every change is applied at runtime, then a confirmation window starts. If the
// operator does not confirm in time - because the change cut their connection,
// which is the whole risk - the manager undoes the commands it ran and the host
// is back where it started. Configuration is persisted only on confirmation:
// a reboot during the window brings the host up on the old, working config.
package netcfg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Errors returned by the manager.
var (
	ErrInvalid  = errors.New("invalid network configuration")
	ErrBusy     = errors.New("another network change is waiting for confirmation")
	ErrNotFound = errors.New("no such pending change")
	// ErrProtected means the change would cut the host's own connectivity.
	ErrProtected = errors.New("the change touches the management network")
)

// Kind is the type of object being created or changed.
type Kind string

const (
	KindVLAN    Kind = "vlan"
	KindBridge  Kind = "bridge"
	KindBond    Kind = "bond"
	KindAddress Kind = "address"
)

// Request is one declarative change.
type Request struct {
	Kind   Kind     `json:"kind"`
	Name   string   `json:"name,omitempty"`    // link to create (vlan, bridge, bond)
	Parent string   `json:"parent,omitempty"`  // parent of a vlan
	VLANID int      `json:"vlan_id,omitempty"` //
	Ports  []string `json:"ports,omitempty"`   // slaves of a bridge or bond
	Mode   string   `json:"mode,omitempty"`    // bond mode
	// MoveManagement allows a bond to take ports that carry the management
	// address. Off by default: the panel must not cut the branch it sits on
	// unless someone said so in as many words.
	MoveManagement bool   `json:"move_management,omitempty"`
	Interface      string `json:"interface,omitempty"` // interface to address
	Address        string `json:"address,omitempty"`   // CIDR
	Gateway        string `json:"gateway,omitempty"`

	// previousAddresses is filled while planning and carried through the
	// transaction so a rollback can put the old addressing back.
	PreviousAddresses []string `json:"previous_addresses,omitempty"`
}

// Command is one step of a plan, kept as argv so nothing goes through a shell.
type Command struct {
	Args []string `json:"args"`
	Note string   `json:"note"`
}

// String renders a command the way an operator would type it.
func (c Command) String() string { return "ip " + strings.Join(c.Args, " ") }

// Plan is a preview: what would run, and why it is risky.
type Plan struct {
	Request  Request   `json:"request"`
	Commands []Command `json:"commands"`
	Preview  []string  `json:"preview"`
	Warnings []string  `json:"warnings,omitempty"`
}

// Interface is a link as reported by the kernel.
type Interface struct {
	Name      string   `json:"name"`
	State     string   `json:"state"`
	MAC       string   `json:"mac,omitempty"`
	Master    string   `json:"master,omitempty"`
	Addresses []string `json:"addresses"`
}

// States of a transaction.
const (
	StatePending    = "pending"
	StateConfirmed  = "confirmed"
	StateRolledBack = "rolled_back"
)

// Transaction is an applied change that is waiting for confirmation.
type Transaction struct {
	ID          string    `json:"id"`
	Request     Request   `json:"request"`
	Applied     []string  `json:"applied"`
	State       string    `json:"state"`
	Deadline    time.Time `json:"deadline"`
	SecondsLeft int       `json:"seconds_left"`
	Error       string    `json:"error,omitempty"`

	// Captured before the change so a rollback can put the gateway back.
	OldGateway    string `json:"old_gateway,omitempty"`
	OldGatewayDev string `json:"old_gateway_dev,omitempty"`
	// Moved records the addresses that travelled to the new link, so an undo can
	// put them back where they were.
	Moved []movedAddress `json:"moved,omitempty"`
}

// Runner executes a command on the host.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// ExecRunner runs commands for real.
type ExecRunner struct{}

// Run executes the command and returns its combined output.
func (ExecRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// Manager applies one change at a time and owns the confirmation window.
type Manager struct {
	mu       sync.Mutex
	run      Runner
	dir      string
	conf     string
	window   time.Duration
	now      func() time.Time
	applying bool
	// rollingBack keeps the transaction busy until the undo commands have run.
	// Releasing it earlier let the next change start while the host was still
	// being put back together.
	rollingBack bool
	pending     *Transaction
	objects     []Request
}

var nameRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,15}$`)

// New builds a manager. dir stores the managed objects, conf is the generated
// ifupdown fragment; window is how long the operator has to confirm.
func New(run Runner, dir, conf string, window time.Duration) *Manager {
	if run == nil {
		run = ExecRunner{}
	}
	if window <= 0 {
		window = 2 * time.Minute
	}
	m := &Manager{run: run, dir: dir, conf: conf, window: window, now: time.Now}
	m.load()
	return m
}

// Interfaces lists links from the kernel.
func (m *Manager) Interfaces(ctx context.Context) ([]Interface, error) {
	out, err := m.run.Run(ctx, "ip", "-j", "addr", "show")
	if err != nil {
		return nil, fmt.Errorf("ip addr: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return parseInterfaces(out)
}

// hasIface reports whether an interface is already in the listing.
func hasIface(ifaces []Interface, name string) bool {
	for _, iface := range ifaces {
		if iface.Name == name {
			return true
		}
	}
	return false
}

// Objects returns the persisted, confirmed objects.
func (m *Manager) Objects() []Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Request(nil), m.objects...)
}

// Pending returns the change waiting for confirmation, if any.
func (m *Manager) Pending() (Transaction, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pending == nil {
		return Transaction{}, false
	}
	tx := *m.pending
	tx.SecondsLeft = int(time.Until(tx.Deadline).Seconds())
	if tx.SecondsLeft < 0 {
		tx.SecondsLeft = 0
	}
	return tx, true
}

// Plan builds the command list without touching the host.
func (m *Manager) Plan(ctx context.Context, req Request) (Plan, error) {
	ifaces, err := m.Interfaces(ctx)
	if err != nil {
		return Plan{}, err
	}
	return buildPlan(req, ifaces)
}

// Apply runs the plan and starts the confirmation window.
func (m *Manager) Apply(ctx context.Context, req Request) (Transaction, error) {
	m.mu.Lock()
	if m.pending != nil || m.applying || m.rollingBack {
		m.mu.Unlock()
		return Transaction{}, ErrBusy
	}
	m.applying = true
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.applying = false
		m.mu.Unlock()
	}()

	ifaces, err := m.Interfaces(ctx)
	if err != nil {
		return Transaction{}, err
	}
	// Objects the panel created a moment ago are real even when a stale listing
	// does not show them yet: a bridge is built on the VLAN interface that the
	// previous step just created.
	for _, obj := range m.Objects() {
		if obj.Name != "" && !hasIface(ifaces, obj.Name) {
			ifaces = append(ifaces, Interface{Name: obj.Name, State: "UP"})
		}
	}
	plan, err := buildPlan(req, ifaces)
	if err != nil {
		return Transaction{}, err
	}

	// A bond that takes the port carrying the management address cuts the branch
	// the panel is sitting on. Refuse unless the operator explicitly asked to
	// move management as part of this change.
	if plan.Request.Kind == KindBond && !plan.Request.MoveManagement {
		if hit := m.protectedPorts(ctx, plan.Request.Ports); len(hit) > 0 {
			return Transaction{}, fmt.Errorf("%w: порты %s несут адрес управления; перенос управления одной "+
				"операцией включается отдельно (move_management)", ErrProtected, strings.Join(hit, ", "))
		}
	}

	tx := Transaction{
		ID:      fmt.Sprintf("tx-%d", time.Now().UnixNano()),
		Request: plan.Request,
		State:   StatePending,
	}
	tx.OldGateway, tx.OldGatewayDev = m.defaultRoute(ctx)
	tx.Deadline = m.now().Add(m.window)

	// The rollback record is written BEFORE the first command runs. If the
	// process dies halfway, the guard must still find how to get back; writing
	// it afterwards left a window in which a half-applied network had no undo.
	if err := m.persistPending(tx); err != nil {
		return Transaction{}, fmt.Errorf("record pending change: %w", err)
	}

	// Run forward. If a step fails, undo what already ran: the host must not be
	// left half-configured even before the window starts.
	for _, cmd := range plan.Commands {
		if out, err := m.run.Run(ctx, "ip", cmd.Args...); err != nil {
			tx.Error = fmt.Sprintf("%s: %v: %s", cmd.String(), err, strings.TrimSpace(string(out)))
			if errs := m.undoAll(ctx, tx, ifaces); len(errs) > 0 {
				tx.Error = joinErrors(errs)
				m.journal(tx, errs)
			}
			m.clearPending()
			return Transaction{}, errors.New(tx.Error)
		}
		tx.Applied = append(tx.Applied, cmd.String())
	}

	// Moving management is part of the same transaction: capture the addresses
	// before the ports are enslaved, then put them on the new link. Doing it in a
	// second step would leave a moment with no address at all.
	if plan.Request.MoveManagement && (plan.Request.Kind == KindBond || plan.Request.Kind == KindBridge) {
		if hit := m.protectedPorts(ctx, plan.Request.Ports); len(hit) > 0 {
			moved, moveErr := m.moveAddresses(ctx, hit, plan.Request.Name)
			tx.Moved = moved
			if moveErr != nil {
				tx.Error = "перенос управления: " + moveErr.Error()
				if errs := m.undoAll(ctx, tx, ifaces); len(errs) > 0 {
					tx.Error += "; откат: " + joinErrors(errs)
					m.journal(tx, errs)
				}
				m.clearPending()
				return Transaction{}, errors.New(tx.Error)
			}
			tx.Applied = append(tx.Applied, fmt.Sprintf("move management to %s", plan.Request.Name))
		}
	}

	// Keep the record in step with what actually ran.
	if err := m.persistPending(tx); err != nil {
		if errs := m.undoAll(ctx, tx, ifaces); len(errs) > 0 {
			tx.Error = joinErrors(errs)
			m.journal(tx, errs)
		}
		m.clearPending()
		return Transaction{}, fmt.Errorf("record pending change: %w", err)
	}

	m.mu.Lock()
	m.pending = &tx
	m.mu.Unlock()

	m.scheduleExpiry(tx.ID)

	tx.SecondsLeft = int(m.window.Seconds())
	return tx, nil
}

// Confirm persists the change and closes the window.
func (m *Manager) Confirm(ctx context.Context, id string) (Transaction, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.pending == nil || m.pending.ID != id {
		return Transaction{}, ErrNotFound
	}
	// A confirmation that arrives while the undo is running would persist a
	// change that is being removed.
	if m.rollingBack {
		return Transaction{}, ErrBusy
	}
	tx := *m.pending
	m.objects = upsert(m.objects, tx.Request)
	if err := m.save(); err != nil {
		return Transaction{}, err
	}
	if err := m.writeConf(); err != nil {
		// The runtime change stands, it just will not survive a reboot. Say so
		// instead of pretending the job is done.
		tx.Error = fmt.Sprintf("applied, but not persisted: %v", err)
	}
	tx.State = StateConfirmed
	m.pending = nil
	m.clearPending()
	return tx, nil
}

// Rollback undoes the change immediately.
//
// The transaction stays visible until the undo commands have actually run: the
// guard timer and the panel both call this, and releasing early let a new
// change start while the host was half reverted.
func (m *Manager) Rollback(ctx context.Context, id string) (Transaction, error) {
	m.mu.Lock()
	if m.pending == nil || m.pending.ID != id {
		m.mu.Unlock()
		return Transaction{}, ErrNotFound
	}
	if m.rollingBack {
		m.mu.Unlock()
		return Transaction{}, ErrBusy
	}
	m.rollingBack = true
	tx := *m.pending
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.rollingBack = false
		m.mu.Unlock()
	}()

	ifaces, err := m.Interfaces(ctx)
	if err != nil {
		ifaces = nil
	}
	if errs := m.undoAll(ctx, tx, ifaces); len(errs) > 0 {
		tx.Error = joinErrors(errs)
		m.journal(tx, errs)
	}

	m.mu.Lock()
	if m.pending != nil && m.pending.ID == id {
		m.pending = nil
	}
	m.mu.Unlock()
	m.clearPending()

	tx.State = StateRolledBack
	return tx, nil
}

// pendingPath is where an unconfirmed transaction is kept. It lives next to the
// object list so one directory holds all host-network state.
func (m *Manager) pendingPath() string {
	return filepath.Join(m.dir, "net-pending.json")
}

func (m *Manager) persistPending(tx Transaction) error {
	if err := os.MkdirAll(m.dir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(tx, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(m.pendingPath(), raw, 0o600)
}

func (m *Manager) clearPending() {
	_ = os.Remove(m.pendingPath())
}

// RecoverPending rolls back a change that nobody confirmed. It exists because
// the confirmation window used to live only in memory: a restart during the
// window left the host with the new addressing and no way back.
//
// With force the change is undone immediately, which is what a restart does:
// the operator lost the confirmation screen, so the safe default is the
// previous state. Without force (the guard timer) it only acts after the
// deadline, so it never fights a window that is still open.
func (m *Manager) RecoverPending(ctx context.Context, force bool) (Transaction, bool, error) {
	raw, err := os.ReadFile(m.pendingPath())
	if errors.Is(err, os.ErrNotExist) {
		return Transaction{}, false, nil
	}
	if err != nil {
		return Transaction{}, false, err
	}

	var tx Transaction
	if err := json.Unmarshal(raw, &tx); err != nil {
		return Transaction{}, false, fmt.Errorf("read pending change: %w", err)
	}
	if !force && time.Now().Before(tx.Deadline) {
		return tx, false, nil
	}

	ifaces, ifErr := m.Interfaces(ctx)
	if ifErr != nil {
		ifaces = nil
	}
	if errs := m.undoAll(ctx, tx, ifaces); len(errs) > 0 {
		tx.Error = joinErrors(errs)
		m.journal(tx, errs)
	}
	m.clearPending()
	tx.State = StateRolledBack
	return tx, true, nil
}

// scheduleExpiry rolls the change back when the window closes.
func (m *Manager) scheduleExpiry(id string) {
	time.AfterFunc(m.window, func() {
		m.mu.Lock()
		if m.pending == nil || m.pending.ID != id {
			m.mu.Unlock()
			return
		}
		m.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = m.Rollback(ctx, id)
	})
}

// undoAll reverses applied commands and restores the addressing captured in the
// snapshot. It is best-effort on purpose: if an undo command fails there is
// nothing useful to return, and pretending otherwise would hide that the host
// still needs a human.
// undoAll puts the host back and reports what went wrong.
//
// Every command is attempted even after a failure: stopping at the first error
// leaves a half-reverted network, which is worse than trying the rest. A link
// that survived the undo is checked and reported, and the whole attempt is
// journalled, because the panel may be unreachable by then.
func (m *Manager) undoAll(ctx context.Context, tx Transaction, before []Interface) []error {
	req := tx.Request
	var errs []error
	run := func(args ...string) {
		out, err := m.run.Run(ctx, "ip", args...)
		if err != nil {
			errs = append(errs, fmt.Errorf("ip %s: %v: %s",
				strings.Join(args, " "), err, strings.TrimSpace(string(out))))
		}
	}

	if req.Kind == KindAddress {
		if req.Address != "" {
			run("addr", "del", req.Address, "dev", req.Interface)
		}
		for _, cidr := range req.PreviousAddresses {
			run("addr", "add", cidr, "dev", req.Interface)
		}
		if req.Gateway != "" {
			run("route", "del", "default")
			if tx.OldGateway != "" {
				run("route", "replace", "default", "via", tx.OldGateway, "dev", tx.OldGatewayDev)
			}
		}
	}

	// Addresses that moved to the new link return to their ports, and the default
	// route points back at the old device.
	for _, mv := range tx.Moved {
		run("addr", "del", mv.CIDR, "dev", req.Name)
		run("addr", "add", mv.CIDR, "dev", mv.From)
	}
	if len(tx.Moved) > 0 && tx.OldGateway != "" {
		run("route", "replace", "default", "via", tx.OldGateway, "dev", tx.OldGatewayDev)
	}

	// Created links go last: deleting a bridge or bond releases its ports, which
	// is exactly what we want on rollback.
	if req.Name != "" {
		run("link", "del", req.Name)
		if m.linkExists(ctx, req.Name) {
			errs = append(errs, fmt.Errorf("интерфейс %s остался после отката", req.Name))
		}
	}
	return errs
}

// linkExists asks the kernel whether a link is still there. Empty output with no
// error is treated as "gone": `ip link show dev X` either prints a line or fails.
func (m *Manager) linkExists(ctx context.Context, name string) bool {
	out, err := m.run.Run(ctx, "ip", "link", "show", "dev", name)
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) != ""
}

// joinErrors renders rollback failures into one message for the transaction.
func joinErrors(errs []error) string {
	parts := make([]string, 0, len(errs))
	for _, e := range errs {
		parts = append(parts, e.Error())
	}
	return strings.Join(parts, "; ")
}

// movedAddress is one IPv4 address that travelled from an old link to the new
// one, so the undo knows where to put it back.
type movedAddress struct {
	CIDR string `json:"cidr"`
	From string `json:"from"`
}

// moveAddresses transfers the addresses of the protected ports onto the new link
// and re-points the default route. It returns what moved, for the rollback.
func (m *Manager) moveAddresses(ctx context.Context, ports []string, target string) ([]movedAddress, error) {
	ifaces, err := m.Interfaces(ctx)
	if err != nil {
		return nil, err
	}
	byName := make(map[string]Interface, len(ifaces))
	for _, iface := range ifaces {
		byName[iface.Name] = iface
	}

	var moved []movedAddress
	for _, port := range ports {
		for _, cidr := range byName[port].Addresses {
			if out, runErr := m.run.Run(ctx, "ip", "addr", "add", cidr, "dev", target); runErr != nil {
				return moved, fmt.Errorf("addr add %s dev %s: %v: %s",
					cidr, target, runErr, strings.TrimSpace(string(out)))
			}
			moved = append(moved, movedAddress{CIDR: cidr, From: port})
		}
		// The address is on the new link now; leaving it on the old one would
		// create a duplicate on a port that is about to be enslaved.
		for _, cidr := range byName[port].Addresses {
			m.run.Run(ctx, "ip", "addr", "del", cidr, "dev", port)
		}
	}
	return moved, nil
}

// journal appends a rollback record. It is written even when the panel is the
// thing that broke: the operator on the console needs the commands that ran.
func (m *Manager) journal(tx Transaction, errs []error) {
	if len(errs) == 0 || m.dir == "" {
		return
	}
	path := filepath.Join(m.dir, "net-journal.log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s rollback %s kind=%s name=%s\n", time.Now().UTC().Format(time.RFC3339),
		tx.ID, tx.Request.Kind, tx.Request.Name)
	for _, e := range errs {
		fmt.Fprintf(f, "  %v\n", e)
	}
}

func (m *Manager) restoreAddress(ctx context.Context, req Request) {
	if req.Address != "" {
		m.run.Run(ctx, "ip", "addr", "del", req.Address, "dev", req.Interface)
	}
	// Snapshot addresses are re-asserted from the interfaces list captured by
	// the caller, which is passed through the transaction when needed.
	for _, cidr := range req.PreviousAddresses {
		m.run.Run(ctx, "ip", "addr", "add", cidr, "dev", req.Interface)
	}
}

// --- planning ---------------------------------------------------------------

func buildPlan(req Request, ifaces []Interface) (Plan, error) {
	normalize(&req)
	if err := validate(req, ifaces); err != nil {
		return Plan{}, err
	}
	plan := Plan{Request: req}

	switch req.Kind {
	case KindVLAN:
		plan.Commands = []Command{
			{Args: []string{"link", "add", "link", req.Parent, "name", req.Name, "type", "vlan", "id", fmt.Sprint(req.VLANID)},
				Note: "создать VLAN-интерфейс поверх " + req.Parent},
			{Args: []string{"link", "set", req.Name, "up"}, Note: "поднять " + req.Name},
		}
		plan.Warnings = append(plan.Warnings,
			"VLAN-интерфейс появится на хосте; гостям он станет доступен после создания моста")

	case KindBridge:
		plan.Commands = append(plan.Commands,
			Command{Args: []string{"link", "add", "name", req.Name, "type", "bridge"}, Note: "создать мост " + req.Name},
			Command{Args: []string{"link", "set", req.Name, "up"}, Note: "поднять мост"},
		)
		for _, port := range req.Ports {
			plan.Commands = append(plan.Commands,
				Command{Args: []string{"link", "set", port, "master", req.Name}, Note: "включить " + port + " в мост"},
				Command{Args: []string{"link", "set", port, "up"}, Note: "поднять " + port},
			)
		}
		plan.Warnings = append(plan.Warnings,
			"если в мост включается интерфейс, через который вы подключены, связь прервётся до подтверждения")

	case KindBond:
		plan.Commands = append(plan.Commands, Command{
			Args: []string{"link", "add", "name", req.Name, "type", "bond", "mode", req.Mode},
			Note: "создать агрегацию " + req.Name + " (" + req.Mode + ")",
		})
		for _, port := range req.Ports {
			plan.Commands = append(plan.Commands,
				Command{Args: []string{"link", "set", port, "down"}, Note: "опустить " + port},
				Command{Args: []string{"link", "set", port, "master", req.Name}, Note: "включить " + port + " в агрегацию"},
				Command{Args: []string{"link", "set", port, "up"}, Note: "поднять " + port},
			)
		}
		plan.Commands = append(plan.Commands, Command{
			Args: []string{"link", "set", req.Name, "up"}, Note: "поднять " + req.Name,
		})
		plan.Warnings = append(plan.Warnings,
			"порты агрегации потеряют текущие адреса; LACP требует такой же настройки на коммутаторе")

	case KindAddress:
		cur := findInterface(ifaces, req.Interface)
		if cur != nil {
			req.PreviousAddresses = append([]string(nil), cur.Addresses...)
		}
		for _, cidr := range req.PreviousAddresses {
			if cidr == req.Address {
				continue
			}
			plan.Commands = append(plan.Commands, Command{
				Args: []string{"addr", "del", cidr, "dev", req.Interface},
				Note: "снять адрес " + cidr,
			})
		}
		plan.Commands = append(plan.Commands,
			Command{Args: []string{"addr", "add", req.Address, "dev", req.Interface}, Note: "назначить " + req.Address},
			Command{Args: []string{"link", "set", req.Interface, "up"}, Note: "поднять " + req.Interface},
		)
		if req.Gateway != "" {
			plan.Commands = append(plan.Commands, Command{
				Args: []string{"route", "replace", "default", "via", req.Gateway},
				Note: "шлюз по умолчанию " + req.Gateway,
			})
		}
		plan.Warnings = append(plan.Warnings,
			"если это адрес, по которому вы сейчас подключены, сессия оборвётся: подтвердите изменение "+
				"с другого канала или дождитесь автоматического отката")
	}

	for _, c := range plan.Commands {
		plan.Preview = append(plan.Preview, c.String())
	}
	// The request may have been enriched while planning (previous addresses),
	// so it is assigned last.
	plan.Request = req
	return plan, nil
}

// normalize fills the defaults that depend on other fields.
func normalize(req *Request) {
	if req.Kind == KindVLAN && req.Name == "" && req.Parent != "" {
		req.Name = fmt.Sprintf("%s.%d", req.Parent, req.VLANID)
	}
	if req.Kind == KindBond && req.Mode == "" {
		req.Mode = "802.3ad"
	}
}

func validate(req Request, ifaces []Interface) error {
	switch req.Kind {
	case KindVLAN:
		if !nameRE.MatchString(req.Parent) {
			return fmt.Errorf("%w: parent interface name is not valid", ErrInvalid)
		}
		if findInterface(ifaces, req.Parent) == nil {
			return fmt.Errorf("%w: interface %s does not exist", ErrInvalid, req.Parent)
		}
		if req.VLANID < 1 || req.VLANID > 4094 {
			return fmt.Errorf("%w: vlan_id must be between 1 and 4094", ErrInvalid)
		}
		if !nameRE.MatchString(req.Name) {
			return fmt.Errorf("%w: resulting name %q is not a valid interface name", ErrInvalid, req.Name)
		}

	case KindBridge, KindBond:
		if !nameRE.MatchString(req.Name) {
			return fmt.Errorf("%w: name must match %s", ErrInvalid, nameRE.String())
		}
		if len(req.Ports) == 0 {
			return fmt.Errorf("%w: at least one port is required", ErrInvalid)
		}
		for _, port := range req.Ports {
			if findInterface(ifaces, port) == nil {
				return fmt.Errorf("%w: port %s does not exist", ErrInvalid, port)
			}
			if port == req.Name {
				return fmt.Errorf("%w: %s cannot be its own port", ErrInvalid, port)
			}
		}
		if req.Kind == KindBond {
			switch req.Mode {
			case "802.3ad", "active-backup", "balance-rr", "balance-xor", "broadcast", "balance-tlb", "balance-alb":
			default:
				return fmt.Errorf("%w: unsupported bond mode %q", ErrInvalid, req.Mode)
			}
		}

	case KindAddress:
		if findInterface(ifaces, req.Interface) == nil {
			return fmt.Errorf("%w: interface %s does not exist", ErrInvalid, req.Interface)
		}
		ip, ipnet, err := net.ParseCIDR(req.Address)
		if err != nil {
			return fmt.Errorf("%w: address: %v", ErrInvalid, err)
		}
		if ip.To4() == nil {
			return fmt.Errorf("%w: only IPv4 is supported", ErrInvalid)
		}
		if req.Gateway != "" {
			gw := net.ParseIP(req.Gateway)
			if gw == nil || !ipnet.Contains(gw) {
				return fmt.Errorf("%w: gateway %s is not inside %s", ErrInvalid, req.Gateway, req.Address)
			}
		}

	default:
		return fmt.Errorf("%w: kind must be vlan, bridge, bond or address", ErrInvalid)
	}
	return nil
}

func findInterface(list []Interface, name string) *Interface {
	for i := range list {
		if list[i].Name == name {
			return &list[i]
		}
	}
	return nil
}

// defaultRoute returns the current IPv4 default gateway, if any.
func (m *Manager) defaultRoute(ctx context.Context) (gw, dev string) {
	out, err := m.run.Run(ctx, "ip", "-j", "route", "show", "default")
	if err != nil {
		return "", ""
	}
	var routes []struct {
		Gateway string `json:"gateway"`
		Dev     string `json:"dev"`
	}
	if err := json.Unmarshal(out, &routes); err != nil || len(routes) == 0 {
		return "", ""
	}
	return routes[0].Gateway, routes[0].Dev
}

// --- persistence ------------------------------------------------------------

func (m *Manager) load() {
	raw, err := os.ReadFile(filepath.Join(m.dir, "network.json"))
	if err != nil {
		return
	}
	_ = json.Unmarshal(raw, &m.objects)
}

func (m *Manager) save() error {
	if err := os.MkdirAll(m.dir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(m.objects, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(m.dir, "network.json"), raw, 0o644)
}

// writeConf renders the ifupdown fragment for every confirmed object.
func (m *Manager) writeConf() error {
	if m.conf == "" {
		return nil
	}
	var b strings.Builder
	b.WriteString("# Managed by atom-virt. Do not edit by hand.\n")
	for _, o := range m.objects {
		b.WriteString("\n")
		switch o.Kind {
		case KindBond:
			fmt.Fprintf(&b, "auto %s\niface %s inet manual\n    bond-slaves %s\n    bond-mode %s\n    bond-miimon 100\n",
				o.Name, o.Name, strings.Join(o.Ports, " "), o.Mode)
		case KindVLAN:
			fmt.Fprintf(&b, "auto %s\niface %s inet manual\n    vlan-raw-device %s\n", o.Name, o.Name, o.Parent)
		case KindBridge:
			fmt.Fprintf(&b, "auto %s\niface %s inet manual\n    bridge-ports %s\n    bridge-stp off\n    bridge-fd 0\n",
				o.Name, o.Name, strings.Join(o.Ports, " "))
		case KindAddress:
			addr, ipnet, err := net.ParseCIDR(o.Address)
			if err != nil {
				continue
			}
			fmt.Fprintf(&b, "auto %s\niface %s inet static\n    address %s\n    netmask %s\n",
				o.Interface, o.Interface, addr, net.IP(ipnet.Mask).String())
			if o.Gateway != "" {
				fmt.Fprintf(&b, "    gateway %s\n", o.Gateway)
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(m.conf), 0o755); err != nil {
		return err
	}
	return os.WriteFile(m.conf, []byte(b.String()), 0o644)
}

func upsert(list []Request, req Request) []Request {
	for i := range list {
		if list[i].Kind == req.Kind && list[i].Name == req.Name && list[i].Interface == req.Interface {
			list[i] = req
			return list
		}
	}
	return append(list, req)
}

// --- parsing ----------------------------------------------------------------

func parseInterfaces(raw []byte) ([]Interface, error) {
	var parsed []struct {
		Name      string `json:"ifname"`
		Address   string `json:"address"`
		Operstate string `json:"operstate"`
		Master    string `json:"master"`
		AddrInfo  []struct {
			Family    string `json:"family"`
			Local     string `json:"local"`
			PrefixLen int    `json:"prefixlen"`
		} `json:"addr_info"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("parse ip output: %w", err)
	}
	out := make([]Interface, 0, len(parsed))
	for _, p := range parsed {
		iface := Interface{Name: p.Name, State: p.Operstate, MAC: p.Address, Master: p.Master}
		for _, a := range p.AddrInfo {
			if a.Family != "inet" {
				continue
			}
			iface.Addresses = append(iface.Addresses, fmt.Sprintf("%s/%d", a.Local, a.PrefixLen))
		}
		out = append(out, iface)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
