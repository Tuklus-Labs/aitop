package proc

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/Tuklus-Labs/aitop/internal/types"
)

// tickQuarter is what a walk was first budgeted: a quarter of the 100ms tick.
// It is reported beside every measurement and is not the verdict; see
// TestWalkCostStaysNearTheStatPass.
const tickQuarter = 25 * time.Millisecond

// walkCostCeiling is how much a steady walk may cost relative to the stat
// pass alone. Measured on 2026-12-04 over 12 rounds at load 78: steady 1.02 to
// 1.20, reading every detail on every walk 1.40 to 1.59.
const walkCostCeiling = 1.30

// processCPU is the CPU time this process has used on every thread, user plus
// system, from CLOCK_PROCESS_CPUTIME_ID. The walking thread alone is not the
// walk's whole cost: the garbage it makes is collected on other threads, about
// a tenth of the total when measured.
func processCPU(t *testing.T) time.Duration {
	t.Helper()
	const clockProcessCPUTimeID = 2
	var ts syscall.Timespec
	if _, _, errno := syscall.Syscall(syscall.SYS_CLOCK_GETTIME, clockProcessCPUTimeID, uintptr(unsafe.Pointer(&ts)), 0); errno != 0 {
		t.Fatalf("clock_gettime(CLOCK_PROCESS_CPUTIME_ID): %v", errno)
	}
	return time.Duration(ts.Nano())
}

// statPass is a walk with nothing in it but what no walk can skip: list the
// root, read and parse stat for every pid, build the Process. It is the yard
// stick the Walker is measured against.
func statPass(root string) int {
	ents, err := os.ReadDir(root)
	if err != nil {
		return 0
	}
	page := os.Getpagesize()
	var out []types.Process
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		pid, err := strconv.Atoi(name)
		if err != nil {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(filepath.Join(root, name), "stat"))
		if err != nil {
			continue
		}
		st, err := ParseStat(string(raw))
		if err != nil {
			continue
		}
		out = append(out, types.Process{PID: int32(pid), PPID: st.PPID, StartTime: st.StartTime, Comm: st.Comm,
			RSS: st.RSSPages * uint64(page), Utime: st.Utime, Stime: st.Stime, State: st.State})
	}
	return len(out)
}

// cost is what a kind of walk used, per walk, next to the stat pass run
// beside it.
type cost struct {
	walk, stat time.Duration // mean CPU per pass
	wall       time.Duration // mean wall time of the walk
	procs      int
	statProcs  int
}

func (c cost) ratio() float64 { return float64(c.walk) / float64(c.stat) }

// measure runs n stat passes and n walks in turn, so both meet the same box,
// and returns the mean of each. walk is given the pass number.
func measure(t *testing.T, root string, n int, walk func(i int) int) cost {
	t.Helper()
	var c cost
	for i := 1; i <= n; i++ {
		c0 := processCPU(t)
		c.statProcs = statPass(root)
		c1, t1 := processCPU(t), time.Now()
		c.procs = walk(i)
		c.walk += processCPU(t) - c1
		c.wall += time.Since(t1)
		c.stat += c1 - c0
	}
	c.walk /= time.Duration(n)
	c.stat /= time.Duration(n)
	c.wall /= time.Duration(n)
	return c
}

// The 100ms path must stay cheap. What it cannot avoid is one stat read per
// process: that is the CPU and RSS sample. The walk the tick runs, a Walker
// that already knows the box, may cost little more than that pass alone.
//
// The verdict is that ratio and not a number of milliseconds, because the
// milliseconds belong to the box. On 2026-12-04 the same steady walk cost
// 13 ms on a quiet box and 31 ms with every core busy, when the stat pass
// alone cost 29: a 25 ms ceiling was red whenever other work was running (4
// of 9 full-suite runs) whatever the walk did, and green for a walk that had
// grown by half. Both passes run side by side here, so load moves them
// together. The time a walk took is still reported against the quarter tick.
func TestWalkCostStaysNearTheStatPass(t *testing.T) {
	w := NewWalker()
	start := time.Now()
	procs, err := w.Walk("/proc", start)
	if err != nil {
		t.Fatal(err)
	}
	// A walk that saw nothing is cheap. This process and pid 1 must be in it,
	// or the number means nothing. Candidates are not required: a box with
	// none has a walk that is all stat pass, and that is a true reading.
	self, init1 := false, false
	for _, p := range procs {
		self = self || (p.PID == int32(os.Getpid()) && p.RSS > 0)
		init1 = init1 || p.PID == 1
	}
	if !self || !init1 {
		t.Fatalf("walk-cost-measures-a-real-walk violated: %d processes, self=%v pid1=%v", len(procs), self, init1)
	}
	c := measure(t, "/proc", 15, func(i int) int {
		// One tick later each time, so each walk refreshes its share of details.
		ps, err := w.Walk("/proc", start.Add(time.Duration(i)*100*time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		return len(ps)
	})
	// A clock that reads nothing would pass every walk, and a yard stick that
	// saw a different box would measure nothing. A walk is CPU-bound: its CPU
	// is a fair share of its wall time and never many times it.
	if c.stat <= 0 || c.walk < c.wall/20 || c.walk > 8*c.wall || c.statProcs*10 < c.procs*9 || c.procs*10 < c.statProcs*9 {
		t.Fatalf("walk-cost-instrument-is-sane violated: walk cpu %v wall %v over %d processes, stat pass cpu %v over %d", c.walk, c.wall, c.procs, c.stat, c.statProcs)
	}
	note := ""
	if c.stat > tickQuarter {
		note = "; the stat pass alone is over the quarter tick, so this box is over it with any walk"
	} else if c.walk > tickQuarter {
		note = "; OVER the quarter tick"
	}
	t.Logf("steady walk of %d processes (%d candidates held): cpu %v, wall %v, stat pass alone %v, ratio %.2f (ceiling %.2f), quarter tick %v%s",
		c.procs, len(w.details), c.walk, c.wall, c.stat, c.ratio(), walkCostCeiling, tickQuarter, note)
	if c.ratio() > walkCostCeiling {
		t.Fatalf("walk-cost-stays-near-the-stat-pass violated: a steady walk used %v of CPU, %.2f times the stat pass alone (%v), ceiling %.2f (%d processes, %d candidates held, wall %v)",
			c.walk, c.ratio(), c.stat, walkCostCeiling, c.procs, len(w.details), c.wall)
	}
}

// The gate above is only worth its green if it goes red on a walk that costs
// too much. Here the same measurement runs over a tree of 3,000 processes, a
// third of them full candidates as on the box the ceiling was measured on,
// twice: with a Walker that is new every time, so every walk reads every
// detail (the cost the Walker exists to remove), and with a steady one. The
// first must read over the ceiling and the second under it, on the same tree
// in the same run.
func TestWalkCostMeasurementTellsAnExpensiveWalkFromACheapOne(t *testing.T) {
	root := t.TempDir()
	const n = 3000
	for i := 0; i < n; i++ {
		comm := "kworker"
		if i%3 == 0 {
			comm = "node"
		}
		putProc(t, root, fakeProc{pid: 1000 + i, comm: comm, start: 7, cmdline: comm + "\x00server.js", cwd: "/srv", cgroup: "0::/user.slice"})
	}
	every := measure(t, root, 6, func(int) int {
		ps, _ := NewWalker().Walk(root, at(0))
		return len(ps)
	})
	w := NewWalker()
	if _, err := w.Walk(root, at(0)); err != nil {
		t.Fatal(err)
	}
	steady := measure(t, root, 6, func(i int) int {
		ps, _ := w.Walk(root, at(i*100))
		return len(ps)
	})
	if every.procs != n || steady.procs != n || every.statProcs != n {
		t.Fatalf("setup: walked %d and %d of %d, stat pass %d", every.procs, steady.procs, n, every.statProcs)
	}
	t.Logf("%d processes, a third full candidates: every detail every walk %.2f times the stat pass, steady %.2f, ceiling %.2f", n, every.ratio(), steady.ratio(), walkCostCeiling)
	if every.ratio() <= walkCostCeiling {
		t.Fatalf("walk-cost-measurement-sees-an-expensive-walk violated: reading every detail of %d processes measured %.2f times the stat pass, not over %.2f; the instrument cannot fail", n, every.ratio(), walkCostCeiling)
	}
	if steady.ratio() > walkCostCeiling {
		t.Fatalf("walk-cost-measurement-passes-a-cheap-walk violated: a steady Walker over the same tree measured %.2f times the stat pass, over %.2f", steady.ratio(), walkCostCeiling)
	}
}
