package storage

import (
	"context"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// QEMUUser is the account the system libvirt runs QEMU as on Debian/Ubuntu.
// Debian calls it libvirt-qemu; some systems use qemu.
var qemuUserCandidates = []string{"libvirt-qemu", "qemu"}

// Runner executes a command on the host.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

var (
	qemuUIDOnce sync.Once
	qemuUID     int
	qemuUIDOK   bool
)

// QEMUUID resolves the QEMU account once. Zero means "unknown", and callers then
// skip the ACL instead of guessing a numeric id.
func QEMUUID() (int, bool) {
	qemuUIDOnce.Do(func() {
		for _, name := range qemuUserCandidates {
			u, err := user.Lookup(name)
			if err != nil {
				continue
			}
			id, convErr := strconv.Atoi(u.Uid)
			if convErr != nil {
				continue
			}
			qemuUID, qemuUIDOK = id, true
			return
		}
	})
	return qemuUID, qemuUIDOK
}

// EnsureQEMUAccess lets the QEMU user reach disks in dir: traversal on the
// directory itself and read-write on the images, granted with an ACL so the
// panel's directories do not become world-readable.
//
// It runs on every start and after a datastore is added. Without it an operator
// has to run setfacl by hand for every new VM, which is exactly the bug the
// pilot hit.
func EnsureQEMUAccess(ctx context.Context, run Runner, dirs ...string) error {
	uid, ok := QEMUUID()
	if !ok {
		return nil // no QEMU account here (fake backend, container, tests)
	}
	if _, err := exec.LookPath("setfacl"); err != nil {
		return nil // acl tools absent: nothing to do, the disk still works for root-run QEMU
	}
	spec := "u:" + strconv.Itoa(uid)
	var lastErr error
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		// Path traversal on the directory chain, read-write on the images.
		if out, err := run.Run(ctx, "setfacl", "-m", spec+":--x", dir); err != nil {
			lastErr = err
			_ = out
			continue
		}
		// New files inherit the same entry, so the next VM needs no manual step.
		if _, err := run.Run(ctx, "setfacl", "-d", "-m", spec+":rw-", dir); err != nil {
			lastErr = err
		}
		if _, err := run.Run(ctx, "setfacl", "-m", spec+":rw-", dir); err != nil && !IsACLError(err) {
			lastErr = err
		}
		// Existing images in the directory: a glob has to be expanded here, the
		// runner does not go through a shell.
		for _, pattern := range []string{"*.qcow2", "*.raw"} {
			matches, _ := filepath.Glob(filepath.Join(dir, pattern))
			for _, path := range matches {
				if _, err := run.Run(ctx, "setfacl", "-m", spec+":rw-", path); err != nil && !IsACLError(err) {
					lastErr = err
				}
			}
		}
	}
	return lastErr
}

// SetQEMUAccessPath grants the QEMU user read-write on one file, used right
// after a disk is created outside the datastore directory.
func SetQEMUAccessPath(ctx context.Context, run Runner, path string) {
	uid, ok := QEMUUID()
	if !ok || path == "" {
		return
	}
	if _, err := exec.LookPath("setfacl"); err != nil {
		return
	}
	_, _ = run.Run(ctx, "setfacl", "-m", "u:"+strconv.Itoa(uid)+":rw-", path)
}

// IsACLError reports whether an error is the usual "operation not supported"
// noise from a filesystem without ACL support, which is worth ignoring.
func IsACLError(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "not supported")
}
