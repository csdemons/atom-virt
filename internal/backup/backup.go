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
	"bytes"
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
	// diskName is the old single-disk name; archives still containing it are
	// read as a one-disk backup.
	diskName  = "disk.qcow2"
	nvramName = "nvram.fd"

	// stampLayout is fixed width, which is what lets List recover the VM name
	// from the file name without opening every archive. Microseconds keep two
	// backups of the same VM from colliding within a second.
	stampLayout = "20060102-150405.000000"
	stampLen    = len("20060102-150405.000000")
)

// Meta is what travels with the disk.
// NIC is one network card as it was on the source machine.
type NIC struct {
	Network string `json:"network,omitempty"`
	Bridge  string `json:"bridge,omitempty"`
	MAC     string `json:"mac,omitempty"`
}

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
	Firmware   string `json:"firmware,omitempty"`
	SecureBoot bool   `json:"secure_boot,omitempty"`
	TPM        bool   `json:"tpm,omitempty"`
	PinCPUs    string `json:"pin_cpus,omitempty"`
	HugePages  bool   `json:"hugepages,omitempty"`
	NUMANode   string `json:"numa_node,omitempty"`
	// Disks lists the archive members in boot order; NICs is the full set of
	// cards, so a restore brings back the network topology, not just one card.
	Disks []string `json:"disks,omitempty"`
	NICs  []NIC    `json:"nics,omitempty"`
	// NVRAM and TPMState say whether the archive carries those files. They are
	// captured best-effort: the control plane may not be allowed to read them.
	NVRAM      bool      `json:"nvram,omitempty"`
	TPMState   bool      `json:"tpm_state,omitempty"`
	Warnings   []string  `json:"warnings,omitempty"`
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
	// Started says the machine booted far enough to be running. A copy that
	// started but never answered is not a verified copy.
	Started bool `json:"started"`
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

// Source is what goes into the archive. Disks are copied in the given order;
// NVRAM is the UEFI variable store and TPMDir the swtpm state directory, both
// optional and both only readable when the control plane runs with privileges.
type Source struct {
	Disks  []string
	NVRAM  string
	TPMDir string
}

// Payload is what comes out of an archive into a working directory.
type Payload struct {
	Meta   Meta
	Disks  []string // extracted disk paths, in boot order
	NVRAM  string   // extracted variable store, empty when absent
	TPMDir string   // extracted swtpm state, empty when absent
}

// Create writes a backup of src into destDir and returns its description.
func Create(ctx context.Context, run Runner, qemuImg string, src Source, destDir string, meta Meta, now time.Time) (Archive, error) {
	if meta.Name == "" {
		return Archive{}, fmt.Errorf("vm name is required")
	}
	if len(src.Disks) == 0 {
		return Archive{}, fmt.Errorf("no disks to back up")
	}
	for _, disk := range src.Disks {
		if _, err := os.Stat(disk); err != nil {
			return Archive{}, fmt.Errorf("disk %s: %w", disk, err)
		}
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return Archive{}, fmt.Errorf("create %s: %w", destDir, err)
	}

	// Every disk is flattened into a temporary compressed qcow2 first: the
	// archive must be self-contained, with no backing chain behind it.
	var entries []archiveEntry
	var temp []string
	defer func() {
		for _, p := range temp {
			os.RemoveAll(p)
		}
	}()

	for i, disk := range src.Disks {
		tmpFile, err := os.CreateTemp(destDir, "disk-*.qcow2")
		if err != nil {
			return Archive{}, fmt.Errorf("temp file: %w", err)
		}
		tmp := tmpFile.Name()
		tmpFile.Close()
		os.Remove(tmp)
		temp = append(temp, tmp)

		if out, err := run.Run(ctx, qemuImg, "convert", "-c", "-O", "qcow2", disk, tmp); err != nil {
			return Archive{}, fmt.Errorf("copy disk %s: %v: %s", disk, err, strings.TrimSpace(string(out)))
		}
		entries = append(entries, archiveEntry{
			Name: fmt.Sprintf("disk-%d.qcow2", i),
			Path: tmp,
		})
		meta.Disks = append(meta.Disks, fmt.Sprintf("disk-%d.qcow2", i))
	}

	if src.NVRAM != "" {
		if _, err := os.Stat(src.NVRAM); err == nil {
			entries = append(entries, archiveEntry{Name: nvramName, Path: src.NVRAM})
			meta.NVRAM = true
		} else {
			meta.Warnings = append(meta.Warnings, "UEFI NVRAM не прочитан: "+err.Error())
		}
	}
	if src.TPMDir != "" {
		files, err := dirEntries(src.TPMDir)
		if err != nil {
			meta.Warnings = append(meta.Warnings, "состояние vTPM не прочитано: "+err.Error())
		} else {
			entries = append(entries, files...)
			meta.TPMState = true
		}
	}

	meta.CreatedAt = now.UTC()
	raw, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return Archive{}, fmt.Errorf("encode meta: %w", err)
	}

	file := fmt.Sprintf("%s-%s.tar", meta.Name, now.UTC().Format(stampLayout))
	path := filepath.Join(destDir, file)
	if err := writeArchive(path, raw, entries); err != nil {
		return Archive{}, err
	}

	info, err := os.Stat(path)
	if err != nil {
		return Archive{}, fmt.Errorf("stat %s: %w", path, err)
	}
	return Archive{File: file, VM: meta.Name, Size: info.Size(), Created: meta.CreatedAt}, nil
}

type archiveEntry struct {
	Name string
	Path string
}

// dirEntries lists files under dir with the "tpm/" prefix inside the archive.
func dirEntries(dir string) ([]archiveEntry, error) {
	var out []archiveEntry
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		out = append(out, archiveEntry{Name: "tpm/" + filepath.ToSlash(rel), Path: path})
		return nil
	})
	return out, err
}

func writeArchive(path string, meta []byte, entries []archiveEntry) error {
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	defer f.Close()

	tw := tar.NewWriter(f)
	defer tw.Close()

	if err := writeTarFile(tw, metaName, bytes.NewReader(meta), int64(len(meta)), 0o644); err != nil {
		return err
	}
	for _, entry := range entries {
		info, err := os.Stat(entry.Path)
		if err != nil {
			return fmt.Errorf("stat %s: %w", entry.Path, err)
		}
		src, err := os.Open(entry.Path)
		if err != nil {
			return fmt.Errorf("open %s: %w", entry.Path, err)
		}
		err = writeTarFile(tw, entry.Name, src, info.Size(), 0o644)
		src.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func writeTarFile(tw *tar.Writer, name string, r io.Reader, size int64, mode int64) error {
	if err := tw.WriteHeader(&tar.Header{
		Name:    name,
		Mode:    mode,
		Size:    size,
		ModTime: time.Now(),
	}); err != nil {
		return fmt.Errorf("write %s header: %w", name, err)
	}
	if _, err := io.Copy(tw, r); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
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

// Extract unpacks an archive into dir and returns what it found.
//
// Only the names this package writes are accepted: honouring arbitrary tar
// entries is how a backup becomes a path traversal bug.
func Extract(ctx context.Context, archivePath, dir string) (Payload, error) {
	var payload Payload

	f, err := os.Open(archivePath)
	if err != nil {
		return payload, fmt.Errorf("open archive: %w", err)
	}
	defer f.Close()

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return payload, fmt.Errorf("create %s: %w", dir, err)
	}

	tr := tar.NewReader(f)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return payload, fmt.Errorf("read archive: %w", err)
		}

		switch {
		case header.Name == metaName:
			if err := json.NewDecoder(io.LimitReader(tr, 1<<20)).Decode(&payload.Meta); err != nil {
				return payload, fmt.Errorf("decode meta: %w", err)
			}
		case header.Name == diskName || strings.HasPrefix(header.Name, "disk-"):
			// disk.qcow2 is the old single-disk layout; keep reading it.
			out := filepath.Join(dir, filepath.Base(header.Name))
			if err := writeFile(out, tr, header.Size); err != nil {
				return payload, err
			}
			payload.Disks = append(payload.Disks, out)
		case header.Name == nvramName:
			out := filepath.Join(dir, nvramName)
			if err := writeFile(out, tr, header.Size); err != nil {
				return payload, err
			}
			payload.NVRAM = out
		case strings.HasPrefix(header.Name, "tpm/"):
			// The name is validated against the fixed prefix, so a crafted
			// archive cannot escape the directory.
			rel := strings.TrimPrefix(header.Name, "tpm/")
			if rel == "" || strings.Contains(rel, "..") {
				continue
			}
			out := filepath.Join(dir, "tpm", filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
				return payload, err
			}
			if err := writeFile(out, tr, header.Size); err != nil {
				return payload, err
			}
			payload.TPMDir = filepath.Join(dir, "tpm")
		}
	}

	if len(payload.Disks) == 0 {
		return payload, fmt.Errorf("archive has no disk images")
	}
	sort.Strings(payload.Disks) // disk-10 before disk-2 by name, order fixed below
	payload.Disks = orderDisks(payload.Disks)

	if payload.Meta.MemoryMiB == 0 {
		payload.Meta.MemoryMiB = 1024
	}
	if payload.Meta.VCPUs == 0 {
		payload.Meta.VCPUs = 1
	}
	if payload.Meta.DiskFormat == "" {
		payload.Meta.DiskFormat = "qcow2"
	}
	return payload, nil
}

// orderDisks sorts disk-N.qcow2 by N, not by string.
func orderDisks(paths []string) []string {
	sort.Slice(paths, func(i, j int) bool {
		return diskIndex(paths[i]) < diskIndex(paths[j])
	})
	return paths
}

func diskIndex(path string) int {
	base := filepath.Base(path)
	if base == diskName {
		return 0
	}
	var n int
	if _, err := fmt.Sscanf(base, "disk-%d.qcow2", &n); err != nil {
		return 1 << 20
	}
	return n
}

func writeFile(path string, r io.Reader, size int64) error {
	out, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	if _, err := io.Copy(out, r); err != nil {
		out.Close()
		os.Remove(path)
		return fmt.Errorf("extract %s: %w", path, err)
	}
	if err := out.Close(); err != nil {
		os.Remove(path)
		return fmt.Errorf("close %s: %w", path, err)
	}
	return nil
}

// Delete removes one archive.
func Delete(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
