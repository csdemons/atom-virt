package helper

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeRunner struct{ log []string }

func (f *fakeRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	f.log = append(f.log, name+" "+strings.Join(args, " "))
	return nil, nil
}

func TestCheckDst(t *testing.T) {
	s := &Server{}
	ok := []string{
		"/var/lib/libvirt/qemu/nvram/web-01_VARS.fd",
		"/var/lib/libvirt/swtpm/1234/tpm2/state",
	}
	for _, p := range ok {
		if err := s.checkDst(p); err != nil {
			t.Errorf("%s must be allowed: %v", p, err)
		}
	}

	bad := []string{
		"/etc/passwd",
		"/var/lib/libvirt/qemu/nvram/../../../../etc/shadow",
		"relative/path",
		"/var/lib/libvirt/qemu/nvram",
	}
	for _, p := range bad {
		if err := s.checkDst(p); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s must be refused, got %v", p, err)
		}
	}
}

func TestCopyFileInsideRoot(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	root := filepath.Join(dir, "nvram")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "VARS.fd")
	if err := os.WriteFile(src, []byte("nvram-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := &Server{AllowedRoots: []string{root}}
	dst := filepath.Join(root, "web-01_VARS.fd")
	if err := s.Handle(ctx, Request{Op: OpCopyFile, Src: src, Dst: dst}); err != nil {
		t.Fatalf("copy: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "nvram-bytes" {
		t.Fatalf("copy result: %q err=%v", got, err)
	}

	// Outside the root is refused before anything is written.
	outside := filepath.Join(dir, "escape.fd")
	if err := s.Handle(ctx, Request{Op: OpCopyFile, Src: src, Dst: outside}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden, got %v", err)
	}
	if _, err := os.Stat(outside); err == nil {
		t.Fatal("the helper wrote outside its root")
	}
}

func TestUnknownOpRefused(t *testing.T) {
	s := &Server{}
	if err := s.Handle(context.Background(), Request{Op: Op("run_shell")}); err == nil {
		t.Fatal("an unknown operation must be refused")
	}
}

func TestISCSIAttachRunsTheRightCommands(t *testing.T) {
	ctx := context.Background()
	run := &fakeRunner{}
	s := &Server{Run: run, DeviceWait: 10 * time.Millisecond}

	err := s.Handle(ctx, Request{
		Op:     OpISCSIAttach,
		Portal: "10.0.0.5:3260",
		Target: "iqn.test",
		LUN:    0,
		Mount:  t.TempDir(),
	})
	// The device never appears in this fake, so the call ends with a timeout -
	// what matters is that discovery and login were attempted first.
	if err == nil {
		t.Fatal("expected a wait timeout for a device that does not exist")
	}
	joined := strings.Join(run.log, "\n")
	for _, want := range []string{"discovery", "--login"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q in %v", want, run.log)
		}
	}
}

func TestISCSIDetach(t *testing.T) {
	run := &fakeRunner{}
	s := &Server{Run: run}
	if err := s.Handle(context.Background(), Request{
		Op: OpISCSIDetach, Portal: "10.0.0.5:3260", Target: "iqn.test", Mount: "/mnt/san",
	}); err != nil {
		t.Fatalf("detach: %v", err)
	}
	joined := strings.Join(run.log, "\n")
	for _, want := range []string{"umount /mnt/san", "--logout"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q in %v", want, run.log)
		}
	}
}

func TestClientOverSocket(t *testing.T) {
	dir := t.TempDir()
	socket := filepath.Join(dir, "helper.sock")
	root := filepath.Join(dir, "nvram")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := &Server{AllowedRoots: []string{root}}
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, socket, srv, -1) }()

	client := NewClient(socket)
	for i := 0; i < 200 && !client.Available(); i++ {
		time.Sleep(5 * time.Millisecond)
	}

	src := filepath.Join(dir, "src.fd")
	if err := os.WriteFile(src, []byte("bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(root, "dst.fd")
	if err := client.Call(ctx, Request{Op: OpCopyFile, Src: src, Dst: dst}); err != nil {
		t.Fatalf("call: %v", err)
	}
	if _, err := os.Stat(dst); err != nil {
		t.Fatalf("file not copied: %v", err)
	}

	// A forbidden destination comes back as an error, not as a panic.
	if err := client.Call(ctx, Request{Op: OpCopyFile, Src: src, Dst: "/etc/passwd"}); err == nil {
		t.Fatal("the helper must refuse paths outside its roots")
	}

	cancel()
	<-done
}
