package api

import (
	"context"
	"log"
	"path/filepath"

	"atom-virt/internal/storage"
)

// EnsureDiskAccess lets the QEMU user reach the disks the panel creates.
//
// It covers the panel's own disks directory and every directory datastore, and
// it is idempotent: an operator should never have to run setfacl by hand after
// creating a machine.
func (s *Server) EnsureDiskAccess(ctx context.Context) {
	dirs := []string{
		filepath.Join(s.cfg.DataDir, "disks"),
		filepath.Join(s.cfg.DataDir, "isos"),
	}
	for _, ds := range s.st.ListDatastores() {
		if ds.Kind == storage.KindDir && ds.Path != "" {
			dirs = append(dirs, ds.Path)
		}
	}
	if err := storage.EnsureQEMUAccess(ctx, s.backupRun, dirs...); err != nil && !storage.IsACLError(err) {
		log.Printf("доступ QEMU к дискам: %v", err)
	}
}
