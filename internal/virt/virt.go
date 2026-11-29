// Package virt defines the hypervisor abstraction used by atom-virt.
//
// The control plane never talks to libvirt directly: it talks to a Backend.
// Today there are two implementations - a real one over libvirt and an
// in-memory fake used for tests and for running the server on a workstation.
// Later, when the platform grows past one node, the same interface is what an
// agent exposes over the network, so nothing above this package has to change.
package virt

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// State is the runtime state of a virtual machine.
type State string

const (
	StateRunning State = "running"
	StatePaused  State = "paused"
	StateShutoff State = "shutoff"
	StateCrashed State = "crashed"
	StateUnknown State = "unknown"
)

// Valid reports whether s is a state this package knows about.
func (s State) Valid() bool {
	switch s {
	case StateRunning, StatePaused, StateShutoff, StateCrashed, StateUnknown:
		return true
	}
	return false
}

// Disk is one attached virtual disk.
type Disk struct {
	Target    string `json:"target"` // vda, vdb, ...
	Path      string `json:"path"`
	Format    string `json:"format"` // qcow2, raw
	SizeBytes int64  `json:"size_bytes,omitempty"`
}

// Interface is one network interface of a domain. Exactly one of Bridge
// (a host bridge was attached directly) and Network (a libvirt network) is set.
type Interface struct {
	MAC     string `json:"mac"`
	Bridge  string `json:"bridge,omitempty"`
	Network string `json:"network,omitempty"`
	Model   string `json:"model"` // virtio
}

// Network types. They map one-to-one onto libvirt forward modes, which is what
// keeps the model portable: an OVN-backed network would be a fourth provider
// behind the same object, not a different object.
const (
	NetworkNAT    = "nat"    // host does NAT, DHCP inside the subnet
	NetworkRouted = "routed" // host routes, no NAT
	NetworkBridge = "bridge" // attach to an existing host bridge, optional VLAN
)

// Network is a virtual network VMs can be attached to.
type Network struct {
	Name      string `json:"name"`
	UUID      string `json:"uuid,omitempty"`
	Type      string `json:"type"`
	Bridge    string `json:"bridge,omitempty"`
	Subnet    string `json:"subnet,omitempty"`
	Gateway   string `json:"gateway,omitempty"`
	DHCP      bool   `json:"dhcp"`
	VLAN      int    `json:"vlan,omitempty"`
	Active    bool   `json:"active"`
	Autostart bool   `json:"autostart"`
}

// NetworkSpec describes a network to create.
type NetworkSpec struct {
	Name    string
	Type    string
	Bridge  string // required for the bridge type
	Subnet  string // CIDR, required for nat and routed
	Gateway string // optional, defaults to the first host address
	DHCP    bool
	VLAN    int // 0 means untagged, only with the bridge type
}

// Validate checks a network spec before anything reaches libvirt.
func (s NetworkSpec) Validate() error {
	if !NamePattern.MatchString(s.Name) {
		return fmt.Errorf("%w: name must match %s", ErrInvalid, NamePattern.String())
	}
	switch s.Type {
	case NetworkNAT, NetworkRouted:
		if s.Subnet == "" {
			return fmt.Errorf("%w: subnet is required for %s networks", ErrInvalid, s.Type)
		}
		ip, ipnet, err := net.ParseCIDR(s.Subnet)
		if err != nil {
			return fmt.Errorf("%w: subnet: %v", ErrInvalid, err)
		}
		if ip.To4() == nil || ipnet.IP.To4() == nil {
			return fmt.Errorf("%w: only IPv4 subnets are supported", ErrInvalid)
		}
		ones, bits := ipnet.Mask.Size()
		if bits != 32 || ones > 30 {
			return fmt.Errorf("%w: subnet must be at least /30", ErrInvalid)
		}
		if s.Gateway != "" {
			gw := net.ParseIP(s.Gateway)
			if gw == nil || !ipnet.Contains(gw) {
				return fmt.Errorf("%w: gateway %s is not inside %s", ErrInvalid, s.Gateway, s.Subnet)
			}
		}
		if s.Bridge != "" {
			return fmt.Errorf("%w: bridge is not used for %s networks", ErrInvalid, s.Type)
		}
	case NetworkBridge:
		if strings.TrimSpace(s.Bridge) == "" {
			return fmt.Errorf("%w: bridge name is required", ErrInvalid)
		}
		if s.Subnet != "" || s.Gateway != "" {
			return fmt.Errorf("%w: addressing of a host bridge is managed by the host", ErrInvalid)
		}
		if s.DHCP {
			return fmt.Errorf("%w: DHCP is not served for host bridges", ErrInvalid)
		}
	default:
		return fmt.Errorf("%w: network type must be nat, routed or bridge", ErrInvalid)
	}
	if s.VLAN < 0 || s.VLAN > 4094 {
		return fmt.Errorf("%w: vlan must be between 1 and 4094", ErrInvalid)
	}
	if s.VLAN != 0 && s.Type != NetworkBridge {
		return fmt.Errorf("%w: vlan tagging is only supported on host bridges", ErrInvalid)
	}
	return nil
}

// Console is a VNC endpoint of a running domain.
type Console struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Password string `json:"password,omitempty"`
}

// Domain is the hypervisor's view of a virtual machine. It is derived from the
// hypervisor on every request and never persisted: the metadata store holds
// only what the hypervisor cannot know (owner, template, description).
type Domain struct {
	Name         string `json:"name"`
	UUID         string `json:"uuid,omitempty"`
	State        State  `json:"state"`
	MemoryMiB    int    `json:"memory_mib"`
	VCPUs        int    `json:"vcpus"`
	MaxVCPUs     int    `json:"max_vcpus,omitempty"`
	MaxMemoryMiB int    `json:"max_memory_mib,omitempty"`
	// MemoryCurrentMiB is what the guest has right now; after a hot-add it is
	// larger than the size the machine booted with.
	MemoryCurrentMiB int `json:"memory_current_mib,omitempty"`
	// Resource caps: a percentage of one core, and a hard memory limit in MiB.
	CPUQuotaPercent int         `json:"cpu_quota_percent,omitempty"`
	MemHardLimitMiB int         `json:"mem_hard_limit_mib,omitempty"`
	Persistent      bool        `json:"persistent"`
	Autostart       bool        `json:"autostart"`
	Disks           []Disk      `json:"disks,omitempty"`
	Interfaces      []Interface `json:"interfaces,omitempty"`
	ISO             string      `json:"iso,omitempty"`
	Firmware        string      `json:"firmware,omitempty"`
	SecureBoot      bool        `json:"secure_boot,omitempty"`
	TPM             bool        `json:"tpm,omitempty"`
	PinCPUs         string      `json:"pin_cpus,omitempty"`
	HugePages       bool        `json:"hugepages,omitempty"`
	NUMANode        string      `json:"numa_node,omitempty"`
	HostDevices     []string    `json:"hostdevices,omitempty"`
	Console         *Console    `json:"console,omitempty"`
}

// Snapshot is a named restore point of a domain.
type Snapshot struct {
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	Current   bool      `json:"current"`
	Memory    bool      `json:"memory,omitempty"`
}

// SnapshotSpec describes a snapshot to take.
type SnapshotSpec struct {
	Name string
	// Memory includes the RAM state, so a revert returns the VM to exactly
	// where it was. Only meaningful for a running domain.
	Memory bool
	// Quiesce asks libvirt to freeze the guest filesystem through the agent
	// while the snapshot is written. Without it the snapshot is only
	// crash-consistent, which is fine for a stopped VM and risky for a busy one.
	Quiesce bool
}

// Spec describes a domain to create. The backend is responsible for creating
// the disk (an overlay on BaseImage) and for defining the domain; whether it is
// started afterwards is the caller's decision.
type Spec struct {
	Name      string
	MemoryMiB int
	VCPUs     int
	// MaxVCPUs and MaxMemoryMiB declare how far a running guest may grow. They
	// are fixed when the machine is defined, so hot-plug only works within this
	// headroom; zero means "the same as the requested size".
	MaxVCPUs     int
	MaxMemoryMiB int
	BaseImage    string // backing file, must exist for the libvirt backend
	BaseFormat   string // format of BaseImage; empty means qcow2
	DiskPath     string // overlay to create
	DiskFormat   string // qcow2
	DiskSizeGiB  int    // virtual size of the overlay
	Bridge       string // host bridge to attach to
	Network      string // libvirt network to attach to; wins over Bridge
	MAC          string // empty means "let the backend generate one"
	ISO          string // optional installation ISO, attached as a CD-ROM
	// Firmware selects BIOS or UEFI. Empty means BIOS. SecureBoot implies EFI
	// and adds SMM, without which OVMF refuses to enforce signatures. TPM adds
	// an emulated TPM 2.0 device backed by swtpm.
	Firmware   string
	SecureBoot bool
	TPM        bool
	// PinCPUs is a physical CPU set like "2-5"; vCPUs are pinned round-robin
	// over it. HugePages asks for hugepage-backed memory, and NUMANode pins the
	// memory to one node. All three are performance settings, not requirements:
	// an empty value means "let the host decide".
	PinCPUs   string
	HugePages bool
	NUMANode  string
	// NoNetwork defines the machine with no network interface at all. It exists
	// for the restore test: an old or untrusted copy must not appear on the
	// production network.
	NoNetwork bool
	// ExtraDisks are data disks besides the boot disk, and ExtraInterfaces are
	// network cards besides the primary one. Both are used when editing an
	// existing machine; creation leaves them empty.
	ExtraDisks []Disk
	// HostDevices are PCI addresses handed straight to the guest
	// ("0000:01:00.0"). The host must have IOMMU enabled and the device must not
	// belong to another machine.
	HostDevices     []string
	ExtraInterfaces []Interface
	// NVRAMPath and TPMSourceDir keep UEFI variables and vTPM state inside the
	// panel's own data directory. Files it owns need no root to read or write,
	// which is what makes them back up and restore like any other data.
	NVRAMPath    string
	TPMSourceDir string
	// CPUQuotaPercent caps how much of a core the machine may use; zero means no
	// cap. MemHardLimitMiB caps the guest's memory hard limit; zero means none.
	CPUQuotaPercent int
	MemHardLimitMiB int
}

// NamePattern is the set of names atom-virt accepts. Names end up in file
// paths and in libvirt XML, so they are deliberately narrow.
var NamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Validate checks the spec before anything is created on disk.
func (s Spec) Validate() error {
	if !NamePattern.MatchString(s.Name) {
		return fmt.Errorf("%w: name must match %s", ErrInvalid, NamePattern.String())
	}
	if s.MemoryMiB < 128 {
		return fmt.Errorf("%w: memory_mib must be at least 128", ErrInvalid)
	}
	if s.MemoryMiB > 1024*1024 {
		return fmt.Errorf("%w: memory_mib is too large", ErrInvalid)
	}
	if s.VCPUs < 1 || s.VCPUs > 256 {
		return fmt.Errorf("%w: vcpus must be between 1 and 256", ErrInvalid)
	}
	if strings.TrimSpace(s.DiskPath) == "" {
		return fmt.Errorf("%w: disk path is required", ErrInvalid)
	}
	if s.DiskFormat != "qcow2" && s.DiskFormat != "raw" {
		return fmt.Errorf("%w: disk format must be qcow2 or raw", ErrInvalid)
	}
	if s.PinCPUs != "" {
		if _, err := ParseCPUSet(s.PinCPUs); err != nil {
			return err
		}
	}
	if s.NUMANode != "" {
		if _, err := strconv.Atoi(s.NUMANode); err != nil {
			return fmt.Errorf("%w: узел NUMA должен быть числом", ErrInvalid)
		}
	}
	if s.HugePages && s.MemoryMiB%2 != 0 {
		// Hugepages are 2 MiB by default; an odd memory size cannot be backed.
		return fmt.Errorf("%w: память с hugepages должна быть кратна 2 МиБ", ErrInvalid)
	}
	return nil
}

// BackingFormat returns the format of the backing image, defaulting to qcow2,
// which is what every template shipped with atom-virt uses.
func (s Spec) BackingFormat() string {
	if s.BaseFormat == "" {
		return "qcow2"
	}
	return s.BaseFormat
}

// Errors returned by every backend. Callers should test with errors.Is.
var (
	ErrNotFound      = errors.New("vm not found")
	ErrAlreadyExists = errors.New("vm already exists")
	ErrUnsupported   = errors.New("operation is not supported by this backend")
	ErrInvalidState  = errors.New("operation is not allowed in the current state")
	ErrInvalid       = errors.New("invalid request")
)

// VMStat is a live counter reading for one domain. CPUPercent is relative to a
// single core, so a VM with four busy vCPUs reports about 400.
type VMStat struct {
	CPUPercent float64 `json:"cpu_percent"`
	MemUsedMiB int     `json:"mem_used_mib"`
	MemMaxMiB  int     `json:"mem_max_mib"`
}

// VMStatter is implemented by backends that can report live counters. Callers
// type-assert to it and degrade gracefully when the backend does not.
type VMStatter interface {
	VMStats(ctx context.Context) (map[string]VMStat, error)
}

// Agenter is implemented by backends that can talk to qemu-guest-agent.
// A missing agent is a normal state, not a failure: AgentInfo reports it.
type Agenter interface {
	AgentInfo(ctx context.Context, name string) (AgentInfo, error)
	FreezeFS(ctx context.Context, name string, freeze bool) error
}

// AgentInfo is what the guest agent reports about a running VM.
type AgentInfo struct {
	Reachable bool     `json:"reachable"`
	Hostname  string   `json:"hostname,omitempty"`
	Version   string   `json:"version,omitempty"`
	IPs       []string `json:"ips,omitempty"`
	Error     string   `json:"error,omitempty"`
}

// Firmware kinds for a guest.
const (
	FirmwareBIOS = "bios"
	FirmwareEFI  = "efi"
)

// ParseCPUSet parses a libvirt CPU set such as "0-3,8" into CPU numbers.
func ParseCPUSet(s string) ([]int, error) {
	s = strings.ReplaceAll(s, " ", "")
	if s == "" {
		return nil, fmt.Errorf("%w: пустой набор CPU", ErrInvalid)
	}
	var out []int
	for _, part := range strings.Split(s, ",") {
		if part == "" {
			continue
		}
		if strings.Contains(part, "-") {
			bounds := strings.SplitN(part, "-", 2)
			lo, err1 := strconv.Atoi(bounds[0])
			hi, err2 := strconv.Atoi(bounds[1])
			if err1 != nil || err2 != nil || lo < 0 || hi < lo || hi-lo > 4096 {
				return nil, fmt.Errorf("%w: неверный диапазон CPU %q", ErrInvalid, part)
			}
			for i := lo; i <= hi; i++ {
				out = append(out, i)
			}
			continue
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("%w: неверный номер CPU %q", ErrInvalid, part)
		}
		out = append(out, n)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: пустой набор CPU", ErrInvalid)
	}
	return out, nil
}

// CPUSetString renders CPU numbers back into a libvirt cpuset.
func CPUSetString(cpus []int) string {
	parts := make([]string, 0, len(cpus))
	for _, c := range cpus {
		parts = append(parts, strconv.Itoa(c))
	}
	return strings.Join(parts, ",")
}

// CloneSpec describes a copy of an existing VM. The source must be shut off:
// copying the disk of a running guest produces a filesystem that was never
// consistent, and no amount of fsck makes that a good idea.
type CloneSpec struct {
	Name      string
	TargetDir string // where the copied disk goes
	Network   string // empty keeps the source's network
	MAC       string // empty means "let the backend generate one"
}

// Backend is the hypervisor abstraction. Implementations must be safe for
// concurrent use: the HTTP layer calls them from several goroutines.
type Backend interface {
	// Name identifies the backend in API responses, e.g. "libvirt".
	Name() string

	// List returns every domain known to the hypervisor, sorted by name.
	List(ctx context.Context) ([]Domain, error)

	// Get returns one domain.
	Get(ctx context.Context, name string) (Domain, error)

	// Create defines a new domain and creates its disk. The domain is left
	// shut off.
	Create(ctx context.Context, spec Spec) (Domain, error)

	// DefineExisting registers a domain whose disk is already on the host. It is
	// how a restored backup becomes a machine again: the disk was extracted
	// first, so nothing needs creating here.
	DefineExisting(ctx context.Context, spec Spec) (Domain, error)

	// Update redefines a machine's configuration: CPU, memory, ISO, extra disks
	// and extra network cards. The machine must be shut off - changing the
	// hardware of a running guest is hotplug, which is a separate promise.
	Update(ctx context.Context, spec Spec) (Domain, error)

	// SetAutostart turns libvirt's own autostart flag on or off. Atom Virt keeps
	// it off for machines it manages, because the ordered boot sequence lives in
	// the panel; leaving both on would start a machine twice.
	SetAutostart(ctx context.Context, name string, on bool) error

	// DumpMemory writes the guest's memory to path, for a crash or forensic
	// analysis. It needs a running machine.
	DumpMemory(ctx context.Context, name, path string) error

	// SetResources changes vCPU count and memory of a machine without a reboot.
	// It only works upwards and only within the MaxVCPUs/MaxMemoryMiB declared at
	// define time; the returned domain reflects what actually took effect.
	SetResources(ctx context.Context, name string, vcpus, memoryMiB int) (Domain, error)

	// Start boots a defined domain.
	Start(ctx context.Context, name string) error

	// Shutdown asks the guest to power off and waits for it up to timeout.
	// If the guest does not comply the backend returns an error and leaves the
	// domain running; callers may then fall back to Stop.
	Shutdown(ctx context.Context, name string, timeout time.Duration) error

	// Stop destroys the domain (hard power off).
	Stop(ctx context.Context, name string) error

	// Reboot reboots a running domain.
	Reboot(ctx context.Context, name string) error

	// Undefine removes the domain definition. When removeDisks is true the
	// disk images are deleted as well.
	Undefine(ctx context.Context, name string, removeDisks bool) error

	// Clone copies a domain and its disk under a new name. The copy is shut off
	// and has no snapshots: qemu-img flattens the chain on the way.
	Clone(ctx context.Context, source string, spec CloneSpec) (Domain, error)

	// CopyDisk writes the domain's disk to target, flattened. It is how a
	// virtual machine becomes a template.
	CopyDisk(ctx context.Context, name, target string) error

	// Snapshot creates a named snapshot.
	Snapshot(ctx context.Context, name string, spec SnapshotSpec) error

	// RevertSnapshot returns the domain to a snapshot.
	RevertSnapshot(ctx context.Context, name, snapshot string) error

	// DeleteSnapshot removes a snapshot. Implementations must refuse to delete
	// a snapshot that has newer children instead of silently merging the chain.
	DeleteSnapshot(ctx context.Context, name, snapshot string) error

	// Snapshots lists snapshots of a domain, newest first.
	Snapshots(ctx context.Context, name string) ([]Snapshot, error)

	// ListNetworks returns every virtual network, sorted by name.
	ListNetworks(ctx context.Context) ([]Network, error)

	// GetNetwork returns one virtual network.
	GetNetwork(ctx context.Context, name string) (Network, error)

	// DefineNetwork creates or replaces a network and makes it active.
	DefineNetwork(ctx context.Context, spec NetworkSpec) (Network, error)

	// UndefineNetwork stops and removes a network. Implementations must refuse
	// while a domain is still attached, because that would cut the VM off.
	UndefineNetwork(ctx context.Context, name string) error
}
