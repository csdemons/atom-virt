package virt

import (
	"errors"
	"reflect"
	"testing"
)

func TestParseCPUSet(t *testing.T) {
	cases := []struct {
		in   string
		want []int
	}{
		{"0", []int{0}},
		{"0-3", []int{0, 1, 2, 3}},
		{"0-1,4,6-7", []int{0, 1, 4, 6, 7}},
		{" 2 - 3 , 8 ", []int{2, 3, 8}},
	}
	for _, c := range cases {
		got, err := ParseCPUSet(c.in)
		if err != nil {
			t.Fatalf("%q: %v", c.in, err)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Fatalf("%q = %v, want %v", c.in, got, c.want)
		}
	}

	for _, bad := range []string{"", "x", "5-2", "-1", "1-"} {
		if _, err := ParseCPUSet(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: want ErrInvalid, got %v", bad, err)
		}
	}
}

func TestCPUSetString(t *testing.T) {
	if got := CPUSetString([]int{2, 3, 4}); got != "2,3,4" {
		t.Fatalf("got %q", got)
	}
}

func TestSpecValidatePerformance(t *testing.T) {
	base := Spec{
		Name: "vm", MemoryMiB: 1024, VCPUs: 2,
		DiskPath: "/tmp/x.qcow2", DiskFormat: "qcow2",
	}

	ok := base
	ok.PinCPUs = "2-5"
	ok.NUMANode = "1"
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid pinning rejected: %v", err)
	}

	badPin := base
	badPin.PinCPUs = "5-2"
	if err := badPin.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad pinning: want ErrInvalid, got %v", err)
	}

	badNode := base
	badNode.NUMANode = "zero"
	if err := badNode.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad numa node: want ErrInvalid, got %v", err)
	}

	oddHuge := base
	oddHuge.MemoryMiB = 1025
	oddHuge.HugePages = true
	if err := oddHuge.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("odd memory with hugepages: want ErrInvalid, got %v", err)
	}
}
