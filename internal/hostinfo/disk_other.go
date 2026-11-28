//go:build !linux

package hostinfo

// DiskUsage is a no-op on platforms without statfs. It exists so the control
// plane can be built and run on a workstation against the fake backend.
func DiskUsage(path string) (free, total uint64, err error) {
	return 0, 0, nil
}
