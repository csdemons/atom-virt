//go:build !linux || !cgo

package libvirt

import (
	"fmt"
	"runtime"

	"atom-virt/internal/virt"
)

// New always fails in a build without cgo or off Linux: the libvirt bindings
// need libvirt headers and a C toolchain. atom-virt still runs, on the fake
// backend, which is what makes it possible to develop the API on a laptop.
func New(uri, accel string) (virt.Backend, error) {
	return nil, fmt.Errorf("%w: libvirt backend is not compiled in (GOOS=%s, cgo disabled); build on Linux with CGO_ENABLED=1 and libvirt-dev installed",
		virt.ErrUnsupported, runtime.GOOS)
}
