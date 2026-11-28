//go:build !linux

package metrics

import (
	"math"
	"math/rand"
	"time"
)

// syntheticSource produces a believable waveform so the dashboard can be built
// and demonstrated on a machine without /proc (a laptop, a CI runner). The
// numbers are meaningless and are never used where real telemetry exists.
type syntheticSource struct {
	start time.Time
	c     counters
}

func newSource() Source {
	s := &syntheticSource{start: time.Now()}
	s.c.memTotal = 16 << 30
	s.c.swapTotal = 2 << 30
	return s
}

func (s *syntheticSource) Read() (counters, error) {
	t := time.Since(s.start).Seconds()

	busy := 32 + 18*math.Sin(t/11) + 7*math.Sin(t/1.9) + rand.Float64()*4
	if busy < 1 {
		busy = 1
	}
	if busy > 99 {
		busy = 99
	}

	const jiffiesPerSecond = 1000
	total := uint64(jiffiesPerSecond)
	s.c.cpuTotal += total
	s.c.cpuIdle += total - uint64(float64(total)*busy/100)

	used := 0.45 + 0.18*math.Sin(t/23) + rand.Float64()*0.02
	s.c.memAvail = uint64(float64(s.c.memTotal) * (1 - used))
	s.c.swapFree = uint64(float64(s.c.swapTotal) * 0.85)

	s.c.diskRead += uint64(rand.Float64() * 40 * float64(1<<20))
	s.c.diskWrite += uint64(rand.Float64() * 25 * float64(1<<20))
	s.c.netRx += uint64(rand.Float64() * 90 * float64(1<<20))
	s.c.netTx += uint64(rand.Float64() * 45 * float64(1<<20))

	s.c.load1 = 1.2 + 0.8*math.Sin(t/17)
	s.c.uptime = t
	return s.c, nil
}
