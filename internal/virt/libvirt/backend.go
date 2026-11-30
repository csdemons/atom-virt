//go:build linux && cgo

// Package libvirt implements virt.Backend on top of libvirt/KVM.
//
// Everything libvirt-specific lives here. The REST layer above only sees
// virt.Backend, which is what makes the later move to a multi-node agent (and
// the swap of the storage driver to cetrafs) a change in this package rather
// than in the API.
package libvirt

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	lv "libvirt.org/go/libvirt"

	"atom-virt/internal/virt"
)

// Backend is a virt.Backend backed by libvirtd.
type Backend struct {
	mu      sync.Mutex
	conn    *lv.Connect
	uri     string
	qemuImg string
	// domainType is "kvm" on a real host and "qemu" where the domain must be
	// emulated - a nested VM without /dev/kvm, for instance. It is chosen once
	// at startup, because it decides how every domain XML begins.
	domainType string

	// cpuPrev is the previous cumulative CPU time per domain, used to turn
	// counters into percentages.
	cpuPrev   map[string]uint64
	cpuPrevAt time.Time
}

// New connects to libvirtd. An empty uri means qemu:///system, which is the
// system instance that owns the VMs on a KVM host.
//
// accel is "kvm", "tcg" or "auto": auto uses KVM when /dev/kvm is available and
// falls back to emulation, which is what makes the panel testable inside WSL2.
func New(uri, accel string) (virt.Backend, error) {
	if uri == "" {
		uri = "qemu:///system"
	}
	conn, err := lv.NewConnect(uri)
	if err != nil {
		return nil, fmt.Errorf("connect to %s: %w", uri, err)
	}
	qemuImg := os.Getenv("ATOM_VIRT_QEMU_IMG")
	if qemuImg == "" {
		qemuImg = "qemu-img"
	}
	domainType := domainTypeFor(accel)
	if domainType != "kvm" && strings.EqualFold(strings.TrimSpace(accel), "auto") {
		log.Printf("KVM недоступен (нет vmx/svm или /dev/kvm не отвечает): домены будут эмулироваться, это медленно")
	}
	return &Backend{
		conn:       conn,
		uri:        uri,
		qemuImg:    qemuImg,
		domainType: domainType,
		cpuPrev:    make(map[string]uint64),
	}, nil
}

// domainTypeFor maps the accelerator choice onto the domain type.
func domainTypeFor(accel string) string {
	switch strings.ToLower(strings.TrimSpace(accel)) {
	case "tcg", "qemu":
		return "qemu"
	case "kvm":
		return "kvm"
	}
	if kvmUsable() {
		return "kvm"
	}
	return "qemu"
}

// kvmUsable reports whether hardware acceleration will actually work.
//
// The device node is not enough: inside a nested VM without CPU virtualization
// flags /dev/kvm exists and the ioctl fails, which is exactly the WSL2 case.
// virt-host-validate calls this "Only emulated CPUs are available".
func kvmUsable() bool {
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()

	// KVM_GET_API_VERSION returns 12. Any error means KVM cannot run guests.
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), kvmGetAPIVersion, 0); errno != 0 {
		return false
	}
	return true
}

// kvmGetAPIVersion is KVM_GET_API_VERSION from linux/kvm.h.
const kvmGetAPIVersion = 0xAE00

// Name implements virt.Backend.
func (b *Backend) Name() string { return "libvirt" }

// Close releases the libvirt connection.
func (b *Backend) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.conn == nil {
		return nil
	}
	_, err := b.conn.Close()
	b.conn = nil
	return err
}

// connect returns a live connection, reconnecting once if libvirtd was
// restarted underneath us.
func (b *Backend) connect() (*lv.Connect, error) {
	if b.conn != nil {
		if alive, err := b.conn.IsAlive(); err == nil && alive {
			return b.conn, nil
		}
		b.conn.Close()
		b.conn = nil
	}
	conn, err := lv.NewConnect(b.uri)
	if err != nil {
		return nil, fmt.Errorf("connect to %s: %w", b.uri, err)
	}
	b.conn = conn
	return conn, nil
}

// List implements virt.Backend.
func (b *Backend) List(ctx context.Context) ([]virt.Domain, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	conn, err := b.connect()
	if err != nil {
		return nil, err
	}
	doms, err := conn.ListAllDomains(0)
	if err != nil {
		return nil, fmt.Errorf("list domains: %w", err)
	}
	out := make([]virt.Domain, 0, len(doms))
	for i := range doms {
		if ctx.Err() != nil {
			break
		}
		d := &doms[i]
		dm, derr := b.describe(d)
		if derr != nil {
			dm = virt.Domain{Name: "unknown", State: virt.StateUnknown}
		}
		out = append(out, dm)
		d.Free()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Get implements virt.Backend.
func (b *Backend) Get(ctx context.Context, name string) (virt.Domain, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, err := b.lookup(name)
	if err != nil {
		return virt.Domain{}, err
	}
	defer d.Free()
	return b.describe(d)
}

// Create implements virt.Backend.
func (b *Backend) Create(ctx context.Context, spec virt.Spec) (virt.Domain, error) {
	if err := spec.Validate(); err != nil {
		return virt.Domain{}, err
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	conn, err := b.connect()
	if err != nil {
		return virt.Domain{}, err
	}
	if existing, lerr := conn.LookupDomainByName(spec.Name); lerr == nil {
		existing.Free()
		return virt.Domain{}, fmt.Errorf("%w: %s", virt.ErrAlreadyExists, spec.Name)
	}
	if err := b.createDisk(spec); err != nil {
		return virt.Domain{}, err
	}
	d, err := conn.DomainDefineXML(buildDomainXMLWithType(spec, b.domainType))
	if err != nil {
		os.Remove(spec.DiskPath)
		return virt.Domain{}, fmt.Errorf("define domain: %w", err)
	}
	defer d.Free()
	return b.describe(d)
}

// DefineExisting implements virt.Backend.
// DumpMemory writes the guest's memory to path. The raw format is what crash
// analysis tools expect; a kdump-compressed image would need their tooling.
func (b *Backend) DumpMemory(ctx context.Context, name, path string) error {
	b.mu.Lock()
	dom, err := b.lookup(name)
	b.mu.Unlock()
	if err != nil {
		return err
	}
	defer dom.Free()

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := dom.CoreDumpWithFormat(path, lv.DOMAIN_CORE_DUMP_FORMAT_RAW, 0); err != nil {
		return fmt.Errorf("dump memory %s: %w", name, err)
	}
	return nil
}

// SetResources grows vCPUs and memory of a running domain.
//
// LIVE changes the running guest, CONFIG makes it survive a reboot: doing only
// one of them is how a machine ends up with 8 vCPUs now and 2 after restart.
func (b *Backend) SetResources(ctx context.Context, name string, vcpus, memoryMiB int) (virt.Domain, error) {
	b.mu.Lock()
	dom, err := b.lookup(name)
	b.mu.Unlock()
	if err != nil {
		return virt.Domain{}, err
	}
	defer dom.Free()

	if vcpus > 0 {
		flags := lv.DOMAIN_VCPU_LIVE | lv.DOMAIN_VCPU_CONFIG
		if err := dom.SetVcpusFlags(uint(vcpus), flags); err != nil {
			return virt.Domain{}, fmt.Errorf("set vcpus %s: %w", name, err)
		}
	}
	if memoryMiB > 0 {
		// SetMemoryFlags takes KiB.
		flags := lv.DOMAIN_MEM_LIVE | lv.DOMAIN_MEM_CONFIG
		if err := dom.SetMemoryFlags(uint64(memoryMiB)*1024, flags); err != nil {
			return virt.Domain{}, fmt.Errorf("set memory %s: %w", name, err)
		}
	}
	return b.Get(ctx, name)
}

// SetAutostart turns libvirt's own autostart flag on or off.
func (b *Backend) SetAutostart(ctx context.Context, name string, on bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	dom, err := b.lookup(name)
	if err != nil {
		return err
	}
	defer dom.Free()

	if err := dom.SetAutostart(on); err != nil {
		return fmt.Errorf("set autostart %s: %w", name, err)
	}
	return nil
}

// Update redefines a shut-off machine from its full spec.
func (b *Backend) Update(ctx context.Context, spec virt.Spec) (virt.Domain, error) {
	if !virt.NamePattern.MatchString(spec.Name) {
		return virt.Domain{}, fmt.Errorf("%w: name must match %s", virt.ErrInvalid, virt.NamePattern)
	}

	b.mu.Lock()

	conn, err := b.connect()
	if err != nil {
		b.mu.Unlock()
		return virt.Domain{}, err
	}

	dom, err := conn.LookupDomainByName(spec.Name)
	if err != nil {
		b.mu.Unlock()
		if errors.Is(err, lv.ERR_NO_DOMAIN) {
			return virt.Domain{}, fmt.Errorf("%w: %s", virt.ErrNotFound, spec.Name)
		}
		return virt.Domain{}, fmt.Errorf("lookup %s: %w", spec.Name, err)
	}

	st, _, err := dom.GetState()
	dom.Free()
	if err != nil {
		b.mu.Unlock()
		return virt.Domain{}, fmt.Errorf("state %s: %w", spec.Name, err)
	}
	if st != lv.DOMAIN_SHUTOFF {
		b.mu.Unlock()
		return virt.Domain{}, fmt.Errorf("%w: machine must be shut off", virt.ErrInvalidState)
	}

	// Redefining with the whole XML is deliberate: attach/detach of single
	// devices cannot express "this disk list, in this order", and the renderer
	// already knows how to build it.
	defined, err := conn.DomainDefineXML(buildDomainXMLWithType(spec, b.domainType))
	if err != nil {
		b.mu.Unlock()
		return virt.Domain{}, fmt.Errorf("redefine domain: %w", err)
	}

	// Describe the object we just defined while the lock is still held. Going
	// back through Get would take the same mutex and deadlock; it would also
	// re-look-up a domain that is already in hand.
	result, err := b.describe(defined)
	defined.Free()
	b.mu.Unlock()
	if err != nil {
		return virt.Domain{}, err
	}
	return result, nil
}

func (b *Backend) DefineExisting(ctx context.Context, spec virt.Spec) (virt.Domain, error) {
	if !virt.NamePattern.MatchString(spec.Name) {
		return virt.Domain{}, fmt.Errorf("%w: name must match %s", virt.ErrInvalid, virt.NamePattern)
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	conn, err := b.connect()
	if err != nil {
		return virt.Domain{}, err
	}
	if existing, lerr := conn.LookupDomainByName(spec.Name); lerr == nil {
		existing.Free()
		return virt.Domain{}, fmt.Errorf("%w: %s", virt.ErrAlreadyExists, spec.Name)
	}
	if _, err := os.Stat(spec.DiskPath); err != nil {
		return virt.Domain{}, fmt.Errorf("%w: disk %s: %v", virt.ErrInvalid, spec.DiskPath, err)
	}

	d, err := conn.DomainDefineXML(buildDomainXMLWithType(spec, b.domainType))
	if err != nil {
		return virt.Domain{}, fmt.Errorf("define domain: %w", err)
	}
	defer d.Free()
	return b.describe(d)
}

// Start implements virt.Backend.
func (b *Backend) Start(ctx context.Context, name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, err := b.lookup(name)
	if err != nil {
		return err
	}
	defer d.Free()
	if active, err := d.IsActive(); err == nil && active {
		return fmt.Errorf("%w: %s is already running", virt.ErrInvalidState, name)
	}
	if err := d.Create(); err != nil {
		return fmt.Errorf("start %s: %w", name, err)
	}
	return nil
}

// Shutdown implements virt.Backend.
func (b *Backend) Shutdown(ctx context.Context, name string, timeout time.Duration) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, err := b.lookup(name)
	if err != nil {
		return err
	}
	defer d.Free()
	if active, err := d.IsActive(); err == nil && !active {
		return fmt.Errorf("%w: %s is not running", virt.ErrInvalidState, name)
	}
	if err := d.ShutdownFlags(lv.DOMAIN_SHUTDOWN_ACPI_POWER_BTN); err != nil {
		return fmt.Errorf("send acpi shutdown to %s: %w", name, err)
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if st, _, err := d.GetState(); err == nil && st == lv.DOMAIN_SHUTOFF {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("guest %s did not shut down within %s", name, timeout)
}

// Stop implements virt.Backend.
func (b *Backend) Stop(ctx context.Context, name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, err := b.lookup(name)
	if err != nil {
		return err
	}
	defer d.Free()
	active, err := d.IsActive()
	if err != nil {
		return fmt.Errorf("state of %s: %w", name, err)
	}
	if !active {
		return fmt.Errorf("%w: %s is not running", virt.ErrInvalidState, name)
	}
	if err := d.Destroy(); err != nil {
		return fmt.Errorf("stop %s: %w", name, err)
	}
	return nil
}

// Reboot implements virt.Backend.
func (b *Backend) Reboot(ctx context.Context, name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, err := b.lookup(name)
	if err != nil {
		return err
	}
	defer d.Free()
	active, err := d.IsActive()
	if err != nil {
		return fmt.Errorf("state of %s: %w", name, err)
	}
	if !active {
		return fmt.Errorf("%w: %s is not running", virt.ErrInvalidState, name)
	}
	if err := d.Reboot(0); err != nil {
		return fmt.Errorf("reboot %s: %w", name, err)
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

	conn, err := b.connect()
	if err != nil {
		return virt.Domain{}, err
	}
	src, err := b.lookup(source)
	if err != nil {
		return virt.Domain{}, err
	}
	defer src.Free()

	if active, _ := src.IsActive(); active {
		return virt.Domain{}, fmt.Errorf("%w: shut %s down before cloning it", virt.ErrInvalidState, source)
	}
	if existing, lerr := conn.LookupDomainByName(spec.Name); lerr == nil {
		existing.Free()
		return virt.Domain{}, fmt.Errorf("%w: %s", virt.ErrAlreadyExists, spec.Name)
	}

	desc, err := src.GetXMLDesc(0)
	if err != nil {
		return virt.Domain{}, fmt.Errorf("xml of %s: %w", source, err)
	}
	p := parseDomainXML(desc)
	disks := p.disks()
	if len(disks) == 0 {
		return virt.Domain{}, fmt.Errorf("%w: %s has no disks", virt.ErrInvalid, source)
	}

	targetDir := spec.TargetDir
	if targetDir == "" {
		targetDir = filepath.Dir(disks[0].Path)
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return virt.Domain{}, fmt.Errorf("create %s: %w", targetDir, err)
	}
	target := filepath.Join(targetDir, spec.Name+".qcow2")
	if _, err := os.Stat(target); err == nil {
		return virt.Domain{}, fmt.Errorf("%w: %s already exists", virt.ErrInvalid, target)
	}

	// convert flattens the snapshot chain: a clone starts with a clean disk and
	// does not inherit every restore point of its parent.
	if out, err := exec.Command(b.qemuImg, "convert", "-O", "qcow2", disks[0].Path, target).CombinedOutput(); err != nil {
		os.Remove(target)
		return virt.Domain{}, fmt.Errorf("copy disk: %v: %s", err, strings.TrimSpace(string(out)))
	}

	network, bridge := spec.Network, ""
	if network == "" {
		for _, iface := range p.interfaces() {
			if iface.Network != "" {
				network = iface.Network
			}
			if iface.Bridge != "" {
				bridge = iface.Bridge
			}
		}
	}

	newSpec := virt.Spec{
		Name:         spec.Name,
		MemoryMiB:    p.Memory.MiB(),
		VCPUs:        p.vcpus(),
		MaxVCPUs:     p.maxVCPUs(),
		MaxMemoryMiB: p.MaxMemory.MiB(),
		DiskPath:     target,
		DiskFormat:   "qcow2",
		Network:      network,
		Bridge:       bridge,
		MAC:          spec.MAC,
		Firmware:     p.firmware(),
		SecureBoot:   p.secureBoot(),
		TPM:          p.hasTPM(),
		PinCPUs:      p.pinCPUs(),
		HostDevices:  p.hostDevices(),
		HugePages:    p.hugePages(),
		NUMANode:     p.numaNode(),
	}
	if newSpec.MemoryMiB <= 0 {
		newSpec.MemoryMiB = 1024
	}
	if newSpec.VCPUs <= 0 {
		newSpec.VCPUs = 1
	}

	d, err := conn.DomainDefineXML(buildDomainXMLWithType(newSpec, b.domainType))
	if err != nil {
		os.Remove(target)
		return virt.Domain{}, fmt.Errorf("define clone: %w", err)
	}
	defer d.Free()
	return b.describe(d)
}

// CopyDisk implements virt.Backend.
func (b *Backend) CopyDisk(ctx context.Context, name, target string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, err := b.lookup(name)
	if err != nil {
		return err
	}
	defer d.Free()

	if active, _ := d.IsActive(); active {
		return fmt.Errorf("%w: shut %s down before copying its disk", virt.ErrInvalidState, name)
	}
	desc, err := d.GetXMLDesc(0)
	if err != nil {
		return fmt.Errorf("xml of %s: %w", name, err)
	}
	disks := parseDomainXML(desc).disks()
	if len(disks) == 0 {
		return fmt.Errorf("%w: %s has no disks", virt.ErrInvalid, name)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(target), err)
	}
	if _, err := os.Stat(target); err == nil {
		return fmt.Errorf("%w: %s already exists", virt.ErrInvalid, target)
	}
	if out, err := exec.Command(b.qemuImg, "convert", "-O", "qcow2", disks[0].Path, target).CombinedOutput(); err != nil {
		os.Remove(target)
		return fmt.Errorf("copy disk: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Undefine implements virt.Backend.
func (b *Backend) Undefine(ctx context.Context, name string, removeDisks bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, err := b.lookup(name)
	if err != nil {
		return err
	}
	defer d.Free()

	active, err := d.IsActive()
	if err != nil {
		return fmt.Errorf("state of %s: %w", name, err)
	}
	if active {
		return fmt.Errorf("%w: stop %s before removing it", virt.ErrInvalidState, name)
	}

	// Collect disk paths before the definition disappears.
	var diskPaths []string
	if removeDisks {
		if desc, err := d.GetXMLDesc(0); err == nil {
			diskPaths = parseDomainXML(desc).diskFiles()
		}
	}

	if err := d.UndefineFlags(lv.DOMAIN_UNDEFINE_SNAPSHOTS_METADATA); err != nil {
		return fmt.Errorf("undefine %s: %w", name, err)
	}
	for _, p := range diskPaths {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove disk %s: %w", p, err)
		}
	}
	return nil
}

// Snapshot implements virt.Backend.
func (b *Backend) Snapshot(ctx context.Context, name string, spec virt.SnapshotSpec) error {
	if spec.Name == "" {
		return fmt.Errorf("%w: snapshot name is required", virt.ErrInvalid)
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	d, err := b.lookup(name)
	if err != nil {
		return err
	}
	defer d.Free()

	active, _ := d.IsActive()
	flags := lv.DomainSnapshotCreateFlags(0)
	if active {
		// QUIESCE freezes the guest filesystem through the agent for the
		// duration of the snapshot; DISK_ONLY keeps the guest running and
		// stores no RAM, which is crash-consistent but cheap.
		if spec.Quiesce {
			flags |= lv.DOMAIN_SNAPSHOT_CREATE_QUIESCE
		}
		if !spec.Memory {
			flags |= lv.DOMAIN_SNAPSHOT_CREATE_DISK_ONLY
		}
	}

	snapXML := fmt.Sprintf("<domainsnapshot><name>%s</name><description>atom-virt</description></domainsnapshot>", esc(spec.Name))
	s, err := d.CreateSnapshotXML(snapXML, flags)
	if err != nil {
		return fmt.Errorf("snapshot %s: %w", name, err)
	}
	s.Free()
	return nil
}

// RevertSnapshot implements virt.Backend.
func (b *Backend) RevertSnapshot(ctx context.Context, name, snapshot string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, err := b.lookup(name)
	if err != nil {
		return err
	}
	defer d.Free()

	s, err := d.SnapshotLookupByName(snapshot, 0)
	if err != nil {
		if errors.Is(err, lv.ERR_NO_DOMAIN_SNAPSHOT) {
			return fmt.Errorf("%w: snapshot %s", virt.ErrNotFound, snapshot)
		}
		return fmt.Errorf("lookup snapshot %s: %w", snapshot, err)
	}
	defer s.Free()

	if err := s.RevertToSnapshot(0); err != nil {
		return fmt.Errorf("revert %s: %w", snapshot, err)
	}
	return nil
}

// DeleteSnapshot implements virt.Backend.
func (b *Backend) DeleteSnapshot(ctx context.Context, name, snapshot string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, err := b.lookup(name)
	if err != nil {
		return err
	}
	defer d.Free()

	s, err := d.SnapshotLookupByName(snapshot, 0)
	if err != nil {
		if errors.Is(err, lv.ERR_NO_DOMAIN_SNAPSHOT) {
			return fmt.Errorf("%w: snapshot %s", virt.ErrNotFound, snapshot)
		}
		return fmt.Errorf("lookup snapshot %s: %w", snapshot, err)
	}
	defer s.Free()

	// Deleting a snapshot that has children would have to merge the chain.
	// Refuse instead: the operator should decide which points to keep, and a
	// silent merge of someone's disk images is not a decision to take here.
	if err := s.Delete(0); err != nil {
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "children") || strings.Contains(lower, "descendant") {
			return fmt.Errorf("%w: snapshot %s has newer snapshots; delete them first", virt.ErrInvalidState, snapshot)
		}
		return fmt.Errorf("delete snapshot %s: %w", snapshot, err)
	}
	return nil
}

// Snapshots implements virt.Backend.
func (b *Backend) Snapshots(ctx context.Context, name string) ([]virt.Snapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, err := b.lookup(name)
	if err != nil {
		return nil, err
	}
	defer d.Free()

	snaps, err := d.ListAllSnapshots(0)
	if err != nil {
		return nil, fmt.Errorf("list snapshots of %s: %w", name, err)
	}
	out := make([]virt.Snapshot, 0, len(snaps))
	for i := range snaps {
		s := &snaps[i]
		sn, _ := s.GetName()
		cur, _ := s.IsCurrent(0)

		created := time.Time{}
		hasMemory := false
		if desc, err := s.GetXMLDesc(0); err == nil {
			parsed := parseSnapshotXML(desc)
			hasMemory = parsed.hasMemory()
			if secs, err := strconv.ParseInt(strings.TrimSpace(parsed.CreationTime), 10, 64); err == nil && secs > 0 {
				created = time.Unix(secs, 0).UTC()
			}
		}
		out = append(out, virt.Snapshot{Name: sn, CreatedAt: created, Current: cur, Memory: hasMemory})
		s.Free()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

// --- networks ---------------------------------------------------------------

// ListNetworks implements virt.Backend.
func (b *Backend) ListNetworks(ctx context.Context) ([]virt.Network, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	conn, err := b.connect()
	if err != nil {
		return nil, err
	}
	nets, err := conn.ListAllNetworks(0)
	if err != nil {
		return nil, fmt.Errorf("list networks: %w", err)
	}
	out := make([]virt.Network, 0, len(nets))
	for i := range nets {
		n := &nets[i]
		if nw, derr := b.describeNetwork(n); derr == nil {
			out = append(out, nw)
		}
		n.Free()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// GetNetwork implements virt.Backend.
func (b *Backend) GetNetwork(ctx context.Context, name string) (virt.Network, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	n, err := b.lookupNetwork(name)
	if err != nil {
		return virt.Network{}, err
	}
	defer n.Free()
	return b.describeNetwork(n)
}

// DefineNetwork implements virt.Backend.
func (b *Backend) DefineNetwork(ctx context.Context, spec virt.NetworkSpec) (virt.Network, error) {
	if err := spec.Validate(); err != nil {
		return virt.Network{}, err
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	conn, err := b.connect()
	if err != nil {
		return virt.Network{}, err
	}
	if existing, lerr := conn.LookupNetworkByName(spec.Name); lerr == nil {
		existing.Free()
		return virt.Network{}, fmt.Errorf("%w: network %s", virt.ErrAlreadyExists, spec.Name)
	}

	n, err := conn.NetworkDefineXML(buildNetworkXML(spec))
	if err != nil {
		return virt.Network{}, fmt.Errorf("define network: %w", err)
	}
	defer n.Free()

	if active, _ := n.IsActive(); !active {
		if err := n.Create(); err != nil {
			// A definition that cannot start would block every later attempt
			// with "already exists", so remove it.
			_ = n.Undefine()
			return virt.Network{}, fmt.Errorf("start network: %w", err)
		}
	}
	// Best effort: a network that works but does not autostart is a warning,
	// not a failure.
	_ = n.SetAutostart(true)

	return b.describeNetwork(n)
}

// UndefineNetwork implements virt.Backend.
func (b *Backend) UndefineNetwork(ctx context.Context, name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	n, err := b.lookupNetwork(name)
	if err != nil {
		return err
	}
	defer n.Free()

	// Refuse while a running domain is attached: removing the network under a
	// live VM silently cuts it off, and libvirt leaves a dangling interface.
	usedBy := ""
	if conn, cerr := b.connect(); cerr == nil {
		if doms, derr := conn.ListAllDomains(0); derr == nil {
			for i := range doms {
				d := &doms[i]
				if active, _ := d.IsActive(); active && usedBy == "" {
					if desc, xerr := d.GetXMLDesc(0); xerr == nil {
						for _, iface := range parseDomainXML(desc).interfaces() {
							if iface.Network == name {
								usedBy, _ = d.GetName()
								break
							}
						}
					}
				}
				d.Free()
			}
		}
	}
	if usedBy != "" {
		return fmt.Errorf("%w: network %s is used by vm %s", virt.ErrInvalidState, name, usedBy)
	}

	if active, _ := n.IsActive(); active {
		if err := n.Destroy(); err != nil {
			return fmt.Errorf("stop network %s: %w", name, err)
		}
	}
	if err := n.Undefine(); err != nil {
		return fmt.Errorf("undefine network %s: %w", name, err)
	}
	return nil
}

func (b *Backend) lookupNetwork(name string) (*lv.Network, error) {
	conn, err := b.connect()
	if err != nil {
		return nil, err
	}
	n, err := conn.LookupNetworkByName(name)
	if err != nil {
		if errors.Is(err, lv.ERR_NO_NETWORK) {
			return nil, fmt.Errorf("%w: network %s", virt.ErrNotFound, name)
		}
		return nil, fmt.Errorf("lookup network %s: %w", name, err)
	}
	return n, nil
}

func (b *Backend) describeNetwork(n *lv.Network) (virt.Network, error) {
	name, err := n.GetName()
	if err != nil {
		return virt.Network{}, fmt.Errorf("network name: %w", err)
	}
	uuid, _ := n.GetUUIDString()
	active, _ := n.IsActive()
	autostart, _ := n.GetAutostart()
	desc, err := n.GetXMLDesc(0)
	if err != nil {
		return virt.Network{}, fmt.Errorf("xml of network %s: %w", name, err)
	}
	p := parseNetworkXML(desc)

	return virt.Network{
		Name:      name,
		UUID:      uuid,
		Type:      p.networkType(),
		Bridge:    p.Bridge.Name,
		Subnet:    p.subnet(),
		Gateway:   p.IP.Address,
		DHCP:      p.IP.DHCP != nil,
		VLAN:      p.vlan(),
		Active:    active,
		Autostart: autostart,
	}, nil
}

// buildNetworkXML renders a libvirt network definition. The bridge name is left
// to libvirt for nat and routed networks: it picks virbrN, which avoids
// colliding with a host bridge an administrator created by hand.
func buildNetworkXML(spec virt.NetworkSpec) string {
	var b strings.Builder
	b.WriteString("<network>\n")
	fmt.Fprintf(&b, "  <name>%s</name>\n", esc(spec.Name))

	switch spec.Type {
	case virt.NetworkNAT:
		b.WriteString("  <forward mode='nat'/>\n")
	case virt.NetworkRouted:
		b.WriteString("  <forward mode='route'/>\n")
	case virt.NetworkBridge:
		b.WriteString("  <forward mode='bridge'/>\n")
		fmt.Fprintf(&b, "  <bridge name='%s'/>\n", esc(spec.Bridge))
		if spec.VLAN > 0 {
			fmt.Fprintf(&b, "  <vlan>\n    <tag id='%d'/>\n  </vlan>\n", spec.VLAN)
		}
	}

	if spec.Type != virt.NetworkBridge {
		addr, netmask, start, end, hasDHCP := subnetParams(spec)
		fmt.Fprintf(&b, "  <ip address='%s' netmask='%s'>\n", esc(addr), esc(netmask))
		if spec.DHCP && hasDHCP {
			fmt.Fprintf(&b, "    <dhcp>\n      <range start='%s' end='%s'/>\n    </dhcp>\n", esc(start), esc(end))
		}
		b.WriteString("  </ip>\n")
	}

	b.WriteString("</network>\n")
	return b.String()
}

// subnetParams turns a CIDR into the address, netmask and DHCP pool libvirt
// wants. The pool takes the middle half of the subnet, which leaves the low
// addresses for infrastructure and the high ones for statics.
func subnetParams(spec virt.NetworkSpec) (addr, netmask, start, end string, hasDHCP bool) {
	_, ipnet, err := net.ParseCIDR(spec.Subnet)
	if err != nil {
		return "0.0.0.0", "255.255.255.0", "", "", false
	}
	ones, bits := ipnet.Mask.Size()
	if bits != 32 {
		return "0.0.0.0", "255.255.255.0", "", "", false
	}
	size := uint32(1) << uint(32-ones)
	base := binary.BigEndian.Uint32(ipnet.IP.To4())

	addr = spec.Gateway
	if addr == "" {
		addr = uint32ToIP(base + 1).String()
	}
	netmask = net.IP(ipnet.Mask).String()

	if size >= 8 {
		start = uint32ToIP(base + size/4).String()
		end = uint32ToIP(base + size/2 - 1).String()
		hasDHCP = true
	}
	return addr, netmask, start, end, hasDHCP
}

func uint32ToIP(v uint32) net.IP {
	return net.IPv4(byte(v>>24), byte(v>>16), byte(v>>8), byte(v)).To4()
}

// --- network XML parsing ----------------------------------------------------

type networkDesc struct {
	XMLName xml.Name `xml:"network"`
	Name    string   `xml:"name"`
	Forward struct {
		Mode string `xml:"mode,attr"`
	} `xml:"forward"`
	Bridge struct {
		Name string `xml:"name,attr"`
	} `xml:"bridge"`
	VLAN struct {
		Tags []struct {
			ID int `xml:"id,attr"`
		} `xml:"tag"`
	} `xml:"vlan"`
	IP struct {
		Address string `xml:"address,attr"`
		Netmask string `xml:"netmask,attr"`
		Prefix  int    `xml:"prefix,attr"`
		DHCP    *struct {
			Range struct {
				Start string `xml:"start,attr"`
				End   string `xml:"end,attr"`
			} `xml:"range"`
		} `xml:"dhcp"`
	} `xml:"ip"`
}

func parseNetworkXML(s string) networkDesc {
	var d networkDesc
	_ = xml.Unmarshal([]byte(s), &d)
	return d
}

func (d networkDesc) networkType() string {
	switch d.Forward.Mode {
	case "nat":
		return virt.NetworkNAT
	case "route":
		return virt.NetworkRouted
	case "bridge":
		return virt.NetworkBridge
	}
	return "isolated"
}

func (d networkDesc) vlan() int {
	if len(d.VLAN.Tags) == 0 {
		return 0
	}
	return d.VLAN.Tags[0].ID
}

func (d networkDesc) subnet() string {
	if d.IP.Address == "" {
		return ""
	}
	ones := 0
	switch {
	case d.IP.Netmask != "":
		if mask := net.ParseIP(d.IP.Netmask).To4(); mask != nil {
			if o, bits := net.IPMask(mask).Size(); bits == 32 {
				ones = o
			}
		}
	case d.IP.Prefix > 0:
		ones = d.IP.Prefix
	default:
		return ""
	}
	return fmt.Sprintf("%s/%d", d.IP.Address, ones)
}

// VMStats implements virt.VMStatter.
//
// The domain handles inside DomainStats are owned by libvirt and must not be
// freed by the caller, so only the name is taken from them.
func (b *Backend) VMStats(ctx context.Context) (map[string]virt.VMStat, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	conn, err := b.connect()
	if err != nil {
		return nil, err
	}
	stats, err := conn.GetAllDomainStats(
		[]*lv.Domain{},
		lv.DOMAIN_STATS_STATE|lv.DOMAIN_STATS_CPU_TOTAL|lv.DOMAIN_STATS_BALLOON,
		0,
	)
	if err != nil {
		return nil, fmt.Errorf("domain stats: %w", err)
	}

	now := time.Now()
	out := make(map[string]virt.VMStat, len(stats))
	prev := make(map[string]uint64, len(stats))
	for i := range stats {
		st := &stats[i]
		if st.Domain == nil {
			continue
		}
		name, nerr := st.Domain.GetName()
		if nerr != nil {
			continue
		}

		var cpuTime uint64
		if st.Cpu != nil && st.Cpu.TimeSet {
			cpuTime = st.Cpu.Time
		}
		prev[name] = cpuTime

		stat := virt.VMStat{}
		if old, ok := b.cpuPrev[name]; ok && cpuTime >= old {
			if dt := now.Sub(b.cpuPrevAt).Seconds(); dt > 0 {
				// Cpu.Time is in nanoseconds of CPU time across all vCPUs.
				stat.CPUPercent = float64(cpuTime-old) / 1e9 / dt * 100
			}
		}
		if st.Balloon != nil {
			if st.Balloon.CurrentSet {
				stat.MemUsedMiB = int(st.Balloon.Current / 1024)
			}
			if st.Balloon.MaximumSet {
				stat.MemMaxMiB = int(st.Balloon.Maximum / 1024)
			}
		}
		out[name] = stat
	}
	b.cpuPrev = prev
	b.cpuPrevAt = now
	return out, nil
}

// --- guest agent ------------------------------------------------------------

// AgentInfo implements virt.Agenter. An unreachable agent is reported in the
// result, not returned as an error: most VMs simply have none installed, and
// that is not a failure of the call.
func (b *Backend) AgentInfo(ctx context.Context, name string) (virt.AgentInfo, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, err := b.lookup(name)
	if err != nil {
		return virt.AgentInfo{}, err
	}
	defer d.Free()

	info := virt.AgentInfo{}
	raw, err := agentCommand(d, `{"execute":"guest-get-host-name"}`)
	if err != nil {
		info.Error = err.Error()
		return info, nil
	}
	info.Reachable = true

	var host struct {
		Hostname string `json:"hostname"`
	}
	if err := json.Unmarshal(raw, &host); err == nil {
		info.Hostname = host.Hostname
	}

	if raw, err := agentCommand(d, `{"execute":"guest-info"}`); err == nil {
		var gi struct {
			Version string `json:"version"`
		}
		if err := json.Unmarshal(raw, &gi); err == nil {
			info.Version = gi.Version
		}
	}

	if raw, err := agentCommand(d, `{"execute":"guest-network-get-interfaces"}`); err == nil {
		var ifaces []struct {
			Name string `json:"name"`
			IPs  []struct {
				Type    string `json:"ip-address-type"`
				Address string `json:"ip-address"`
			} `json:"ip-addresses"`
		}
		if err := json.Unmarshal(raw, &ifaces); err == nil {
			for _, iface := range ifaces {
				if iface.Name == "lo" {
					continue
				}
				for _, addr := range iface.IPs {
					if addr.Type != "ipv4" || addr.Address == "" || strings.HasPrefix(addr.Address, "127.") {
						continue
					}
					info.IPs = append(info.IPs, addr.Address)
				}
			}
		}
	}
	return info, nil
}

// FreezeFS implements virt.Agenter.
func (b *Backend) FreezeFS(ctx context.Context, name string, freeze bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	d, err := b.lookup(name)
	if err != nil {
		return err
	}
	defer d.Free()

	command := `{"execute":"guest-fsfreeze-freeze"}`
	if !freeze {
		command = `{"execute":"guest-fsfreeze-thaw"}`
	}
	if _, err := agentCommand(d, command); err != nil {
		return fmt.Errorf("fsfreeze (freeze=%v): %w", freeze, err)
	}
	return nil
}

// agentCommand runs one qemu-guest-agent command and unwraps its reply.
func agentCommand(d *lv.Domain, command string) (json.RawMessage, error) {
	out, err := d.QemuAgentCommand(command, lv.DOMAIN_QEMU_AGENT_COMMAND_DEFAULT, 0)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Return json.RawMessage `json:"return"`
		Error  *struct {
			Class string `json:"class"`
			Desc  string `json:"desc"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(out), &envelope); err != nil {
		return nil, fmt.Errorf("decode agent reply: %w", err)
	}
	if envelope.Error != nil {
		return nil, fmt.Errorf("%s: %s", envelope.Error.Class, envelope.Error.Desc)
	}
	return envelope.Return, nil
}

func (b *Backend) lookup(name string) (*lv.Domain, error) {
	conn, err := b.connect()
	if err != nil {
		return nil, err
	}
	d, err := conn.LookupDomainByName(name)
	if err != nil {
		if errors.Is(err, lv.ERR_NO_DOMAIN) {
			return nil, fmt.Errorf("%w: %s", virt.ErrNotFound, name)
		}
		return nil, fmt.Errorf("lookup %s: %w", name, err)
	}
	return d, nil
}

func (b *Backend) describe(d *lv.Domain) (virt.Domain, error) {
	name, err := d.GetName()
	if err != nil {
		return virt.Domain{}, fmt.Errorf("domain name: %w", err)
	}
	uuid, _ := d.GetUUIDString()
	st, _, err := d.GetState()
	if err != nil {
		return virt.Domain{}, fmt.Errorf("state of %s: %w", name, err)
	}
	desc, err := d.GetXMLDesc(0)
	if err != nil {
		return virt.Domain{}, fmt.Errorf("xml of %s: %w", name, err)
	}
	p := parseDomainXML(desc)

	dom := virt.Domain{
		Name:             name,
		UUID:             uuid,
		State:            mapState(st),
		MemoryMiB:        p.Memory.MiB(),
		VCPUs:            p.vcpus(),
		MaxVCPUs:         p.maxVCPUs(),
		MaxMemoryMiB:     p.MaxMemory.MiB(),
		MemoryCurrentMiB: p.CurrentMemory.MiB(),
		CPUQuotaPercent:  p.cpuQuotaPercent(),
		MemHardLimitMiB:  p.MemTune.HardLimit.MiB(),
		Persistent:       true,
		Disks:            p.disks(),
		Interfaces:       p.interfaces(),
		ISO:              p.isoPath(),
		Firmware:         p.firmware(),
		SecureBoot:       p.secureBoot(),
		TPM:              p.hasTPM(),
		PinCPUs:          p.pinCPUs(),
		HostDevices:      p.hostDevices(),
		HugePages:        p.hugePages(),
		NUMANode:         p.numaNode(),
	}
	if autostart, err := d.GetAutostart(); err == nil {
		dom.Autostart = autostart
	}
	if dom.State == virt.StateRunning {
		if c, ok := p.console(); ok {
			dom.Console = &c
		}
	}
	return dom, nil
}

func (b *Backend) createDisk(spec virt.Spec) error {
	// An empty BaseImage means a blank disk: the panel can create a machine
	// without a template, which is how a guest is installed from an ISO.
	if spec.BaseImage == "" && spec.DiskSizeGiB <= 0 {
		return fmt.Errorf("%w: нужен либо шаблон, либо размер диска", virt.ErrInvalid)
	}
	if spec.BaseImage != "" {
		if _, err := os.Stat(spec.BaseImage); err != nil {
			return fmt.Errorf("%w: base image %s: %v", virt.ErrInvalid, spec.BaseImage, err)
		}
	}
	if spec.ISO != "" {
		if _, err := os.Stat(spec.ISO); err != nil {
			return fmt.Errorf("%w: iso %s: %v", virt.ErrInvalid, spec.ISO, err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(spec.DiskPath), 0o755); err != nil {
		return fmt.Errorf("create disk directory: %w", err)
	}
	if _, err := os.Stat(spec.DiskPath); err == nil {
		return fmt.Errorf("%w: disk %s already exists", virt.ErrInvalid, spec.DiskPath)
	}
	args := []string{"create", "-f", spec.DiskFormat}
	if spec.BaseImage != "" {
		args = append(args, "-b", spec.BaseImage, "-F", spec.BackingFormat())
	}
	args = append(args, spec.DiskPath)
	if spec.DiskSizeGiB > 0 {
		args = append(args, fmt.Sprintf("%dG", spec.DiskSizeGiB))
	}
	if out, err := exec.Command(b.qemuImg, args...).CombinedOutput(); err != nil {
		return fmt.Errorf("qemu-img create: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func mapState(s lv.DomainState) virt.State {
	switch s {
	case lv.DOMAIN_RUNNING, lv.DOMAIN_BLOCKED:
		return virt.StateRunning
	case lv.DOMAIN_PAUSED, lv.DOMAIN_PMSUSPENDED:
		return virt.StatePaused
	case lv.DOMAIN_SHUTDOWN, lv.DOMAIN_SHUTOFF:
		return virt.StateShutoff
	case lv.DOMAIN_CRASHED:
		return virt.StateCrashed
	}
	return virt.StateUnknown
}

// --- domain XML parsing -----------------------------------------------------

type domainDesc struct {
	XMLName       xml.Name   `xml:"domain"`
	Name          string     `xml:"name"`
	UUID          string     `xml:"uuid"`
	CreationTime  string     `xml:"creationTime"`
	Memory        memValue   `xml:"memory"`
	CurrentMemory memValue   `xml:"currentMemory"`
	MaxMemory     memValue   `xml:"maxMemory"`
	VCPU          vcpuDesc   `xml:"vcpu"`
	Devices       devicesXML `xml:"devices"`
	OS            struct {
		Firmware string `xml:"firmware,attr"`
		Loader   struct {
			Secure string `xml:"secure,attr"`
		} `xml:"loader"`
	} `xml:"os"`
	Features struct {
		SMM *struct {
			State string `xml:"state,attr"`
		} `xml:"smm"`
	} `xml:"features"`
	MemoryBacking *struct {
		HugePages *struct{} `xml:"hugepages"`
	} `xml:"memoryBacking"`
	CPUTune struct {
		VCPUPin []struct {
			Cpuset string `xml:"cpuset,attr"`
		} `xml:"vcpupin"`
		Quota  int64 `xml:"quota"`
		Period int64 `xml:"period"`
	} `xml:"cputune"`
	MemTune struct {
		HardLimit memValue `xml:"hard_limit"`
	} `xml:"memtune"`
	NUMATune struct {
		Memory struct {
			Nodeset string `xml:"nodeset,attr"`
		} `xml:"memory"`
	} `xml:"numatune"`
}

// pinCPUs recovers the distinct cpusets used by the vCPU pins.
func (d domainDesc) pinCPUs() string {
	seen := make(map[string]bool, len(d.CPUTune.VCPUPin))
	out := make([]string, 0, len(d.CPUTune.VCPUPin))
	for _, pin := range d.CPUTune.VCPUPin {
		if pin.Cpuset == "" || seen[pin.Cpuset] {
			continue
		}
		seen[pin.Cpuset] = true
		out = append(out, pin.Cpuset)
	}
	return strings.Join(out, ",")
}

func (d domainDesc) hugePages() bool {
	return d.MemoryBacking != nil && d.MemoryBacking.HugePages != nil
}

func (d domainDesc) numaNode() string { return d.NUMATune.Memory.Nodeset }

// firmware reports what the domain boots with. libvirt may return either the
// firmware attribute we set or the expanded loader element, so both count.
func (d domainDesc) firmware() string {
	if d.OS.Firmware == "efi" || d.OS.Loader.Secure != "" {
		return virt.FirmwareEFI
	}
	return virt.FirmwareBIOS
}

func (d domainDesc) secureBoot() bool {
	return d.OS.Loader.Secure == "yes" || (d.Features.SMM != nil && d.Features.SMM.State == "on")
}

func (d domainDesc) hasTPM() bool { return len(d.Devices.TPM) > 0 }

type memValue struct {
	Value string `xml:",chardata"`
	Unit  string `xml:"unit,attr"`
}

// MiB converts the memory element to mebibytes. libvirt writes KiB when no
// unit is given, which is why the default branch divides.
func (m memValue) MiB() int {
	v, err := strconv.ParseInt(strings.TrimSpace(m.Value), 10, 64)
	if err != nil {
		return 0
	}
	switch strings.ToLower(m.Unit) {
	case "mib":
		return int(v)
	case "gib":
		return int(v * 1024)
	case "tib":
		return int(v * 1024 * 1024)
	case "b", "bytes":
		return int(v / (1024 * 1024))
	default: // kib, or no unit
		return int(v / 1024)
	}
}

type devicesXML struct {
	Disks      []diskXML     `xml:"disk"`
	Interfaces []ifaceXML    `xml:"interface"`
	Graphics   []graphicsXML `xml:"graphics"`
	Hostdev    []hostdevXML  `xml:"hostdev"`
	TPM        []struct {
		Model string `xml:"model,attr"`
	} `xml:"tpm"`
}

// hostdevXML is a PCI device handed to the guest.
type hostdevXML struct {
	Source struct {
		Address struct {
			Domain   string `xml:"domain,attr"`
			Bus      string `xml:"bus,attr"`
			Slot     string `xml:"slot,attr"`
			Function string `xml:"function,attr"`
		} `xml:"address"`
	} `xml:"source"`
}

// hostDevices formats the passthrough devices the way the API uses them.
func (d domainDesc) hostDevices() []string {
	out := make([]string, 0, len(d.Devices.Hostdev))
	for _, h := range d.Devices.Hostdev {
		a := h.Source.Address
		out = append(out, fmt.Sprintf("%s:%s:%s.%s",
			trimHex(a.Domain, 4), trimHex(a.Bus, 2), trimHex(a.Slot, 2), trimHex(a.Function, 1)))
	}
	return out
}

// cpuQuotaPercent turns libvirt's quota/period pair back into a percentage of
// one core.
func (d domainDesc) cpuQuotaPercent() int {
	if d.CPUTune.Quota <= 0 || d.CPUTune.Period <= 0 {
		return 0
	}
	return int(d.CPUTune.Quota * 100 / d.CPUTune.Period)
}

// trimHex turns "0x01" into a fixed-width address component.
func trimHex(v string, width int) string {
	v = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(v)), "0x")
	for len(v) < width {
		v = "0" + v
	}
	return v
}

type diskXML struct {
	Type   string `xml:"type,attr"`
	Device string `xml:"device,attr"`
	Driver struct {
		Name string `xml:"name,attr"`
		Type string `xml:"type,attr"`
	} `xml:"driver"`
	Source struct {
		File string `xml:"file,attr"`
		Dev  string `xml:"dev,attr"`
	} `xml:"source"`
	Target struct {
		Dev string `xml:"dev,attr"`
		Bus string `xml:"bus,attr"`
	} `xml:"target"`
}

type ifaceXML struct {
	Type string `xml:"type,attr"`
	MAC  struct {
		Address string `xml:"address,attr"`
	} `xml:"mac"`
	Source struct {
		Bridge  string `xml:"bridge,attr"`
		Network string `xml:"network,attr"`
	} `xml:"source"`
	Model struct {
		Type string `xml:"type,attr"`
	} `xml:"model"`
}

type graphicsXML struct {
	Type   string `xml:"type,attr"`
	Port   int    `xml:"port,attr"`
	Listen string `xml:"listen,attr"`
	Addr   struct {
		Address string `xml:"address,attr"`
	} `xml:"listen"`
}

func parseDomainXML(s string) domainDesc {
	var d domainDesc
	_ = xml.Unmarshal([]byte(s), &d)
	return d
}

// snapshotDesc is deliberately a separate type: a snapshot's XML root is
// <domainsnapshot>, and unmarshalling it into a domain struct fails.
type snapshotDesc struct {
	XMLName      xml.Name `xml:"domainsnapshot"`
	CreationTime string   `xml:"creationTime"`
	Memory       struct {
		Snapshot string `xml:"snapshot,attr"`
	} `xml:"memory"`
}

func parseSnapshotXML(s string) snapshotDesc {
	var d snapshotDesc
	_ = xml.Unmarshal([]byte(s), &d)
	return d
}

// hasMemory reports whether RAM state is part of the snapshot. libvirt writes
// <memory snapshot='no'/> for disk-only snapshots, so presence alone is not
// enough.
func (d snapshotDesc) hasMemory() bool {
	return d.Memory.Snapshot == "internal" || d.Memory.Snapshot == "external"
}

// vcpuDesc is the vcpu element: the text is the ceiling, current is what the
// guest is running with after a hot-plug.
type vcpuDesc struct {
	Current string `xml:"current,attr"`
	Value   string `xml:",chardata"`
}

func (d domainDesc) vcpus() int {
	if cur := strings.TrimSpace(d.VCPU.Current); cur != "" {
		if v, err := strconv.Atoi(cur); err == nil {
			return v
		}
	}
	v, _ := strconv.Atoi(strings.TrimSpace(d.VCPU.Value))
	return v
}

// maxVCPUs is the ceiling declared at define time.
func (d domainDesc) maxVCPUs() int {
	if v, err := strconv.Atoi(strings.TrimSpace(d.VCPU.Value)); err == nil {
		return v
	}
	return d.vcpus()
}

func (d domainDesc) disks() []virt.Disk {
	out := make([]virt.Disk, 0, len(d.Devices.Disks))
	for _, disk := range d.Devices.Disks {
		if disk.Device != "" && disk.Device != "disk" {
			continue
		}
		out = append(out, virt.Disk{
			Target: disk.Target.Dev,
			Path:   disk.Source.File,
			Format: disk.Driver.Type,
		})
	}
	return out
}

func (d domainDesc) diskFiles() []string {
	out := make([]string, 0, len(d.Devices.Disks))
	for _, disk := range d.Devices.Disks {
		if disk.Source.File != "" {
			out = append(out, disk.Source.File)
		}
	}
	return out
}

// isoPath returns the file backing the first CD-ROM device, if any. It is not
// part of diskFiles on purpose: an ISO is shared with other VMs and must never
// be deleted with the VM.
func (d domainDesc) isoPath() string {
	for _, disk := range d.Devices.Disks {
		if disk.Device == "cdrom" && disk.Source.File != "" {
			return disk.Source.File
		}
	}
	return ""
}

func (d domainDesc) interfaces() []virt.Interface {
	out := make([]virt.Interface, 0, len(d.Devices.Interfaces))
	for _, iface := range d.Devices.Interfaces {
		out = append(out, virt.Interface{
			MAC:     iface.MAC.Address,
			Bridge:  iface.Source.Bridge,
			Network: iface.Source.Network,
			Model:   iface.Model.Type,
		})
	}
	return out
}

func (d domainDesc) console() (virt.Console, bool) {
	for _, g := range d.Devices.Graphics {
		if g.Type != "vnc" || g.Port <= 0 {
			continue
		}
		host := g.Listen
		if g.Addr.Address != "" {
			host = g.Addr.Address
		}
		if host == "" || host == "0.0.0.0" {
			host = "127.0.0.1"
		}
		return virt.Console{Host: host, Port: g.Port}, true
	}
	return virt.Console{}, false
}
