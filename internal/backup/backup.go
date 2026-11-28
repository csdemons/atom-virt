// Package backup writes a virtual machine into a single archive and brings it
// back.
//
// The archive is a plain tar: meta.json plus a compressed qcow2 disk. Plain tar
// because it is inspectable with standard tools when something goes wrong at
// 3 a.m.; compressed qcow2 because a mostly empty 40 GiB disk would otherwise
// archive as 40 GiB of zeros.
package backup

import (
	"archive/tar"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	metaName = "meta.json"
	diskName = "disk.qcow2"

	// stampLayout is fixed width, which is what lets List recover the VM name
	// from the file name without opening every archive. Microseconds keep two
	// backups of the same VM from colliding within a second.
	stampLayout = "20060102-150405.000000"
	stampLen    = len("20060102-150405.000000")
)

// Meta is what travels with the disk.
type Meta struct {
	Name        string `json:"name"`
	Template    string `json:"template,omitempty"`
	Description string `json:"description,omitempty"`
	MemoryMiB   int    `json:"memory_mib"`
	VCPUs       int    `json:"vcpus"`
	Network     string `json:"network,omitempty"`
	DiskFormat  string `json:"disk_format"`
	// Firmware settings have to travel with the archive: restoring a UEFI
	// machine as BIOS produces a disk that cannot boot.
	Firmware   string    `json:"firmware,omitempty"`
	SecureBoot bool      `json:"secure_boot,omitempty"`
	TPM        bool      `json:"tpm,omitempty"`
	PinCPUs    string    `json:"pin_cpus,omitempty"`
	HugePages  bool      `json:"hugepages,omitempty"`
	NUMANode   string    `json:"numa_node,omitempty"`
	SourceHost string    `json:"source_host,omitempty"`
	Actor      string    `json:"actor,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// Archive describes a backup file on disk.
type Archive struct {
	File    string    `json:"file"`
	VM      string    `json:"vm"`
	Size    int64     `json:"size_bytes"`
	Created time.Time `json:"created_at"`

	VerifiedAt    *time.Time `json:"verified_at,omitempty"`
	VerifyOK      *bool      `json:"verify_ok,omitempty"`
	VerifyMessage string     `json:"verify_message,omitempty"`
}

// Verification is the outcome of the last restore test of an archive. The index
// lives next to the archives: a copy is only as good as its last proven
// restore, and that fact has to survive a restart.
type Verification struct {
	At      time.Time `json:"at"`
	OK      bool      `json:"ok"`
	Message string    `json:"message,omitempty"`
	// GuestResponded separates "the hypervisor started it" from "an operating
	// system is actually running": only the guest agent can prove the latter.
	GuestResponded bool `json:"guest_responded"`
}

// Index maps an archive file name to its last verification.
type Index map[string]Verification

// LoadIndex reads verify.json from dir, returning an empty index when the file
// is absent or unreadable: a missing index must never block listing backups.
func LoadIndex(dir string) Index {
	raw, err := os.ReadFile(filepath.Join(dir, "verify.json"))
	if err != nil {
		return Index{}
	}
	var idx Index
	if err := json.Unmarshal(raw, &idx); err != nil || idx == nil {
		return Index{}
	}
	return idx
}

// Save writes the index back.
func (i Index) Save(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(i, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "verify.json"), raw, 0o644)
}

// Runner executes one command; qemu-img is the only one needed here.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// Create writes a backup of srcDisk into destDir and returns its description.
func Create(ctx context.Context, run Runner, qemuImg, srcDisk, destDir string, meta Meta, now time.Time) (Archive, error) {
	if _, err := os.Stat(srcDisk); err != nil {
		return Archive{}, fmt.Errorf("disk %s: %w", srcDisk, err)
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return Archive{}, fmt.Errorf("create %s: %w", destDir, err)
	}

	// A temporary flattened copy: qemu-img refuses to write over an existing
	// file, so the name is reserved and removed first.
	tmpFile, err := os.CreateTemp(destDir, "disk-*.qcow2")
	if err != nil {
		return Archive{}, fmt.Errorf("temp file: %w", err)
	}
	tmp := tmpFile.Name()
	tmpFile.Close()
	os.Remove(tmp)
	defer os.Remove(tmp)

	if out, err := run.Run(ctx, qemuImg, "convert", "-c", "-O", "qcow2", srcDisk, tmp); err != nil {
		return Archive{}, fmt.Errorf("copy disk: %v: %s", err, strings.TrimSpace(string(out)))
	}

	meta.CreatedAt = now.UTC()
	raw, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return Archive{}, fmt.Errorf("encode meta: %w", err)
	}

	if meta.Name == "" {
		return Archive{}, fmt.Errorf("vm name is required")
	}
	file := fmt.Sprintf("%s-%s.tar", meta.Name, now.UTC().Format(stampLayout))
	path := filepath.Join(destDir, file)
	if err := writeTar(path, raw, tmp); err != nil {
		return Archive{}, err
	}

	info, err := os.Stat(path)
	if err != nil {
		return Archive{}, fmt.Errorf("stat %s: %w", path, err)
	}
	return Archive{File: file, VM: meta.Name, Size: info.Size(), Created: meta.CreatedAt}, nil
}

func writeTar(path string, meta []byte, diskPath string) error {
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	defer f.Close()

	tw := tar.NewWriter(f)
	defer tw.Close()

	if err := tw.WriteHeader(&tar.Header{
		Name:    metaName,
		Mode:    0o644,
		Size:    int64(len(meta)),
		ModTime: time.Now(),
	}); err != nil {
		return fmt.Errorf("write meta header: %w", err)
	}
	if _, err := tw.Write(meta); err != nil {
		return fmt.Errorf("write meta: %w", err)
	}

	disk, err := os.Open(diskPath)
	if err != nil {
		return fmt.Errorf("open disk: %w", err)
	}
	defer disk.Close()

	info, err := disk.Stat()
	if err != nil {
		return fmt.Errorf("stat disk: %w", err)
	}
	if err := tw.WriteHeader(&tar.Header{
		Name:    diskName,
		Mode:    0o644,
		Size:    info.Size(),
		ModTime: time.Now(),
	}); err != nil {
		return fmt.Errorf("write disk header: %w", err)
	}
	if _, err := io.Copy(tw, disk); err != nil {
		return fmt.Errorf("write disk: %w", err)
	}
	return nil
}

// List returns the archives in dir, newest first.
func List(dir string) ([]Archive, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	out := make([]Archive, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".tar") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		created := info.ModTime().UTC()
		vm := vmFromFile(e.Name())
		if stamp := stampFromFile(e.Name()); stamp != "" {
			if parsed, err := time.Parse(stampLayout, stamp); err == nil {
				created = parsed.UTC()
			}
		}
		out = append(out, Archive{File: e.Name(), VM: vm, Size: info.Size(), Created: created})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out, nil
}

// vmFromFile recovers the VM name from <vm>-<stamp>.tar.
func vmFromFile(name string) string {
	base := strings.TrimSuffix(name, ".tar")
	if len(base) <= stampLen+1 {
		return base
	}
	return base[:len(base)-stampLen-1]
}

func stampFromFile(name string) string {
	base := strings.TrimSuffix(name, ".tar")
	if len(base) <= stampLen {
		return ""
	}
	return base[len(base)-stampLen:]
}

// Extract writes the disk from an archive to targetDisk and returns its meta.
func Extract(ctx context.Context, archivePath, targetDisk string) (Meta, error) {
	var meta Meta

	f, err := os.Open(archivePath)
	if err != nil {
		return meta, fmt.Errorf("open archive: %w", err)
	}
	defer f.Close()

	if err := os.MkdirAll(filepath.Dir(targetDisk), 0o755); err != nil {
		return meta, fmt.Errorf("create %s: %w", filepath.Dir(targetDisk), err)
	}

	tr := tar.NewReader(f)
	sawDisk := false
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return meta, fmt.Errorf("read archive: %w", err)
		}
		switch header.Name {
		case metaName:
			if err := json.NewDecoder(io.LimitReader(tr, 1<<20)).Decode(&meta); err != nil {
				return meta, fmt.Errorf("decode meta: %w", err)
			}
		case diskName:
			out, err := os.Create(targetDisk)
			if err != nil {
				return meta, fmt.Errorf("create %s: %w", targetDisk, err)
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				os.Remove(targetDisk)
				return meta, fmt.Errorf("extract disk: %w", err)
			}
			if err := out.Close(); err != nil {
				os.Remove(targetDisk)
				return meta, fmt.Errorf("close %s: %w", targetDisk, err)
			}
			sawDisk = true
		default:
			// Anything else is ignored on purpose: an archive is a fixed
			// format, and honouring arbitrary entries is how tar becomes a
			// path traversal bug.
		}
	}
	if !sawDisk {
		os.Remove(targetDisk)
		return meta, fmt.Errorf("archive has no %s", diskName)
	}
	if meta.MemoryMiB == 0 {
		meta.MemoryMiB = 1024
	}
	if meta.VCPUs == 0 {
		meta.VCPUs = 1
	}
	if meta.DiskFormat == "" {
		meta.DiskFormat = "qcow2"
	}
	return meta, nil
}

// Delete removes one archive.
func Delete(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
