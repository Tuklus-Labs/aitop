package proc

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Tuklus-Labs/aitop/internal/types"
)

// fakeProc is one process directory as a Walker reads it. argStart and argEnd
// are the argv addresses in stat; zero is what the kernel shows a reader that
// may not inspect the process.
type fakeProc struct {
	pid      int
	comm     string
	start    uint64
	utime    uint64
	argStart uint64
	argEnd   uint64
	cmdline  string
	cwd      string
	cgroup   string
}

func putProc(t *testing.T, root string, f fakeProc) {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(f.pid))
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	// After comm: state ppid, nine fields, utime stime, six fields, starttime
	// vsize rss (fields 22 to 24), 23 more, then arg_start arg_end (48, 49).
	stat := fmt.Sprintf("%d (%s) S 1 0 0 0 0 0 0 0 0 0 %d 0 0 0 20 0 1 0 %d 0 1%s %d %d 0 0 0\n",
		f.pid, f.comm, f.utime, f.start, strings.Repeat(" 0", 23), f.argStart, f.argEnd)
	mustWrite(t, filepath.Join(dir, "stat"), stat)
	mustWrite(t, filepath.Join(dir, "cmdline"), f.cmdline)
	mustWrite(t, filepath.Join(dir, "cgroup"), f.cgroup+"\n")
	link := filepath.Join(dir, "cwd")
	os.Remove(link)
	if f.cwd != "" {
		if err := os.Symlink(f.cwd, link); err != nil {
			t.Fatal(err)
		}
	}
}

// tick0 is when a test's first walk happens; at(ms) is that many ms later.
var tick0 = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

func at(ms int) time.Time { return tick0.Add(time.Duration(ms) * time.Millisecond) }

func walkOne(t *testing.T, w *Walker, root string, now time.Time, pid int32) types.Process {
	t.Helper()
	procs, err := w.Walk(root, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range procs {
		if p.PID == pid {
			return p
		}
	}
	t.Fatalf("setup: pid %d not in walk of %d processes", pid, len(procs))
	return types.Process{}
}

func argv0(p types.Process) string {
	if len(p.Cmdline) == 0 {
		return ""
	}
	return p.Cmdline[0]
}

func lastArg(p types.Process) string {
	if len(p.Cmdline) == 0 {
		return ""
	}
	return p.Cmdline[len(p.Cmdline)-1]
}

var backendExecutableNames = []string{
	"conflux", "conflux-router", "conflux-model-server",
	"vllm", "vllm-worker", "sglang",
	"text-generation-launcher", "text-generation-router",
	"llamafile", "llama-swap", "koboldcpp", "local-ai",
	"trtllm-serve", "tritonserver", "ovms",
}

func TestWalkReadsLocalBackendDetails(t *testing.T) {
	for _, name := range backendExecutableNames {
		comms := []string{name}
		for _, limit := range []int{15, 16} {
			if len(name) > limit {
				// Short comms must still allow the full executable argv to be read.
				comms = append(comms, name[:limit])
			}
		}
		for _, comm := range comms {
			t.Run(name+"/"+comm, func(t *testing.T) {
				root := t.TempDir()
				exe := "/opt/backend/bin/" + name
				argv := []string{exe, "--model", "/models/example.gguf", "--port", "18081"}
				const cwd = "/srv/inference"
				const cgroup = "0::/user.slice/example-backend.service"
				putProc(t, root, fakeProc{pid: 20, comm: comm, start: 100, cmdline: strings.Join(argv, "\x00"), cwd: cwd, cgroup: cgroup})
				if err := os.Symlink(exe, filepath.Join(root, "20", "exe")); err != nil {
					t.Fatal(err)
				}
				p := walkOne(t, NewWalker(), root, at(0), 20)
				if !reflect.DeepEqual(p.Cmdline, argv) || p.Exe != exe || p.CWD != cwd || p.Cgroup != cgroup {
					t.Fatalf("backend-process-details-are-collected violated: comm=%q argv=%q exe=%q cwd=%q cgroup=%q", p.Comm, p.Cmdline, p.Exe, p.CWD, p.Cgroup)
				}
			})
		}
	}
}

func TestParseStatReadsArgvAddresses(t *testing.T) {
	root := t.TempDir()
	putProc(t, root, fakeProc{pid: 9, comm: "python3", start: 4, argStart: 140737105839494, argEnd: 140737105839508})
	b, err := os.ReadFile(filepath.Join(root, "9", "stat"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := ParseStat(string(b))
	if err != nil {
		t.Fatal(err)
	}
	if st.ArgStart != 140737105839494 || st.ArgEnd != 140737105839508 || st.StartTime != 4 {
		t.Fatalf("stat-argv-addresses-are-fields-48-49 violated: start=%d end=%d starttime=%d", st.ArgStart, st.ArgEnd, st.StartTime)
	}
	// A kernel line that stops at rss has no such fields: unknown, not an error.
	short, err := ParseStat("1 (init) S 0 0 0 0 0 0 0 0 0 0 0 0 0 0 20 0 1 0 1 0 1\n")
	if err != nil || short.ArgStart != 0 || short.ArgEnd != 0 {
		t.Fatalf("stat-short-line-has-no-argv-addresses violated: %+v err=%v", short, err)
	}
}

// stat is the CPU sample. It is read on every walk, for a candidate and for a
// process that is nothing but a stat line, and a non-candidate is never held.
func TestWalkerReadsStatOnEveryWalk(t *testing.T) {
	root := t.TempDir()
	agent := fakeProc{pid: 20, comm: "claude", start: 100, utime: 5, cmdline: "claude"}
	kernel := fakeProc{pid: 7, comm: "kworker", start: 1, utime: 3, cmdline: "kworker"}
	putProc(t, root, agent)
	putProc(t, root, kernel)
	w := NewWalker()
	for step := uint64(1); step <= 4; step++ {
		agent.utime, kernel.utime = 5+step, 3+step
		putProc(t, root, agent)
		putProc(t, root, kernel)
		now := at(int(step) * 100)
		if got := walkOne(t, w, root, now, 20).Utime; got != 5+step {
			t.Fatalf("walker-stat-is-fresh-every-walk violated: candidate utime %d on walk %d, want %d", got, step, 5+step)
		}
		k := walkOne(t, w, root, now, 7)
		if k.Utime != 3+step {
			t.Fatalf("walker-stat-is-fresh-every-walk violated: non-candidate utime %d, want %d", k.Utime, 3+step)
		}
		if len(k.Cmdline) != 0 {
			t.Fatalf("walk-reads-cmdline-for-candidates-only violated: %v", k.Cmdline)
		}
	}
	if len(w.details) != 1 {
		t.Fatalf("walker-holds-details-for-candidates-only violated: %d entries, want 1", len(w.details))
	}
}

// A candidate's details are read when it is first seen and again when they
// are one second old. A change made just after the first read is invisible
// for nine ticks of 100 ms and shows on the tenth: at most a second stale,
// and not read again in between. The times are written out, not taken from
// the constant, so a longer TTL fails here.
func TestWalkerRereadsDetailsWhenTheyAreASecondOld(t *testing.T) {
	root := t.TempDir()
	f := fakeProc{pid: 20, comm: "claude", start: 100, cmdline: "claude\x00--old", cwd: "/old", cgroup: "0::/old.scope"}
	putProc(t, root, f)
	w := NewWalker()
	p := walkOne(t, w, root, at(0), 20)
	if lastArg(p) != "--old" || p.CWD != "/old" || p.Cgroup != "0::/old.scope" {
		t.Fatalf("walker-first-sight-reads-every-detail violated: %+v", p)
	}
	f.cmdline, f.cwd, f.cgroup = "claude\x00--new", "/new", "0::/new.scope"
	putProc(t, root, f)
	for ms := 100; ms <= 900; ms += 100 {
		p = walkOne(t, w, root, at(ms), 20)
		if lastArg(p) != "--old" || p.CWD != "/old" || p.Cgroup != "0::/old.scope" {
			t.Fatalf("walker-details-held-until-a-second-old violated: at +%dms read %v %q %q from /proc again", ms, p.Cmdline, p.CWD, p.Cgroup)
		}
	}
	if w.detailReads != 1 {
		t.Fatalf("walker-details-held-until-a-second-old violated: %d detail reads in the first 900 ms, want 1", w.detailReads)
	}
	p = walkOne(t, w, root, at(1000), 20)
	if lastArg(p) != "--new" || p.CWD != "/new" || p.Cgroup != "0::/new.scope" {
		t.Fatalf("walker-details-at-most-a-second-stale violated: at +1000ms still %v %q %q", p.Cmdline, p.CWD, p.Cgroup)
	}
}

// The bound is a second of time, whatever the tick. At --interval 250ms a
// change shows within a second; at --interval 1s every walk reads every
// detail, as every walk did before there was a Walker.
func TestWalkerStalenessIsBoundedByTimeNotByWalks(t *testing.T) {
	for _, stepMS := range []int{250, 1000, 2000} {
		root := t.TempDir()
		f := fakeProc{pid: 20, comm: "claude", start: 100, cmdline: "claude\x00--old"}
		putProc(t, root, f)
		w := NewWalker()
		walkOne(t, w, root, at(0), 20)
		f.cmdline = "claude\x00--new"
		putProc(t, root, f)
		var p types.Process
		for ms := stepMS; ms <= 1000 || ms == stepMS; ms += stepMS {
			p = walkOne(t, w, root, at(ms), 20)
		}
		if lastArg(p) != "--new" {
			t.Fatalf("walker-staleness-is-a-second-at-any-interval violated: interval %dms, last walk within a second (or the first walk after it) still has %v", stepMS, p.Cmdline)
		}
	}
}

// Thirty candidates on consecutive pids, all first seen on one walk. Their
// refreshes do not fall on one walk a second later: every 100 ms walk
// refreshes exactly three, for as long as the processes live.
func TestWalkerSpreadsRefreshesAcrossWalks(t *testing.T) {
	root := t.TempDir()
	const n = 30
	for i := 0; i < n; i++ {
		putProc(t, root, fakeProc{pid: 100 + i, comm: "node", start: 50, cmdline: "node"})
	}
	w := NewWalker()
	if _, err := w.Walk(root, at(0)); err != nil {
		t.Fatal(err)
	}
	if w.detailReads != n {
		t.Fatalf("walker-first-sight-reads-every-detail violated: %d reads for %d new processes", w.detailReads, n)
	}
	for walk := 1; walk <= 25; walk++ {
		before := w.detailReads
		if _, err := w.Walk(root, at(walk*100)); err != nil {
			t.Fatal(err)
		}
		if got := w.detailReads - before; got != 3 {
			t.Fatalf("walker-refreshes-are-spread-across-walks violated: the walk at +%dms refreshed %d of %d, want 3", walk*100, got, n)
		}
	}
}

// An exec keeps the pid and the start time and changes what the process is.
// When the comm changes, stat says so and the details are read on that walk.
func TestWalkerRereadsAtOnceWhenTheCommChanges(t *testing.T) {
	root := t.TempDir()
	f := fakeProc{pid: 20, comm: "zsh", start: 100, cmdline: "zsh\x00-c\x00claude", cwd: "/home/x"}
	putProc(t, root, f)
	w := NewWalker()
	if p := walkOne(t, w, root, at(0), 20); argv0(p) != "zsh" || p.CWD != "" {
		t.Fatalf("setup: zsh is a cmdline-only candidate, got %v cwd=%q", p.Cmdline, p.CWD)
	}
	f.comm, f.cmdline = "claude", "claude\x00--resume"
	putProc(t, root, f)
	p := walkOne(t, w, root, at(100), 20)
	if argv0(p) != "claude" || p.CWD != "/home/x" {
		t.Fatalf("walker-exec-rereads-details-at-once violated: at +100ms cmdline %v cwd=%q", p.Cmdline, p.CWD)
	}
}

// An exec that keeps the comm: python3 becomes another python3, or a child is
// caught after fork still wearing its parent's argv and then execs. The
// address space is new, so argv has moved, and the details are read on that
// walk. Held for a second, the child would be a second row of its parent.
func TestWalkerRereadsAtOnceWhenArgvMoves(t *testing.T) {
	root := t.TempDir()
	f := fakeProc{pid: 20, comm: "python3", start: 100, argStart: 7000, argEnd: 7030, cmdline: "python3\x00-m\x00hermes_cli\x00chat", cwd: "/agent"}
	putProc(t, root, f)
	w := NewWalker()
	if p := walkOne(t, w, root, at(0), 20); lastArg(p) != "chat" {
		t.Fatalf("setup: %v", p.Cmdline)
	}
	f.argStart, f.argEnd, f.cmdline, f.cwd = 9000, 9018, "python3\x00tool.py", "/tool"
	putProc(t, root, f)
	p := walkOne(t, w, root, at(100), 20)
	if lastArg(p) != "tool.py" || p.CWD != "/tool" {
		t.Fatalf("walker-same-comm-exec-rereads-details-at-once violated: at +100ms cmdline %v cwd=%q", p.Cmdline, p.CWD)
	}
	// Only the end moved: a longer argv in the same place is still a change.
	f.argEnd, f.cmdline = 9040, "python3\x00tool.py\x00--verbose"
	putProc(t, root, f)
	if p = walkOne(t, w, root, at(200), 20); lastArg(p) != "--verbose" {
		t.Fatalf("walker-same-comm-exec-rereads-details-at-once violated: argv end moved, cmdline still %v", p.Cmdline)
	}
	// Only the start moved.
	f.argStart, f.cmdline = 9004, "python3\x00other.py"
	putProc(t, root, f)
	if p = walkOne(t, w, root, at(300), 20); lastArg(p) != "other.py" {
		t.Fatalf("walker-same-comm-exec-rereads-details-at-once violated: argv start moved, cmdline still %v", p.Cmdline)
	}
	// Nothing moved: the walk at +400ms reads no details.
	walkOne(t, w, root, at(400), 20)
	if w.detailReads != 4 {
		t.Fatalf("walker-unmoved-argv-is-not-reread violated: %d detail reads for 5 walks with 3 changes, want 4", w.detailReads)
	}
}

// Where the kernel hides the addresses (another user's process) both reads
// are zero and a same-comm exec cannot be seen in stat. It is not missed for
// good: the details are a second old at most.
func TestWalkerHiddenArgvFallsBackToTheSecond(t *testing.T) {
	root := t.TempDir()
	f := fakeProc{pid: 20, comm: "python3", start: 100, cmdline: "python3\x00a.py"}
	putProc(t, root, f)
	w := NewWalker()
	walkOne(t, w, root, at(0), 20)
	f.cmdline = "python3\x00b.py"
	putProc(t, root, f)
	if p := walkOne(t, w, root, at(100), 20); lastArg(p) != "a.py" {
		t.Fatalf("setup: with hidden addresses nothing in stat changed, yet cmdline is %v", p.Cmdline)
	}
	if p := walkOne(t, w, root, at(1000), 20); lastArg(p) != "b.py" {
		t.Fatalf("walker-hidden-argv-is-at-most-a-second-stale violated: at +1000ms cmdline %v", p.Cmdline)
	}
}

// A pid that comes back with another start time is another process. It gets
// its own details on the walk it appears, and the old ones are dropped.
func TestWalkerTreatsAReusedPIDAsANewProcess(t *testing.T) {
	root := t.TempDir()
	putProc(t, root, fakeProc{pid: 20, comm: "claude", start: 100, cmdline: "claude\x00--first", cwd: "/first"})
	w := NewWalker()
	walkOne(t, w, root, at(0), 20)
	putProc(t, root, fakeProc{pid: 20, comm: "claude", start: 900, cmdline: "claude\x00--second", cwd: "/second"})
	p := walkOne(t, w, root, at(100), 20)
	if lastArg(p) != "--second" || p.CWD != "/second" {
		t.Fatalf("walker-reused-pid-is-a-new-process violated: %v cwd=%q", p.Cmdline, p.CWD)
	}
	if len(w.details) != 1 {
		t.Fatalf("walker-forgets-the-process-a-pid-used-to-be violated: %d entries held, want 1", len(w.details))
	}
}

func TestWalkerForgetsProcessesThatExit(t *testing.T) {
	root := t.TempDir()
	putProc(t, root, fakeProc{pid: 30, comm: "claude", start: 1, cmdline: "claude"})
	putProc(t, root, fakeProc{pid: 31, comm: "codex", start: 1, cmdline: "codex"})
	w := NewWalker()
	if _, err := w.Walk(root, at(0)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "31")); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Walk(root, at(100)); err != nil {
		t.Fatal(err)
	}
	if _, held := w.details[detailKey{pid: 31, start: 1}]; held || len(w.details) != 1 {
		t.Fatalf("walker-forgets-exited-processes violated: %d entries held, pid 31 held=%v", len(w.details), held)
	}
}

// The root is the caller's on every walk. Another root is another machine's
// worth of processes: nothing remembered from the first may answer for it.
func TestWalkerRemembersNothingAcrossRoots(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	putProc(t, a, fakeProc{pid: 20, comm: "claude", start: 1, cmdline: "claude\x00--a", cwd: "/a"})
	putProc(t, b, fakeProc{pid: 20, comm: "claude", start: 1, cmdline: "claude\x00--b", cwd: "/b"})
	w := NewWalker()
	walkOne(t, w, a, at(0), 20)
	p := walkOne(t, w, b, at(100), 20)
	if lastArg(p) != "--b" || p.CWD != "/b" {
		t.Fatalf("walker-remembers-nothing-across-roots violated: root b answered with %v cwd=%q", p.Cmdline, p.CWD)
	}
	if _, err := w.Walk(filepath.Join(a, "missing"), at(200)); err == nil {
		t.Fatalf("walker-missing-root-is-an-error violated: nil error")
	}
}
