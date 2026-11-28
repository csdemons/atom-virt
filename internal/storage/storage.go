// Package storage manages where VM disks live.
//
// There are two kinds: a plain directory (local disk, NFS mount, root of a
// cetrafs volume) and an iSCSI LUN the host logs into. Both end up as a mounted
// filesystem with the same contract, so the rest of the platform does not care
// which one it is.
//
// The package is written against a Host interface rather than calling os/exec
// directly: that keeps the iSCSI state machine testable on a machine that has
// no iscsiadm at all, which is every laptop and every CI runner.
package storage

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"atom-virt/internal/hostinfo"
)

// Kinds of datastore.
const (
	KindDir   = "dir"
	KindISCSI = "iscsi"
)

// Errors returned by the manager.
var (
	ErrInvalid    = errors.New("invalid datastore")
	ErrInUse      = errors.New("datastore is in use")
	ErrNotMounted = errors.New("datastore is not mounted")
)

// Config is the persisted description of a datastore.
type Config struct {
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Path   string `json:"path"`             // directory root, or mount point for iSCSI
	Portal string `json:"portal,omitempty"` // host:port of the iSCSI target
	Target string `json:"target,omitempty"` // IQN of the target
	LUN    int    `json:"lun,omitempty"`
	// WWID is the expected LUN identifier (scsi_id / multipath -ll). When set,
	// the datastore resolves the device through /dev/disk/by-id and refuses to
	// work if the kernel reports a different device.
	WWID string `json:"wwid,omitempty"`
	// RequireMount refuses to use the datastore unless Path is itself a mount
	// point. Without it a lost NFS/SAN mount goes unnoticed: the directory under
	// the mount point still exists, so images would be written to the local
	// filesystem and the operator would only find out on reboot.
	RequireMount bool `json:"require_mount,omitempty"`
}

// Status is the runtime view: is it mounted, where, how much space.
type Status struct {
	Config
	Active  bool   `json:"active"`
	Device  string `json:"device,omitempty"`
	Free    uint64 `json:"free_bytes"`
	Total   uint64 `json:"total_bytes"`
	Message string `json:"message,omitempty"`
	// WWIDResolved is the identifier the kernel reports for the device, and
	// Paths lists the SCSI paths currently leading to it. Two paths means the
	// LUN is reachable through more than one portal, which is what MPIO needs.
	WWIDResolved string   `json:"wwid,omitempty"`
	Paths        []string `json:"paths,omitempty"`
}

// WWIDPath is the stable udev link for a LUN identified by its WWID. It survives
// reordering, which the by-path link does not: the same LUN through another
// portal gets a different by-path name but the same WWID.
func WWIDPath(wwid string) string {
	return filepath.Join("/dev/disk/by-id", "scsi-"+strings.TrimPrefix(wwid, "scsi-"))
}

// Validate checks the configuration before anything runs.
func (c Config) Validate() error {
	if strings.TrimSpace(c.Name) == "" {
		return fmt.Errorf("%w: name is required", ErrInvalid)
	}
	if strings.ContainsAny(c.Name, " /") {
		return fmt.Errorf("%w: name must not contain spaces or slashes", ErrInvalid)
	}
	switch c.Kind {
	case KindDir:
		if strings.TrimSpace(c.Path) == "" {
			return fmt.Errorf("%w: path is required", ErrInvalid)
		}
	case KindISCSI:
		if strings.TrimSpace(c.Portal) == "" {
			return fmt.Errorf("%w: portal is required (host:port)", ErrInvalid)
		}
		if strings.TrimSpace(c.Target) == "" {
			return fmt.Errorf("%w: target IQN is required", ErrInvalid)
		}
		if c.LUN < 0 {
			return fmt.Errorf("%w: lun must not be negative", ErrInvalid)
		}
		if strings.TrimSpace(c.Path) == "" {
			return fmt.Errorf("%w: mount point is required", ErrInvalid)
		}
	default:
		return fmt.Errorf("%w: kind must be dir or iscsi", ErrInvalid)
	}
	return nil
}

// Host is the slice of the operating system the manager needs. ExecHost is the
// real implementation; tests use a scripted one.
type Host interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
	Exists(path string) bool
	MkdirAll(path string) error
	DiskUsage(path string) (free, total uint64, err error)
	// Glob lists the paths matching a pattern, used to count the SCSI paths of
	// one LUN.
	Glob(pattern string) ([]string, error)
}

// ExecHost runs commands on the real host.
type ExecHost struct{}

// Run executes a command and returns its combined output.
func (ExecHost) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	return cmd.CombinedOutput()
}

// Exists reports whether path exists.
func (ExecHost) Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// MkdirAll creates path and its parents.
func (ExecHost) MkdirAll(path string) error { return os.MkdirAll(path, 0o755) }

// DiskUsage reports free and total bytes for the filesystem holding path.
func (ExecHost) DiskUsage(path string) (uint64, uint64, error) { return hostinfo.DiskUsage(path) }

// Glob lists paths matching a pattern on the real host.
func (ExecHost) Glob(pattern string) ([]string, error) { return filepath.Glob(pattern) }

// Manager attaches and detaches datastores.
type Manager struct {
	host Host
	// deviceWait bounds how long we wait for udev to publish the LUN after a
	// login. It is a field so tests do not have to wait.
	deviceWait time.Duration
}

// New returns a manager backed by the real host.
func New(host Host) *Manager {
	if host == nil {
		host = ExecHost{}
	}
	return &Manager{host: host, deviceWait: 5 * time.Second}
}

// Attach makes the datastore usable and returns its status.
func (m *Manager) Attach(ctx context.Context, cfg Config) (Status, error) {
	if err := cfg.Validate(); err != nil {
		return Status{}, err
	}
	switch cfg.Kind {
	case KindDir:
		return m.attachDir(ctx, cfg)
	case KindISCSI:
		return m.attachISCSI(ctx, cfg)
	}
	return Status{}, fmt.Errorf("%w: unknown kind %q", ErrInvalid, cfg.Kind)
}

// Detach releases the datastore.
func (m *Manager) Detach(ctx context.Context, cfg Config) error {
	switch cfg.Kind {
	case KindDir:
		// A directory datastore is just a path; nothing to release.
		return nil
	case KindISCSI:
		device := DevicePath(cfg.Portal, cfg.Target, cfg.LUN)
		if target := m.mountTarget(ctx, device); target != "" {
			if out, err := m.host.Run(ctx, "umount", target); err != nil {
				return fmt.Errorf("umount %s: %v: %s", target, err, strings.TrimSpace(string(out)))
			}
		}
		if out, err := m.host.Run(ctx, "iscsiadm", "-m", "node", "-T", cfg.Target, "-p", normalizePortal(cfg.Portal), "--logout"); err != nil {
			if !isBenign(string(out), "no such", "not found", "No active sessions") {
				return fmt.Errorf("iscsi logout: %v: %s", err, strings.TrimSpace(string(out)))
			}
		}
		return nil
	}
	return nil
}

// Status reports the current state without changing anything.
func (m *Manager) Status(ctx context.Context, cfg Config) Status {
	st := Status{Config: cfg}
	switch cfg.Kind {
	case KindDir:
		st.Active = m.host.Exists(cfg.Path)
		if st.Active && cfg.RequireMount && !m.isMountPoint(ctx, cfg.Path) {
			st.Active = false
			st.Message = "каталог существует, но том не смонтирован: запись пошла бы на локальный диск"
		}
	case KindISCSI:
		device, wwid := m.resolveDevice(ctx, cfg)
		st.Device = device
		st.WWIDResolved = wwid
		st.Paths = m.pathsFor(ctx, cfg)

		if cfg.WWID != "" && wwid != "" && !strings.EqualFold(strings.TrimPrefix(cfg.WWID, "scsi-"), wwid) {
			st.Message = fmt.Sprintf("устройство %s имеет WWID %s, а ожидался %s", device, wwid, cfg.WWID)
			break
		}
		if !m.host.Exists(device) {
			st.Message = "LUN не найден по ожидаемому пути"
			break
		}
		mountedAt := m.mountTarget(ctx, device)
		st.Active = mountedAt != "" && samePath(mountedAt, cfg.Path)
		switch {
		case mountedAt == "":
			st.Message = "LUN не смонтирован"
		case !samePath(mountedAt, cfg.Path):
			// The LUN is mounted, but somewhere else. Treating this as healthy
			// would write images into the plain directory under cfg.Path.
			st.Message = fmt.Sprintf("LUN смонтирован в %s, а датастор указывает на %s", mountedAt, cfg.Path)
		}
	}
	if st.Active {
		if free, total, err := m.host.DiskUsage(cfg.Path); err == nil {
			st.Free, st.Total = free, total
		}
	}
	return st
}

// resolveDevice returns the device node for the datastore and the WWID the
// kernel reports for it.
//
// With a configured WWID the by-id link is used: it names the LUN, not the
// path to it, so a replaced cable or a second portal cannot silently point the
// datastore at a different device.
func (m *Manager) resolveDevice(ctx context.Context, cfg Config) (device, wwid string) {
	if cfg.WWID != "" {
		link := WWIDPath(cfg.WWID)
		device = link
		if m.host.Exists(link) {
			if real, err := m.host.Run(ctx, "readlink", "-f", link); err == nil {
				if resolved := strings.TrimSpace(string(real)); resolved != "" {
					device = resolved
				}
			}
		}
		return device, strings.TrimPrefix(cfg.WWID, "scsi-")
	}

	byPath := DevicePath(cfg.Portal, cfg.Target, cfg.LUN)
	if real, err := m.host.Run(ctx, "readlink", "-f", byPath); err == nil {
		device = strings.TrimSpace(string(real))
	}
	if device == "" {
		device = byPath
	}
	return device, m.deviceWWID(ctx, device)
}

// deviceWWID asks udev for the identifier of a device node.
func (m *Manager) deviceWWID(ctx context.Context, device string) string {
	out, err := m.host.Run(ctx, "udevadm", "info", "-q", "property", "-n", device)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.HasPrefix(line, "ID_WWN=") {
			continue
		}
		return strings.TrimPrefix(strings.TrimSpace(line), "ID_WWN=")
	}
	return ""
}

// pathsFor lists the SCSI paths that currently reach the LUN. More than one
// means the LUN is reachable through several portals, which is the state MPIO
// is supposed to be in.
func (m *Manager) pathsFor(ctx context.Context, cfg Config) []string {
	if cfg.WWID == "" && cfg.Target == "" {
		return nil
	}
	pattern := fmt.Sprintf("/dev/disk/by-path/ip-*-iscsi-%s-lun-%d", cfg.Target, cfg.LUN)
	matches, err := m.host.Glob(pattern)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(matches))
	for _, match := range matches {
		if real, err := m.host.Run(ctx, "readlink", "-f", match); err == nil {
			if resolved := strings.TrimSpace(string(real)); resolved != "" {
				out = append(out, resolved)
				continue
			}
		}
		out = append(out, match)
	}
	return out
}

// samePath compares two paths after following symlinks, because /mnt/san and
// /mnt/san/ describe the same mount and a device can be mounted under a
// symlinked path.
func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if ra, err := filepath.EvalSymlinks(a); err == nil {
		if rb, err := filepath.EvalSymlinks(b); err == nil {
			return ra == rb
		}
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// isMountPoint reports whether path is itself a mount point.
//
// findmnt --target answers with the mount that CONTAINS the path, so a plain
// directory under / or /tmp reports "/" and a naive "output is not empty" check
// calls every directory a mount point. The paths have to be compared.
func (m *Manager) isMountPoint(ctx context.Context, path string) bool {
	out, err := m.host.Run(ctx, "findmnt", "-n", "-o", "TARGET", "--target", path)
	if err != nil {
		return false
	}
	found := strings.TrimSpace(string(out))
	if found == "" {
		return false
	}

	if a, err := filepath.EvalSymlinks(found); err == nil {
		if b, err := filepath.EvalSymlinks(path); err == nil {
			return a == b
		}
	}
	return filepath.Clean(found) == filepath.Clean(path)
}

func (m *Manager) attachDir(ctx context.Context, cfg Config) (Status, error) {
	if err := m.host.MkdirAll(cfg.Path); err != nil {
		return Status{}, fmt.Errorf("create %s: %w", cfg.Path, err)
	}
	if cfg.RequireMount && !m.isMountPoint(ctx, cfg.Path) {
		// Attaching an unmounted target would look successful and then write
		// images into the directory underneath it.
		return Status{}, fmt.Errorf("%w: %s не является точкой монтирования; смонтируйте том и повторите",
			ErrInvalid, cfg.Path)
	}
	st := m.Status(ctx, cfg)
	st.Active = true
	return st, nil
}

func (m *Manager) attachISCSI(ctx context.Context, cfg Config) (Status, error) {
	portal := normalizePortal(cfg.Portal)

	// Discovery is idempotent and makes the portal's targets known locally.
	if out, err := m.host.Run(ctx, "iscsiadm", "-m", "discovery", "-t", "sendtargets", "-p", portal); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return Status{}, fmt.Errorf("%w: iscsiadm is not installed on the host; install open-iscsi", ErrInvalid)
		}
		if !isBenign(string(out), "already") {
			return Status{}, fmt.Errorf("iscsi discovery %s: %v: %s", portal, err, strings.TrimSpace(string(out)))
		}
	}
	if out, err := m.host.Run(ctx, "iscsiadm", "-m", "node", "-T", cfg.Target, "-p", portal, "--login"); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return Status{}, fmt.Errorf("%w: iscsiadm is not installed on the host; install open-iscsi", ErrInvalid)
		}
		if !isBenign(string(out), "already", "is already") {
			return Status{}, fmt.Errorf("iscsi login %s: %v: %s", cfg.Target, err, strings.TrimSpace(string(out)))
		}
	}

	device := DevicePath(cfg.Portal, cfg.Target, cfg.LUN)
	if !m.waitForDevice(ctx, device) {
		return Status{}, fmt.Errorf("%w: LUN did not appear at %s after login", ErrInvalid, device)
	}

	// Never format someone else's LUN implicitly: that is the one operation in
	// this package that cannot be undone.
	fsType, err := m.fsType(ctx, device)
	if err != nil {
		return Status{}, err
	}
	if fsType == "" {
		return Status{}, fmt.Errorf("%w: %s has no filesystem; format it on the host first "+
			"(mkfs.ext4 %s), then attach the datastore", ErrInvalid, device, device)
	}

	if err := m.host.MkdirAll(cfg.Path); err != nil {
		return Status{}, fmt.Errorf("create mount point %s: %w", cfg.Path, err)
	}
	if m.mountTarget(ctx, device) == "" {
		if out, err := m.host.Run(ctx, "mount", device, cfg.Path); err != nil {
			if !isBenign(string(out), "already mounted") {
				return Status{}, fmt.Errorf("mount %s: %v: %s", device, err, strings.TrimSpace(string(out)))
			}
		}
	}

	st := m.Status(ctx, cfg)
	st.Device = device
	if !st.Active {
		// Mounted elsewhere, or not at all: report it instead of claiming success.
		return Status{}, fmt.Errorf("%w: %s", ErrInvalid, st.Message)
	}
	st.Active = true
	if free, total, err := m.host.DiskUsage(cfg.Path); err == nil {
		st.Free, st.Total = free, total
	}
	if st.Total == 0 {
		st.Message = "mounted, but free space could not be read"
	}
	return st, nil
}

// waitForDevice polls for the by-path symlink; udev creates it asynchronously
// after the login, so an immediate stat is racy.
func (m *Manager) waitForDevice(ctx context.Context, path string) bool {
	deadline := time.Now().Add(m.deviceWait)
	for {
		if m.host.Exists(path) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (m *Manager) fsType(ctx context.Context, device string) (string, error) {
	out, err := m.host.Run(ctx, "blkid", "-o", "value", "-s", "TYPE", device)
	text := strings.TrimSpace(string(out))
	if err != nil {
		// blkid exits non-zero when the device has no signature at all, which
		// is not an error we want to report loudly: the caller says it clearly.
		return text, nil
	}
	return text, nil
}

func (m *Manager) mountTarget(ctx context.Context, device string) string {
	out, err := m.host.Run(ctx, "findmnt", "-n", "-o", "TARGET", "--source", device)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// DevicePath is the stable udev symlink for a LUN, which is far easier to trust
// than parsing iscsiadm session output or guessing the /dev/sdX name.
func DevicePath(portal, target string, lun int) string {
	host, port := splitPortal(portal)
	return fmt.Sprintf("/dev/disk/by-path/ip-%s:%s-iscsi-%s-lun-%d", host, port, target, lun)
}

func splitPortal(portal string) (host, port string) {
	if h, p, err := net.SplitHostPort(portal); err == nil {
		return h, p
	}
	return portal, "3260"
}

func normalizePortal(portal string) string {
	host, port := splitPortal(portal)
	return net.JoinHostPort(host, port)
}

// isBenign reports whether a command's output means "nothing to do", which
// iscsiadm expresses with a non-zero exit code rather than a success.
func isBenign(output string, markers ...string) bool {
	low := strings.ToLower(output)
	for _, marker := range markers {
		if strings.Contains(low, strings.ToLower(marker)) {
			return true
		}
	}
	return false
}

// ParseSize is a helper for the API: "1T" and "500G" are easier to type than
// byte counts.
func ParseSize(s string) (uint64, error) {
	s = strings.TrimSpace(strings.ToUpper(s))
	if s == "" {
		return 0, fmt.Errorf("%w: empty size", ErrInvalid)
	}
	mult := uint64(1)
	switch s[len(s)-1] {
	case 'K':
		mult = 1 << 10
		s = s[:len(s)-1]
	case 'M':
		mult = 1 << 20
		s = s[:len(s)-1]
	case 'G':
		mult = 1 << 30
		s = s[:len(s)-1]
	case 'T':
		mult = 1 << 40
		s = s[:len(s)-1]
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return n * mult, nil
}

// DefaultMountPoint is where an iSCSI datastore is mounted when the caller does
// not choose a path.
func DefaultMountPoint(root, name string) string {
	return filepath.Join(root, "mnt", name)
}
