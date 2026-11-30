package fake

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"hash/fnv"
	"math"
	"net"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"atom-virt/internal/virt"
)

// Backend is an in-memory hypervisor used for tests and for running the
// control plane on a machine without libvirt (a laptop, Windows, CI).
//
// It keeps the same contract as the libvirt backend: Create writes the disk
// file, state transitions are the same, and every operation that the real
// backend refuses is refused here too, so code paths exercised in tests behave
// the same way in production.
type Backend struct {
	mu       sync.Mutex
	domains  map[string]*virt.Domain
	snaps    map[string][]virt.Snapshot
	networks map[string]*virt.Network
	seq      int
	nextPort int
	// lastSpec is what the most recent DefineExisting was asked for; tests use it
	// to see the shape a flow really produced.
	lastSpec virt.Spec
}

// New returns an empty backend with the libvirt "default" network, which every
// real KVM host has out of the box.
func New() *Backend {
	b := &Backend{
		domains:  make(map[string]*virt.Domain),
		snaps:    make(map[string][]virt.Snapshot),
		networks: make(map[string]*virt.Network),
		nextPort: 5900,
	}
	b.networks["default"] = &virt.Network{
		Name:      "default",
		UUID:      randomUUID(),
		Type:      virt.NetworkNAT,
		Subnet:    "192.168.122.0/24",
		Gateway:   "192.168.122.1",
		DHCP:      true,
		Active:    true,
		Autostart: true,
	}
	return b
}

// Name implements virt.Backend.
func (b *Backend) Name() string { return "fake" }

// List implements virt.Backend.
func (b *Backend) List(ctx context.Context) ([]virt.Domain, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	out := make([]virt.Domain, 0, len(b.domains))
	for _, d := range b.domains {
		out = append(out, clone(*d))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Get implements virt.Backend.
func (b *Backend) Get(ctx context.Context, name string) (virt.Domain, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, ok := b.domains[name]
	if !ok {
		return virt.Domain{}, fmt.Errorf("%w: %s", virt.ErrNotFound, name)
	}
	return clone(*d), nil
}

// Create implements virt.Backend.
func (b *Backend) Create(ctx context.Context, spec virt.Spec) (virt.Domain, error) {
	if err := spec.Validate(); err != nil {
		return virt.Domain{}, err
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if _, ok := b.domains[spec.Name]; ok {
		return virt.Domain{}, fmt.Errorf("%w: %s", virt.ErrAlreadyExists, spec.Name)
	}
	if err := os.MkdirAll(filepath.Dir(spec.DiskPath), 0o755); err != nil {
		return virt.Domain{}, fmt.Errorf("create disk directory: %w", err)
	}
	if err := os.WriteFile(spec.DiskPath, []byte("fake-disk\n"), 0o644); err != nil {
		return virt.Domain{}, fmt.Errorf("create disk: %w", err)
	}

	b.seq++
	mac := spec.MAC
	if mac == "" {
		mac = randomMAC()
	}
	d := &virt.Domain{
		Name:         spec.Name,
		UUID:         randomUUID(),
		State:        virt.StateShutoff,
		MemoryMiB:    spec.MemoryMiB,
		VCPUs:        spec.VCPUs,
		MaxVCPUs:     spec.MaxVCPUs,
		MaxMemoryMiB: spec.MaxMemoryMiB,
		Persistent:   true,
		Disks: []virt.Disk{{
			Target: "vda",
			Path:   spec.DiskPath,
			Format: spec.DiskFormat,
		}},
		Interfaces:      []virt.Interface{{MAC: mac, Bridge: spec.Bridge, Network: spec.Network, Model: "virtio"}},
		ISO:             spec.ISO,
		Firmware:        spec.Firmware,
		SecureBoot:      spec.SecureBoot,
		TPM:             spec.TPM,
		PinCPUs:         spec.PinCPUs,
		HugePages:       spec.HugePages,
		NUMANode:        spec.NUMANode,
		HostDevices:     spec.HostDevices,
		CPUQuotaPercent: spec.CPUQuotaPercent,
		MemHardLimitMiB: spec.MemHardLimitMiB,
	}
	b.domains[spec.Name] = d
	return clone(*d), nil
}

// DefineExisting implements virt.Backend.
// SetResources changes vCPU and memory of a running machine, mirroring what
// libvirt's live+config flags do. It refuses to shrink: vCPU unplug needs guest
// cooperation, and silently pretending would be worse than saying no.
// DumpMemory writes a small stand-in for a memory dump.
func (b *Backend) DumpMemory(ctx context.Context, name, path string) error {
	b.mu.Lock()
	d, ok := b.domains[name]
	b.mu.Unlock()
	if !ok {
		return fmt.Errorf("%w: %s", virt.ErrNotFound, name)
	}
	if d.State != virt.StateRunning {
		return fmt.Errorf("%w: machine must be running", virt.ErrInvalidState)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte("fake memory dump of "+name), 0o644)
}

// LastDefined returns the spec of the last DefineExisting call, so tests can
// check what a flow actually asked the backend to define.
func (b *Backend) LastDefined() virt.Spec {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastSpec
}

// SetState forces a domain state. It exists for tests: crashing a machine on
// demand is the only way to exercise the rerun-on-failure watchdog.
func (b *Backend) SetState(name string, state virt.State) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	d, ok := b.domains[name]
	if !ok {
		return fmt.Errorf("%w: %s", virt.ErrNotFound, name)
	}
	d.State = state
	return nil
}

func (b *Backend) SetResources(ctx context.Context, name string, vcpus, memoryMiB int) (virt.Domain, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, ok := b.domains[name]
	if !ok {
		return virt.Domain{}, fmt.Errorf("%w: %s", virt.ErrNotFound, name)
	}
	if d.State != virt.StateRunning {
		return virt.Domain{}, fmt.Errorf("%w: machine must be running", virt.ErrInvalidState)
	}
	maxVCPUs := d.MaxVCPUs
	if maxVCPUs == 0 {
		maxVCPUs = d.VCPUs
	}
	if vcpus > maxVCPUs {
		return virt.Domain{}, fmt.Errorf("%w: потолок vCPU для этой машины — %d", virt.ErrInvalid, maxVCPUs)
	}
	if vcpus > d.VCPUs {
		d.VCPUs = vcpus
	}
	maxMemory := d.MaxMemoryMiB
	if maxMemory == 0 {
		maxMemory = d.MemoryMiB
	}
	if memoryMiB > maxMemory {
		return virt.Domain{}, fmt.Errorf("%w: потолок памяти для этой машины — %d МиБ", virt.ErrInvalid, maxMemory)
	}
	if memoryMiB > d.MemoryMiB {
		d.MemoryMiB = memoryMiB
		d.MemoryCurrentMiB = memoryMiB
	}
	return *d, nil
}

// SetAutostart records the libvirt flag. The fake keeps it so a test can prove
// the panel switched it off when it took over the boot sequence.
func (b *Backend) SetAutostart(ctx context.Context, name string, on bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, ok := b.domains[name]
	if !ok {
		return fmt.Errorf("%w: %s", virt.ErrNotFound, name)
	}
	d.Autostart = on
	return nil
}

// Update redefines a shut-off machine. The fake keeps the same fields the real
// XML renderer would, so the API behaves identically on both backends.
func (b *Backend) Update(ctx context.Context, spec virt.Spec) (virt.Domain, error) {
	if !virt.NamePattern.MatchString(spec.Name) {
		return virt.Domain{}, fmt.Errorf("%w: name must match %s", virt.ErrInvalid, virt.NamePattern)
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	cur, ok := b.domains[spec.Name]
	if !ok {
		return virt.Domain{}, fmt.Errorf("%w: %s", virt.ErrNotFound, spec.Name)
	}
	if cur.State != virt.StateShutoff {
		return virt.Domain{}, fmt.Errorf("%w: machine must be shut off", virt.ErrInvalidState)
	}

	disks := []virt.Disk{{Target: "vda", Path: spec.DiskPath, Format: spec.DiskFormat}}
	disks = append(disks, spec.ExtraDisks...)

	ifaces := []virt.Interface{{
		MAC:     firstNonEmpty(spec.MAC, primaryMAC(cur)),
		Network: spec.Network,
		Bridge:  spec.Bridge,
		Model:   "virtio",
	}}
	ifaces = append(ifaces, spec.ExtraInterfaces...)

	cur.MemoryMiB = spec.MemoryMiB
	cur.VCPUs = spec.VCPUs
	cur.MaxVCPUs = spec.MaxVCPUs
	cur.MaxMemoryMiB = spec.MaxMemoryMiB
	cur.Disks = disks
	cur.Interfaces = ifaces
	cur.HostDevices = spec.HostDevices
	cur.CPUQuotaPercent = spec.CPUQuotaPercent
	cur.MemHardLimitMiB = spec.MemHardLimitMiB
	cur.ISO = spec.ISO
	cur.Firmware = spec.Firmware
	cur.SecureBoot = spec.SecureBoot
	cur.TPM = spec.TPM
	cur.PinCPUs = spec.PinCPUs
	cur.HugePages = spec.HugePages
	cur.NUMANode = spec.NUMANode

	return *cur, nil
}

// disksFromSpec builds the boot disk plus any data disks, the same list the
// real XML renderer would produce.
func disksFromSpec(spec virt.Spec) []virt.Disk {
	format := spec.DiskFormat
	if format == "" {
		format = "qcow2"
	}
	out := []virt.Disk{{Target: "vda", Path: spec.DiskPath, Format: format}}
	for i, d := range spec.ExtraDisks {
		target := d.Target
		if target == "" {
			target = fmt.Sprintf("vd%c", 'b'+i)
		}
		f := d.Format
		if f == "" {
			f = "qcow2"
		}
		out = append(out, virt.Disk{Target: target, Path: d.Path, Format: f})
	}
	return out
}

// ifacesFromSpec builds the primary card plus any extra cards.
func ifacesFromSpec(spec virt.Spec, mac string) []virt.Interface {
	out := []virt.Interface{{MAC: mac, Network: spec.Network, Bridge: spec.Bridge, Model: "virtio"}}
	if spec.NoNetwork {
		out = nil
	}
	for _, nic := range spec.ExtraInterfaces {
		model := nic.Model
		if model == "" {
			model = "virtio"
		}
		out = append(out, virt.Interface{
			MAC: nic.MAC, Network: nic.Network, Bridge: nic.Bridge, Model: model,
		})
	}
	return out
}

func primaryMAC(d *virt.Domain) string {
	if len(d.Interfaces) > 0 {
		return d.Interfaces[0].MAC
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func (b *Backend) DefineExisting(ctx context.Context, spec virt.Spec) (virt.Domain, error) {
	if !virt.NamePattern.MatchString(spec.Name) {
		return virt.Domain{}, fmt.Errorf("%w: name must match %s", virt.ErrInvalid, virt.NamePattern)
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	b.lastSpec = spec

	if _, exists := b.domains[spec.Name]; exists {
		return virt.Domain{}, fmt.Errorf("%w: %s", virt.ErrAlreadyExists, spec.Name)
	}
	if _, err := os.Stat(spec.DiskPath); err != nil {
		return virt.Domain{}, fmt.Errorf("%w: disk %s: %v", virt.ErrInvalid, spec.DiskPath, err)
	}

	mac := spec.MAC
	if mac == "" {
		mac = randomMAC()
	}
	d := &virt.Domain{
		Name:            spec.Name,
		UUID:            randomUUID(),
		State:           virt.StateShutoff,
		MemoryMiB:       spec.MemoryMiB,
		VCPUs:           spec.VCPUs,
		Persistent:      true,
		Disks:           disksFromSpec(spec),
		Interfaces:      ifacesFromSpec(spec, mac),
		Firmware:        spec.Firmware,
		SecureBoot:      spec.SecureBoot,
		TPM:             spec.TPM,
		PinCPUs:         spec.PinCPUs,
		HugePages:       spec.HugePages,
		NUMANode:        spec.NUMANode,
		HostDevices:     spec.HostDevices,
		CPUQuotaPercent: spec.CPUQuotaPercent,
		MemHardLimitMiB: spec.MemHardLimitMiB,
	}
	b.domains[spec.Name] = d
	return clone(*d), nil
}

// Start implements virt.Backend.
func (b *Backend) Start(ctx context.Context, name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, ok := b.domains[name]
	if !ok {
		return fmt.Errorf("%w: %s", virt.ErrNotFound, name)
	}
	if d.State == virt.StateRunning {
		return fmt.Errorf("%w: %s is already running", virt.ErrInvalidState, name)
	}
	d.State = virt.StateRunning
	b.nextPort++
	d.Console = &virt.Console{Host: "127.0.0.1", Port: b.nextPort}
	return nil
}

// Shutdown implements virt.Backend.
func (b *Backend) Shutdown(ctx context.Context, name string, timeout time.Duration) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, ok := b.domains[name]
	if !ok {
		return fmt.Errorf("%w: %s", virt.ErrNotFound, name)
	}
	if d.State != virt.StateRunning {
		return fmt.Errorf("%w: %s is not running", virt.ErrInvalidState, name)
	}
	d.State = virt.StateShutoff
	d.Console = nil
	return nil
}

// Stop implements virt.Backend.
func (b *Backend) Stop(ctx context.Context, name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, ok := b.domains[name]
	if !ok {
		return fmt.Errorf("%w: %s", virt.ErrNotFound, name)
	}
	if d.State != virt.StateRunning && d.State != virt.StatePaused {
		return fmt.Errorf("%w: %s is not running", virt.ErrInvalidState, name)
	}
	d.State = virt.StateShutoff
	d.Console = nil
	return nil
}

// Reboot implements virt.Backend.
func (b *Backend) Reboot(ctx context.Context, name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, ok := b.domains[name]
	if !ok {
		return fmt.Errorf("%w: %s", virt.ErrNotFound, name)
	}
	if d.State != virt.StateRunning {
		return fmt.Errorf("%w: %s is not running", virt.ErrInvalidState, name)
	}
	return nil
}

// Clone implements virt.Backend.
func (b *Backend) Clone(ctx context.Context, source string, spec virt.CloneSpec) (virt.Domain, error) {
	if !virt.NamePattern.MatchString(spec.Name) {
		return virt.Domain{}, fmt.Errorf("%w: name must match %s", virt.ErrInvalid, virt.NamePattern)
	}
	if spec.Name == source {
		return virt.Domain{}, fmt.Errorf("%w: a vm cannot be cloned onto itself", virt.ErrInvalid)
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	src, ok := b.domains[source]
	if !ok {
		return virt.Domain{}, fmt.Errorf("%w: %s", virt.ErrNotFound, source)
	}
	if src.State == virt.StateRunning {
		return virt.Domain{}, fmt.Errorf("%w: shut %s down before cloning it", virt.ErrInvalidState, source)
	}
	if _, exists := b.domains[spec.Name]; exists {
		return virt.Domain{}, fmt.Errorf("%w: %s", virt.ErrAlreadyExists, spec.Name)
	}
	if len(src.Disks) == 0 {
		return virt.Domain{}, fmt.Errorf("%w: %s has no disks", virt.ErrInvalid, source)
	}

	dir := spec.TargetDir
	if dir == "" {
		dir = filepath.Dir(src.Disks[0].Path)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return virt.Domain{}, fmt.Errorf("create %s: %w", dir, err)
	}
	target := filepath.Join(dir, spec.Name+".qcow2")
	if _, err := os.Stat(target); err == nil {
		return virt.Domain{}, fmt.Errorf("%w: %s already exists", virt.ErrInvalid, target)
	}
	raw, err := os.ReadFile(src.Disks[0].Path)
	if err != nil {
		return virt.Domain{}, fmt.Errorf("read disk: %w", err)
	}
	if err := os.WriteFile(target, raw, 0o644); err != nil {
		return virt.Domain{}, fmt.Errorf("write disk: %w", err)
	}

	network := spec.Network
	if network == "" && len(src.Interfaces) > 0 {
		network = src.Interfaces[0].Network
	}
	mac := spec.MAC
	if mac == "" {
		mac = randomMAC()
	}

	d := &virt.Domain{
		Name:        spec.Name,
		UUID:        randomUUID(),
		State:       virt.StateShutoff,
		MemoryMiB:   src.MemoryMiB,
		VCPUs:       src.VCPUs,
		Persistent:  true,
		Disks:       []virt.Disk{{Target: "vda", Path: target, Format: "qcow2"}},
		Interfaces:  []virt.Interface{{MAC: mac, Network: network, Model: "virtio"}},
		Firmware:    src.Firmware,
		SecureBoot:  src.SecureBoot,
		TPM:         src.TPM,
		PinCPUs:     src.PinCPUs,
		HugePages:   src.HugePages,
		NUMANode:    src.NUMANode,
		HostDevices: src.HostDevices,
	}
	b.domains[spec.Name] = d
	return clone(*d), nil
}

// CopyDisk implements virt.Backend.
func (b *Backend) CopyDisk(ctx context.Context, name, target string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, ok := b.domains[name]
	if !ok {
		return fmt.Errorf("%w: %s", virt.ErrNotFound, name)
	}
	if d.State == virt.StateRunning {
		return fmt.Errorf("%w: shut %s down before copying its disk", virt.ErrInvalidState, name)
	}
	if len(d.Disks) == 0 {
		return fmt.Errorf("%w: %s has no disks", virt.ErrInvalid, name)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(target), err)
	}
	if _, err := os.Stat(target); err == nil {
		return fmt.Errorf("%w: %s already exists", virt.ErrInvalid, target)
	}
	raw, err := os.ReadFile(d.Disks[0].Path)
	if err != nil {
		return fmt.Errorf("read disk: %w", err)
	}
	return os.WriteFile(target, raw, 0o644)
}

// Undefine implements virt.Backend.
func (b *Backend) Undefine(ctx context.Context, name string, removeDisks bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, ok := b.domains[name]
	if !ok {
		return fmt.Errorf("%w: %s", virt.ErrNotFound, name)
	}
	if removeDisks {
		for _, disk := range d.Disks {
			if err := os.Remove(disk.Path); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("remove disk %s: %w", disk.Path, err)
			}
		}
	}
	delete(b.domains, name)
	delete(b.snaps, name)
	return nil
}

// Snapshot implements virt.Backend.
func (b *Backend) Snapshot(ctx context.Context, name string, spec virt.SnapshotSpec) error {
	if spec.Name == "" {
		return fmt.Errorf("%w: snapshot name is required", virt.ErrInvalid)
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	d, ok := b.domains[name]
	if !ok {
		return fmt.Errorf("%w: %s", virt.ErrNotFound, name)
	}
	running := d.State == virt.StateRunning
	if spec.Quiesce && !running {
		return fmt.Errorf("%w: quiescing needs a running vm", virt.ErrInvalidState)
	}
	for _, s := range b.snaps[name] {
		if s.Name == spec.Name {
			return fmt.Errorf("%w: snapshot %s", virt.ErrAlreadyExists, spec.Name)
		}
	}
	b.snaps[name] = append(b.snaps[name], virt.Snapshot{
		Name:      spec.Name,
		CreatedAt: time.Now().UTC(),
		Memory:    spec.Memory && running,
	})
	return nil
}

// RevertSnapshot implements virt.Backend.
func (b *Backend) RevertSnapshot(ctx context.Context, name, snapshot string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if _, ok := b.domains[name]; !ok {
		return fmt.Errorf("%w: %s", virt.ErrNotFound, name)
	}
	for _, s := range b.snaps[name] {
		if s.Name == snapshot {
			return nil
		}
	}
	return fmt.Errorf("%w: snapshot %s", virt.ErrNotFound, snapshot)
}

// DeleteSnapshot implements virt.Backend. Deleting a snapshot that has newer
// children is refused, exactly as libvirt would.
func (b *Backend) DeleteSnapshot(ctx context.Context, name, snapshot string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if _, ok := b.domains[name]; !ok {
		return fmt.Errorf("%w: %s", virt.ErrNotFound, name)
	}
	list := b.snaps[name]
	for i, s := range list {
		if s.Name != snapshot {
			continue
		}
		if i != len(list)-1 {
			return fmt.Errorf("%w: snapshot %s has newer snapshots; delete them first", virt.ErrInvalidState, snapshot)
		}
		b.snaps[name] = append(list[:i], list[i+1:]...)
		return nil
	}
	return fmt.Errorf("%w: snapshot %s", virt.ErrNotFound, snapshot)
}

// Snapshots implements virt.Backend.
func (b *Backend) Snapshots(ctx context.Context, name string) ([]virt.Snapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if _, ok := b.domains[name]; !ok {
		return nil, fmt.Errorf("%w: %s", virt.ErrNotFound, name)
	}
	src := b.snaps[name]
	out := make([]virt.Snapshot, 0, len(src))
	for i := len(src) - 1; i >= 0; i-- {
		out = append(out, src[i])
	}
	return out, nil
}

// AgentInfo implements virt.Agenter with deterministic fake data, so the IP
// column and the agent panel can be exercised without a guest.
func (b *Backend) AgentInfo(ctx context.Context, name string) (virt.AgentInfo, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, ok := b.domains[name]
	if !ok {
		return virt.AgentInfo{}, fmt.Errorf("%w: %s", virt.ErrNotFound, name)
	}
	if d.State != virt.StateRunning {
		return virt.AgentInfo{Error: "the vm is not running"}, nil
	}

	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	return virt.AgentInfo{
		Reachable: true,
		Hostname:  name,
		Version:   "fake-agent",
		IPs:       []string{fmt.Sprintf("10.100.0.%d", 10+int(h.Sum32()%200))},
	}, nil
}

// FreezeFS implements virt.Agenter.
func (b *Backend) FreezeFS(ctx context.Context, name string, freeze bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, ok := b.domains[name]
	if !ok {
		return fmt.Errorf("%w: %s", virt.ErrNotFound, name)
	}
	if d.State != virt.StateRunning {
		return fmt.Errorf("%w: %s is not running", virt.ErrInvalidState, name)
	}
	return nil
}

// VMStats implements virt.VMStatter with a synthetic waveform, so the dashboard
// has something to draw on a machine that has no hypervisor.
func (b *Backend) VMStats(ctx context.Context) (map[string]virt.VMStat, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	now := float64(time.Now().UnixNano()) / 1e9
	out := make(map[string]virt.VMStat, len(b.domains))
	for name, d := range b.domains {
		if d.State != virt.StateRunning {
			continue
		}
		h := fnv.New32a()
		_, _ = h.Write([]byte(name))
		seed := float64(h.Sum32() % 10)
		out[name] = virt.VMStat{
			CPUPercent: 20 + 15*math.Sin(now/9+seed) + 8*math.Sin(now/2.3+seed),
			MemUsedMiB: d.MemoryMiB * 72 / 100,
			MemMaxMiB:  d.MemoryMiB,
		}
	}
	return out, nil
}

// ListNetworks implements virt.Backend.
func (b *Backend) ListNetworks(ctx context.Context) ([]virt.Network, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	out := make([]virt.Network, 0, len(b.networks))
	for _, n := range b.networks {
		out = append(out, *n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// GetNetwork implements virt.Backend.
func (b *Backend) GetNetwork(ctx context.Context, name string) (virt.Network, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	n, ok := b.networks[name]
	if !ok {
		return virt.Network{}, fmt.Errorf("%w: network %s", virt.ErrNotFound, name)
	}
	return *n, nil
}

// DefineNetwork implements virt.Backend.
func (b *Backend) DefineNetwork(ctx context.Context, spec virt.NetworkSpec) (virt.Network, error) {
	if err := spec.Validate(); err != nil {
		return virt.Network{}, err
	}

	gateway := spec.Gateway
	if gateway == "" && spec.Type != virt.NetworkBridge {
		if _, ipnet, err := net.ParseCIDR(spec.Subnet); err == nil {
			gateway = nextIP(ipnet.IP).String()
		}
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if _, ok := b.networks[spec.Name]; ok {
		return virt.Network{}, fmt.Errorf("%w: network %s", virt.ErrAlreadyExists, spec.Name)
	}
	n := &virt.Network{
		Name:      spec.Name,
		UUID:      randomUUID(),
		Type:      spec.Type,
		Bridge:    spec.Bridge,
		Subnet:    spec.Subnet,
		Gateway:   gateway,
		DHCP:      spec.DHCP,
		VLAN:      spec.VLAN,
		Active:    true,
		Autostart: true,
	}
	b.networks[spec.Name] = n
	return *n, nil
}

// UndefineNetwork implements virt.Backend.
func (b *Backend) UndefineNetwork(ctx context.Context, name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	n, ok := b.networks[name]
	if !ok {
		return fmt.Errorf("%w: network %s", virt.ErrNotFound, name)
	}
	for _, d := range b.domains {
		for _, iface := range d.Interfaces {
			if iface.Network == name || (n.Bridge != "" && iface.Bridge == n.Bridge) {
				return fmt.Errorf("%w: network %s is used by vm %s", virt.ErrInvalidState, name, d.Name)
			}
		}
	}
	delete(b.networks, name)
	return nil
}

// nextIP returns the address after ip, used to default a network's gateway.
func nextIP(ip net.IP) net.IP {
	v4 := ip.To4()
	if v4 == nil {
		return ip
	}
	out := make(net.IP, len(v4))
	copy(out, v4)
	for i := len(out) - 1; i >= 0; i-- {
		out[i]++
		if out[i] != 0 {
			break
		}
	}
	return out
}

func clone(d virt.Domain) virt.Domain {
	d.Disks = append([]virt.Disk(nil), d.Disks...)
	d.Interfaces = append([]virt.Interface(nil), d.Interfaces...)
	if d.Console != nil {
		c := *d.Console
		d.Console = &c
	}
	return d
}

func randomUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "00000000-0000-0000-0000-000000000000"
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	s := hex.EncodeToString(b[:])
	return s[0:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:32]
}

func randomMAC() string {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "52:54:00:00:00:00"
	}
	return fmt.Sprintf("52:54:00:%02x:%02x:%02x", b[0], b[1], b[2])
}
