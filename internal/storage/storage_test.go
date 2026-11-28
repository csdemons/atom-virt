package storage

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeHost struct {
	exists  map[string]bool
	log     []string
	respond func(name string, args []string) (string, error)
}

func (f *fakeHost) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	f.log = append(f.log, name+" "+strings.Join(args, " "))
	if f.respond != nil {
		out, err := f.respond(name, args)
		return []byte(out), err
	}
	return nil, nil
}

func (f *fakeHost) Exists(path string) bool    { return f.exists[path] }
func (f *fakeHost) MkdirAll(path string) error { return nil }

// Glob answers from the same exists map: a pattern matches the keys it can.
func (f *fakeHost) Glob(pattern string) ([]string, error) {
	var out []string
	for path := range f.exists {
		if ok, _ := filepath.Match(pattern, path); ok {
			out = append(out, path)
		}
	}
	return out, nil
}
func (f *fakeHost) DiskUsage(path string) (uint64, uint64, error) {
	return 10 << 30, 20 << 30, nil
}

func (f *fakeHost) called(substr string) bool {
	for _, line := range f.log {
		if strings.Contains(line, substr) {
			return true
		}
	}
	return false
}

func TestValidate(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		ok   bool
	}{
		{"dir ok", Config{Name: "local", Kind: KindDir, Path: "/var/lib/atom-virt/disks"}, true},
		{"dir without path", Config{Name: "local", Kind: KindDir}, false},
		{"iscsi ok", Config{Name: "san", Kind: KindISCSI, Path: "/mnt/san", Portal: "10.0.0.5:3260", Target: "iqn.2005-10.org.freenas.ctl:vm"}, true},
		{"iscsi without portal", Config{Name: "san", Kind: KindISCSI, Path: "/mnt/san", Target: "iqn.x"}, false},
		{"iscsi without target", Config{Name: "san", Kind: KindISCSI, Path: "/mnt/san", Portal: "10.0.0.5:3260"}, false},
		{"iscsi without mount point", Config{Name: "san", Kind: KindISCSI, Portal: "10.0.0.5:3260", Target: "iqn.x"}, false},
		{"unknown kind", Config{Name: "x", Kind: "ceph", Path: "/x"}, false},
		{"name with space", Config{Name: "my disk", Kind: KindDir, Path: "/x"}, false},
	}
	for _, c := range cases {
		err := c.cfg.Validate()
		if c.ok && err != nil {
			t.Errorf("%s: unexpected error %v", c.name, err)
		}
		if !c.ok && err == nil {
			t.Errorf("%s: expected an error", c.name)
		}
		if err != nil && !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: error must wrap ErrInvalid, got %v", c.name, err)
		}
	}
}

func TestDevicePath(t *testing.T) {
	got := DevicePath("10.0.0.5:3260", "iqn.2005-10.org.freenas.ctl:vm", 2)
	want := "/dev/disk/by-path/ip-10.0.0.5:3260-iscsi-iqn.2005-10.org.freenas.ctl:vm-lun-2"
	if got != want {
		t.Fatalf("DevicePath = %s, want %s", got, want)
	}

	// A portal without a port defaults to 3260.
	got = DevicePath("10.0.0.5", "iqn.test", 0)
	if !strings.HasPrefix(got, "/dev/disk/by-path/ip-10.0.0.5:3260-") {
		t.Fatalf("portal without a port was not normalised: %s", got)
	}
}

func TestAttachISCSIMissingCommand(t *testing.T) {
	cfg := Config{Name: "san", Kind: KindISCSI, Path: "/mnt/san", Portal: "10.0.0.5:3260", Target: "iqn.test"}
	host := &fakeHost{respond: func(name string, args []string) (string, error) {
		return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
	}}

	_, err := New(host).Attach(context.Background(), cfg)
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("a missing iscsiadm must be a configuration error, got %v", err)
	}
	if !strings.Contains(err.Error(), "open-iscsi") {
		t.Fatalf("the error must say what to install, got %v", err)
	}
}

func TestAttachISCSI(t *testing.T) {
	cfg := Config{Name: "san", Kind: KindISCSI, Path: "/mnt/san", Portal: "10.0.0.5:3260", Target: "iqn.test"}
	device := DevicePath(cfg.Portal, cfg.Target, 0)

	// The fake is stateful on purpose: findmnt reports the mount only after the
	// mount command ran, which is what the real host does.
	mounted := false
	host := &fakeHost{
		exists: map[string]bool{device: true},
		respond: func(name string, args []string) (string, error) {
			switch name {
			case "blkid":
				return "ext4\n", nil
			case "mount":
				mounted = true
				return "", nil
			case "findmnt":
				if mounted {
					return cfg.Path + "\n", nil
				}
				return "", nil
			}
			return "", nil
		},
	}
	m := New(host)
	st, err := m.Attach(context.Background(), cfg)
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	if !st.Active {
		t.Fatal("datastore is not active after attach")
	}
	if st.Device != device {
		t.Fatalf("device = %s, want %s", st.Device, device)
	}
	if st.Total == 0 {
		t.Fatal("total space was not read")
	}
	for _, want := range []string{"sendtargets", "--login", "blkid", "mount"} {
		if !host.called(want) {
			t.Fatalf("expected %q to be called, log: %v", want, host.log)
		}
	}
}

func TestAttachRefusesUnformattedLUN(t *testing.T) {
	cfg := Config{Name: "san", Kind: KindISCSI, Path: "/mnt/san", Portal: "10.0.0.5:3260", Target: "iqn.test"}
	device := DevicePath(cfg.Portal, cfg.Target, 0)

	host := &fakeHost{
		exists: map[string]bool{device: true},
		respond: func(name string, args []string) (string, error) {
			if name == "blkid" {
				return "", errors.New("exit status 2") // no signature
			}
			return "", nil
		},
	}
	m := New(host)
	_, err := m.Attach(context.Background(), cfg)
	if err == nil {
		t.Fatal("attaching an unformatted LUN must fail")
	}
	if !strings.Contains(err.Error(), "no filesystem") {
		t.Fatalf("the error must say why, got %v", err)
	}
	if host.called("mount") {
		t.Fatal("nothing may be mounted on an unformatted LUN")
	}
}

func TestAttachWaitsForDevice(t *testing.T) {
	cfg := Config{Name: "san", Kind: KindISCSI, Path: "/mnt/san", Portal: "10.0.0.5:3260", Target: "iqn.test"}

	host := &fakeHost{exists: map[string]bool{}} // udev never publishes it
	m := New(host)
	m.deviceWait = 50 * time.Millisecond

	start := time.Now()
	if _, err := m.Attach(context.Background(), cfg); err == nil {
		t.Fatal("expected an error when the LUN never appears")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("the wait was not bounded: %s", elapsed)
	}
}

func TestDetachISCSI(t *testing.T) {
	cfg := Config{Name: "san", Kind: KindISCSI, Path: "/mnt/san", Portal: "10.0.0.5:3260", Target: "iqn.test"}
	device := DevicePath(cfg.Portal, cfg.Target, 0)

	host := &fakeHost{
		exists: map[string]bool{device: true},
		respond: func(name string, args []string) (string, error) {
			if name == "findmnt" {
				return "/mnt/san\n", nil
			}
			return "", nil
		},
	}
	m := New(host)
	if err := m.Detach(context.Background(), cfg); err != nil {
		t.Fatalf("detach: %v", err)
	}
	if !host.called("umount /mnt/san") {
		t.Fatalf("umount was not called: %v", host.log)
	}
	if !host.called("--logout") {
		t.Fatalf("iscsi logout was not called: %v", host.log)
	}
}

// TestRequireMountCatchesLostMount covers the silent failure: the NFS or SAN
// mount disappears, the directory under the mount point stays, and without this
// check images are written to the local disk while the panel shows the datastore
// as healthy.
func TestRequireMountCatchesLostMount(t *testing.T) {
	ctx := context.Background()
	path := "/mnt/san"

	host := &fakeHost{
		exists: map[string]bool{path: true},
		respond: func(name string, args []string) (string, error) {
			if name == "findmnt" {
				return "", nil // nothing mounted
			}
			return "", nil
		},
	}
	m := New(host)
	cfg := Config{Name: "san", Kind: KindDir, Path: path, RequireMount: true}

	st := m.Status(ctx, cfg)
	if st.Active {
		t.Fatal("a plain directory under a lost mount must not count as an active datastore")
	}
	if !strings.Contains(st.Message, "не смонтирован") {
		t.Fatalf("the reason must say so, got %q", st.Message)
	}
	if _, err := m.Attach(ctx, cfg); err == nil {
		t.Fatal("attaching an unmounted target must fail")
	}

	// With the mount present the same datastore is fine.
	host.respond = func(name string, args []string) (string, error) {
		if name == "findmnt" {
			return path + "\n", nil
		}
		return "", nil
	}
	if st := m.Status(ctx, cfg); !st.Active {
		t.Fatalf("a mounted target must be active: %+v", st)
	}
}

func TestRequireMountIgnoresContainingMount(t *testing.T) {
	ctx := context.Background()
	path := "/mnt/san"

	// This is what findmnt really prints on a host when the SAN is gone: the
	// mount that contains the directory, not the directory itself.
	host := &fakeHost{
		exists: map[string]bool{path: true},
		respond: func(name string, args []string) (string, error) {
			if name == "findmnt" {
				return "/\n", nil
			}
			return "", nil
		},
	}
	st := New(host).Status(ctx, Config{Name: "san", Kind: KindDir, Path: path, RequireMount: true})
	if st.Active {
		t.Fatal("a directory under / is not a mount point")
	}
}

func TestDirWithoutRequireMount(t *testing.T) {
	ctx := context.Background()
	path := "/var/lib/atom-virt/disks"
	host := &fakeHost{exists: map[string]bool{path: true}}
	m := New(host)

	st := m.Status(ctx, Config{Name: "local", Kind: KindDir, Path: path})
	if !st.Active {
		t.Fatal("a plain directory datastore stays allowed")
	}
	if host.called("findmnt") {
		t.Fatal("no mount check is needed unless the datastore asks for it")
	}
}

// TestISCSIRequiresTheExpectedMountPoint covers the second silent write path:
// the LUN is mounted, but somewhere else, so cfg.Path is a plain directory and
// images would land on the local disk.
func TestISCSIRequiresTheExpectedMountPoint(t *testing.T) {
	ctx := context.Background()
	cfg := Config{Name: "san", Kind: KindISCSI, Path: "/mnt/san", Portal: "10.0.0.5:3260", Target: "iqn.test"}
	device := DevicePath(cfg.Portal, cfg.Target, 0)

	host := &fakeHost{
		exists: map[string]bool{device: true, cfg.Path: true},
		respond: func(name string, args []string) (string, error) {
			if name == "findmnt" {
				return "/mnt/somewhere-else\n", nil
			}
			return "", nil
		},
	}
	m := New(host)

	st := m.Status(ctx, cfg)
	if st.Active {
		t.Fatal("a LUN mounted at another path must not count as this datastore")
	}
	if !strings.Contains(st.Message, "смонтирован в") {
		t.Fatalf("the reason must name the real mount point, got %q", st.Message)
	}
	if _, err := m.Attach(ctx, cfg); err == nil {
		t.Fatal("attach must refuse a LUN mounted somewhere else")
	}
}

// TestWWIDResolution covers the SAN case that by-path cannot: the LUN is
// addressed by identifier, and a device reporting a different WWID is refused.
func TestWWIDResolution(t *testing.T) {
	ctx := context.Background()
	wwid := "3600508b400105e210000900000490000"
	byID := WWIDPath(wwid)

	host := &fakeHost{
		exists: map[string]bool{byID: true, "/dev/dm-3": true, "/mnt/san": true},
		respond: func(name string, args []string) (string, error) {
			switch name {
			case "readlink":
				return "/dev/dm-3\n", nil
			case "findmnt":
				if len(args) > 0 && args[len(args)-1] == "/dev/dm-3" {
					return "/mnt/san\n", nil
				}
				return "/mnt/san\n", nil
			}
			return "", nil
		},
	}
	cfg := Config{Name: "san", Kind: KindISCSI, Path: "/mnt/san",
		Portal: "10.0.0.5:3260", Target: "iqn.test", WWID: wwid}

	st := New(host).Status(ctx, cfg)
	if !st.Active {
		t.Fatalf("a mounted LUN with the right WWID must be active: %+v", st)
	}
	if st.Device != "/dev/dm-3" {
		t.Fatalf("device = %q, want the resolved node", st.Device)
	}
	if st.WWIDResolved != wwid {
		t.Fatalf("wwid = %q", st.WWIDResolved)
	}

	// A device that reports another WWID must not be trusted.
	other := &fakeHost{
		exists: map[string]bool{"/mnt/san": true},
		respond: func(name string, args []string) (string, error) {
			if name == "readlink" {
				return "/dev/dm-4\n", nil
			}
			return "", nil
		},
	}
	bad := cfg
	bad.WWID = "39999999999999999999999999999999"
	if st := New(other).Status(ctx, bad); st.Active {
		t.Fatalf("a mismatched WWID must be refused, got %+v", st)
	}
}

func TestPathsForCountsPortals(t *testing.T) {
	ctx := context.Background()
	cfg := Config{Name: "san", Kind: KindISCSI, Path: "/mnt/san",
		Portal: "10.0.0.5:3260", Target: "iqn.test", LUN: 0}

	p1 := "/dev/disk/by-path/ip-10.0.0.5:3260-iscsi-iqn.test-lun-0"
	p2 := "/dev/disk/by-path/ip-10.0.0.6:3260-iscsi-iqn.test-lun-0"

	host := &fakeHost{
		exists: map[string]bool{p1: true, p2: true, "/mnt/san": true},
		respond: func(name string, args []string) (string, error) {
			if name == "readlink" {
				return "/dev/dm-5\n", nil
			}
			if name == "findmnt" {
				return "/mnt/san\n", nil
			}
			return "", nil
		},
	}
	st := New(host).Status(ctx, cfg)
	if len(st.Paths) != 2 {
		t.Fatalf("expected two SCSI paths, got %v", st.Paths)
	}
}

func TestAttachDir(t *testing.T) {
	cfg := Config{Name: "local", Kind: KindDir, Path: "/var/lib/atom-virt/disks"}
	host := &fakeHost{exists: map[string]bool{cfg.Path: true}}
	m := New(host)

	st, err := m.Attach(context.Background(), cfg)
	if err != nil {
		t.Fatalf("attach dir: %v", err)
	}
	if !st.Active {
		t.Fatal("a directory datastore is always active")
	}
}

func TestParseSize(t *testing.T) {
	cases := map[string]uint64{
		"10G":  10 << 30,
		"512M": 512 << 20,
		"1T":   1 << 40,
		"100":  100,
	}
	for in, want := range cases {
		got, err := ParseSize(in)
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if got != want {
			t.Fatalf("%s = %d, want %d", in, got, want)
		}
	}
	if _, err := ParseSize(""); err == nil {
		t.Fatal("an empty size must fail")
	}
}
