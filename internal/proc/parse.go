package proc

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Tuklus-Labs/aitop/internal/types"
)

type Stat struct {
	PID       int32
	Comm      string
	State     byte
	PPID      int32
	Utime     uint64
	Stime     uint64
	StartTime uint64
	RSSPages  uint64
	// ArgStart and ArgEnd bound argv in the process's memory (fields 48, 49).
	// An exec replaces the address space, so they move even when the comm
	// stays. The kernel shows 0 to a reader that may not inspect the process.
	ArgStart uint64
	ArgEnd   uint64
}

type Sample struct {
	Utime, Stime uint64
}

func ParseStat(line string) (Stat, error) {
	line = strings.TrimSpace(line)
	lparen := strings.IndexByte(line, '(')
	rparen := strings.LastIndexByte(line, ')')
	if lparen < 0 || rparen < 0 || rparen <= lparen {
		return Stat{}, fmt.Errorf("stat-comm-parens: no comm: %q", line)
	}
	pid, err := strconv.ParseInt(strings.TrimSpace(line[:lparen]), 10, 32)
	if err != nil {
		return Stat{}, fmt.Errorf("stat pid: %w", err)
	}
	comm := line[lparen+1 : rparen]
	rest := strings.Fields(line[rparen+1:])
	// After comm: state ppid pgrp session tty tpgid flags minflt cminflt majflt cmajflt utime stime ... starttime vsize rss
	if len(rest) < 22 {
		return Stat{}, fmt.Errorf("stat-fields: want >=22 got %d", len(rest))
	}
	ppid, _ := strconv.ParseInt(rest[1], 10, 32)
	utime, _ := strconv.ParseUint(rest[11], 10, 64)
	stime, _ := strconv.ParseUint(rest[12], 10, 64)
	start, _ := strconv.ParseUint(rest[19], 10, 64)
	rss, _ := strconv.ParseUint(rest[21], 10, 64)
	var argStart, argEnd uint64
	if len(rest) > 46 {
		argStart, _ = strconv.ParseUint(rest[45], 10, 64)
		argEnd, _ = strconv.ParseUint(rest[46], 10, 64)
	}
	state := byte(0)
	if rest[0] != "" {
		state = rest[0][0]
	}
	return Stat{
		PID:       int32(pid),
		Comm:      comm,
		State:     state,
		PPID:      int32(ppid),
		Utime:     utime,
		Stime:     stime,
		StartTime: start,
		RSSPages:  rss,
		ArgStart:  argStart,
		ArgEnd:    argEnd,
	}, nil
}

func ParseStatm(line string) (uint64, error) {
	f := strings.Fields(line)
	if len(f) < 2 {
		return 0, fmt.Errorf("statm: want >=2 fields")
	}
	return strconv.ParseUint(f[1], 10, 64)
}

func ParseCmdline(raw []byte) []string {
	raw = bytes.TrimRight(raw, "\x00")
	if len(raw) == 0 {
		return nil
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		parts := bytes.Split(raw, []byte{0})
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if len(p) == 0 {
				continue
			}
			out = append(out, string(p))
		}
		return out
	}
	return []string{string(raw)}
}

// parseNativeCmdline consumes the NUL-separated argv buffer emitted by
// Darwin's KERN_PROCARGS2. Unlike the historical procfs helper, empty argv
// elements are meaningful here and are retained; one terminal NUL is framing,
// not an extra argument.
func parseNativeCmdline(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	parts := bytes.Split(raw, []byte{0})
	if len(parts) > 0 && len(parts[len(parts)-1]) == 0 {
		parts = parts[:len(parts)-1]
	}
	out := make([]string, len(parts))
	for i, part := range parts {
		out[i] = string(part)
	}
	return out
}

func HasTypeFlag(argv []string, kind string) bool {
	needle := "--type=" + kind
	for _, a := range argv {
		if strings.Contains(a, needle) {
			return true
		}
	}
	return false
}

func ArgvContains(argv []string, sub string) bool {
	for _, a := range argv {
		if strings.Contains(a, sub) {
			return true
		}
	}
	return false
}

func CPUPercent(prev, cur Sample, clkTck int64, wallSec float64) (float64, bool) {
	if clkTck <= 0 || wallSec < 0.05 {
		return 0, false
	}
	d := int64(cur.Utime+cur.Stime) - int64(prev.Utime+prev.Stime)
	if d < 0 {
		return 0, false // counter went backwards: pid reuse
	}
	return 100.0 * float64(d) / float64(clkTck) / wallSec, true
}

// Walk collects one process sample. Timer-based callers retain a Walker
// to cache Linux process details between samples.
func Walk(root string) ([]types.Process, error) { return NewWalker().Walk(root, time.Now()) }

// detailTTL is how old a process's cmdline, exe, cwd and cgroup may get
// before they are read again. One second is the cadence the session overlays
// refresh at. It is a time, not a count of walks: at --interval 1s every walk
// reads every detail, as it always did.
const detailTTL = time.Second

// detailSpread is how many slots of the TTL first reads are spread over, so
// that a box full of processes seen on the same walk is not refreshed on the
// same walk a second later.
const detailSpread = 10

type detailKey struct {
	pid   int32
	start uint64
}

// detail is what a process says about itself that seldom changes, and what
// stat said about the process when it was read.
type detail struct {
	comm     string
	argStart uint64
	argEnd   uint64
	cmdline  []string
	exe      string
	cwd      string
	cgroup   string
	readAt   time.Time
	walk     uint64 // last walk that saw the process
}

// Walker is Walk with a memory, for the 100ms path.
//
// stat is read on every walk: it is the CPU and RSS sample, and it names the
// process (pid, start time, comm). The details behind a candidate (cmdline,
// exe, cwd, cgroup) are four more reads per process and change rarely. A
// Walker reads them when it first sees a process, and again:
//   - at once when stat shows another program in the same pid: the comm
//     changed, or argv moved (an exec replaces the address space, so a
//     python3 that execs python3 is seen too, wherever the kernel lets us
//     see the addresses, which is every process of our own user);
//   - otherwise when they are detailTTL old.
//
// The root and the time are the caller's on each walk. A walk of a different
// root starts with nothing remembered. A Walker belongs to one goroutine. The
// cmdline slice in a returned Process is shared with later walks: read it,
// never write it. On Darwin, the default root uses a fresh native sample;
// other roots keep the Linux-shaped fixture parser.
type Walker struct {
	root        string
	page        int
	walks       uint64
	details     map[detailKey]detail
	detailReads uint64 // processes whose details were read from /proc, over all walks
}

func NewWalker() *Walker {
	return &Walker{page: os.Getpagesize(), details: map[detailKey]detail{}}
}

func (w *Walker) Walk(root string, now time.Time) ([]types.Process, error) {
	if root != w.root {
		w.root = root
		w.details = map[detailKey]detail{}
	}
	if nativeRoot(root) {
		return walkNative()
	}
	ents, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	w.walks++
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
		p, err := w.readOne(name, int32(pid), now)
		if err != nil {
			continue
		}
		out = append(out, p)
	}
	// A process not seen on this walk is gone; a reused pid has a new start time.
	for k, d := range w.details {
		if d.walk != w.walks {
			delete(w.details, k)
		}
	}
	return out, nil
}

// Candidate tiers. Full reads (cmdline, exe, cwd, cgroup) only for comms
// that can be an agent or a named sidecar; shells and helpers need cmdline
// alone. Everything else gets stat only: it still rolls CPU/RSS into an agent
// ancestor, but the 100ms path never opens its cmdline, exe, cwd, or cgroup.
// classify.TestEveryTableCommIsACandidate keeps these lists honest.
var fullComms = map[string]bool{
	"claude": true, "grok": true, "codex": true, "codex-code-mode": true,
	"ChatGPT": true, "electron": true, "node-MainThread": true, "node": true,
	"python": true, "python3": true, "Python": true, "hermes": true,
	"parlor-doorman": true, "parlor-impulse": true, "parlor_relayd": true, "charon": true,
	"ollama": true, "llama-server": true, "local-brain": true, "vllm": true,
	"llamafile": true, "llama-swap": true, "koboldcpp": true, "local-ai": true,
	"sglang": true, "trtllm-serve": true, "tritonserver": true, "ovms": true,
	"text-generation": true, // TGI launcher/router names truncated to a 15-byte comm.
}

var cmdlineComms = map[string]bool{
	"zsh": true, "bash": true, "sh": true, "systemd-inhibit": true,
	"forgejo": true, "forgejo-runner": true,
	"chrome_crashpad": true, "browser_crashpa": true,
}

// Candidate reports whether a comm gets anything beyond stat.
func Candidate(comm string) bool {
	if fullComms[comm] || cmdlineComms[comm] {
		return true
	}
	return fuzzyAgent(comm)
}

// versionComm matches a comm that is a bare version string. Claude Code's
// Remote Control daemon execs ~/.local/share/claude/versions/2.1.239
// directly, so the session's comm is "2.1.239" and only its exe says claude.
func versionComm(comm string) bool {
	dots := 0
	for i := 0; i < len(comm); i++ {
		switch {
		case comm[i] >= '0' && comm[i] <= '9':
		case comm[i] == '.':
			dots++
		default:
			return false
		}
	}
	return dots >= 1 && len(comm) >= 3
}

func fuzzyAgent(comm string) bool {
	if versionComm(comm) {
		return true
	}
	l := strings.ToLower(comm)
	for _, prefix := range []string{"conflux", "vllm", "text-generation-"} {
		if strings.HasPrefix(l, prefix) {
			return true
		}
	}
	if version, ok := strings.CutPrefix(l, "python"); ok && (version == "2" || version == "3" || versionComm(version)) {
		return true
	}
	for _, k := range []string{"claude", "grok", "codex", "hermes", "parlor", "forge", "chatgpt"} {
		if strings.Contains(l, k) {
			return true
		}
	}
	return false
}

func (w *Walker) readOne(name string, pid int32, now time.Time) (types.Process, error) {
	dir := filepath.Join(w.root, name)
	statb, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return types.Process{}, err
	}
	st, err := ParseStat(string(statb))
	if err != nil {
		return types.Process{}, err
	}
	// stat field 24 is resident pages, the same number statm reports; one
	// read per pid instead of two.
	p := types.Process{
		PID:       pid,
		PPID:      st.PPID,
		StartTime: st.StartTime,
		Comm:      st.Comm,
		RSS:       st.RSSPages * uint64(w.page),
		Utime:     st.Utime,
		Stime:     st.Stime,
		State:     st.State,
	}
	if !Candidate(st.Comm) {
		return p, nil
	}
	key := detailKey{pid: pid, start: st.StartTime}
	d, known := w.details[key]
	switch {
	case !known:
		d = readDetail(dir, st)
		w.detailReads++
		// Backdate by a pid-chosen share of the TTL: the first refreshes of
		// processes that all appeared on one walk land on different walks.
		d.readAt = now.Add(-detailTTL * time.Duration(uint32(pid)%detailSpread) / detailSpread)
	case d.comm != st.Comm || d.argStart != st.ArgStart || d.argEnd != st.ArgEnd || now.Sub(d.readAt) >= detailTTL:
		d = readDetail(dir, st)
		w.detailReads++
		d.readAt = now
	}
	d.walk = w.walks
	w.details[key] = d
	p.Cmdline, p.Exe, p.CWD, p.Cgroup = d.cmdline, d.exe, d.cwd, d.cgroup
	return p, nil
}

// readDetail reads what a candidate's tier allows: cmdline for all, and exe,
// cwd and cgroup for comms that can be an agent or a named sidecar.
func readDetail(dir string, st Stat) detail {
	comm := st.Comm
	d := detail{comm: comm, argStart: st.ArgStart, argEnd: st.ArgEnd}
	if raw, err := os.ReadFile(filepath.Join(dir, "cmdline")); err == nil {
		d.cmdline = ParseCmdline(raw)
	}
	if !fullComms[comm] && !fuzzyAgent(comm) {
		return d
	}
	d.exe, _ = os.Readlink(filepath.Join(dir, "exe"))
	d.cwd, _ = os.Readlink(filepath.Join(dir, "cwd"))
	if gb, err := os.ReadFile(filepath.Join(dir, "cgroup")); err == nil {
		d.cgroup = strings.TrimSpace(string(gb))
	}
	return d
}
