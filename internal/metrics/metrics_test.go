package metrics

import (
	"context"
	"testing"
	"time"
)

func TestParseCPUStat(t *testing.T) {
	// user nice system idle iowait irq softirq steal guest guest_nice
	total, idle, err := parseCPUStat("cpu  100 0 100 700 50 25 25 0 0 0")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if total != 1000 {
		t.Fatalf("total = %d, want 1000", total)
	}
	if idle != 750 {
		t.Fatalf("idle = %d, want 750", idle)
	}
	if _, _, err := parseCPUStat("cpu0 1 2 3"); err == nil {
		t.Fatal("a per-cpu line with too few columns must be rejected")
	}
}

func TestParseMeminfo(t *testing.T) {
	text := `MemTotal:       16384000 kB
MemFree:          1000000 kB
MemAvailable:     8192000 kB
Buffers:            100000 kB
Cached:            200000 kB
SwapTotal:        2048000 kB
SwapFree:         1024000 kB
`
	total, avail, swapTotal, swapFree, err := parseMeminfo(text)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if total != 16384000*1024 {
		t.Fatalf("total = %d", total)
	}
	if avail != 8192000*1024 {
		t.Fatalf("available = %d", avail)
	}
	if swapTotal != 2048000*1024 || swapFree != 1024000*1024 {
		t.Fatalf("swap = %d/%d", swapFree, swapTotal)
	}
}

func TestParseMeminfoWithoutAvailable(t *testing.T) {
	// Kernels before 3.14 have no MemAvailable.
	text := "MemTotal: 1000 kB\nMemFree: 200 kB\nBuffers: 100 kB\nCached: 300 kB\n"
	_, avail, _, _, err := parseMeminfo(text)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if avail != 600*1024 {
		t.Fatalf("available = %d, want the MemFree+Buffers+Cached estimate", avail)
	}
	if _, _, _, _, err := parseMeminfo("MemFree: 1 kB\n"); err == nil {
		t.Fatal("missing MemTotal must be an error")
	}
}

func TestParseDiskstats(t *testing.T) {
	text := `   8       0 sda 100 0 2000 0 50 0 1000 0 0 0 0
   8       1 sda1 100 0 2000 0 50 0 1000 0 0 0 0
 259       0 nvme0n1 10 0 800 0 5 0 400 0 0 0 0
`
	include := func(name string) bool { return name == "sda" || name == "nvme0n1" }
	read, written := parseDiskstats(text, include)

	if want := uint64((2000 + 800) * 512); read != want {
		t.Fatalf("read = %d, want %d", read, want)
	}
	if want := uint64((1000 + 400) * 512); written != want {
		t.Fatalf("written = %d, want %d", written, want)
	}
}

func TestParseNetDev(t *testing.T) {
	text := `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo:   10000      10    0    0    0     0          0         0    10000      10    0    0    0     0       0          0
  eth0:    5000      50    0    0    0     0          0         0     3000      30    0    0    0     0       0          0
`
	rx, tx := parseNetDev(text)
	if rx != 5000 || tx != 3000 {
		t.Fatalf("rx/tx = %d/%d, want 5000/3000 (loopback must be excluded)", rx, tx)
	}
}

type scriptedSource struct {
	reads []counters
	i     int
}

func (s *scriptedSource) Read() (counters, error) {
	if s.i >= len(s.reads) {
		return s.reads[len(s.reads)-1], nil
	}
	c := s.reads[s.i]
	s.i++
	return c, nil
}

func TestCollectorRates(t *testing.T) {
	src := &scriptedSource{reads: []counters{
		{cpuTotal: 1000, cpuIdle: 500, memTotal: 100, memAvail: 40, diskRead: 1000, netRx: 1000},
		{cpuTotal: 2000, cpuIdle: 900, memTotal: 100, memAvail: 30, diskRead: 3000, netRx: 5000},
	}}
	c := NewCollectorWithSource(nil, src)
	ctx := context.Background()

	first, err := c.Sample(ctx)
	if err != nil {
		t.Fatalf("first sample: %v", err)
	}
	if first.CPUPercent != 0 {
		t.Fatalf("the first sample has no previous counters, got cpu %v", first.CPUPercent)
	}

	// The byte rates divide by elapsed wall time, so the two reads must not land
	// in the same clock tick.
	time.Sleep(2 * time.Millisecond)

	second, err := c.Sample(ctx)
	if err != nil {
		t.Fatalf("second sample: %v", err)
	}
	// 1000 jiffies elapsed, 400 of them idle.
	if second.CPUPercent != 60 {
		t.Fatalf("cpu = %v, want 60", second.CPUPercent)
	}
	if second.MemUsed != 70 {
		t.Fatalf("mem used = %d, want 70", second.MemUsed)
	}
	if second.DiskReadBps <= 0 || second.NetRxBps <= 0 {
		t.Fatalf("rates were not derived: %+v", second)
	}
}

func TestCounterResetIsZeroNotNegative(t *testing.T) {
	src := &scriptedSource{reads: []counters{
		{cpuTotal: 5000, cpuIdle: 1000, diskRead: 9000},
		{cpuTotal: 10, cpuIdle: 5, diskRead: 10}, // rebooted
	}}
	c := NewCollectorWithSource(nil, src)
	ctx := context.Background()
	if _, err := c.Sample(ctx); err != nil {
		t.Fatalf("sample: %v", err)
	}
	s, err := c.Sample(ctx)
	if err != nil {
		t.Fatalf("sample: %v", err)
	}
	if s.CPUPercent != 0 || s.DiskReadBps != 0 {
		t.Fatalf("a counter reset must read as zero, got %+v", s)
	}
}

func TestHubFanout(t *testing.T) {
	h := NewHub()
	ch, cancel := h.Subscribe()
	defer cancel()

	if _, ok := h.Last(); ok {
		t.Fatal("an empty hub has no last sample")
	}

	want := Sample{Time: time.Now().UTC(), CPUPercent: 42}
	h.Publish(want)

	select {
	case got := <-ch:
		if got.CPUPercent != 42 {
			t.Fatalf("got %v", got.CPUPercent)
		}
	case <-time.After(time.Second):
		t.Fatal("published sample did not reach the subscriber")
	}
	if last, ok := h.Last(); !ok || last.CPUPercent != 42 {
		t.Fatalf("last sample not kept: %+v", last)
	}
}
