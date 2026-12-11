package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Tuklus-Labs/aitop/internal/callrate"
	"github.com/Tuklus-Labs/aitop/internal/join"
	"github.com/Tuklus-Labs/aitop/internal/proc"
	"github.com/Tuklus-Labs/aitop/internal/types"
)

const tailBytes = 256 * 1024
const headBytes = 8192

// maxHeadBytes caps how far the head read extends to finish the first record.
const maxHeadBytes = 256 * 1024

// rateState is what one rollout has shown of its recent model calls. A rollout
// has no record of a request leaving, so the start of a call is the last
// record after which Codex sends one: the turn opening (task_started, then
// turn_context) or the token_count that closes the previous call's step, tool
// output included. The end is the call's own token_usage_record. A usage
// record with no such marker before it has no known start and is not a call.
type rateState struct {
	offset  int64     // bytes of the rollout already read for calls
	pending time.Time // when the next request left; zero = not known
	calls   []callrate.Call
}

// Collector keeps rate state between refreshes. The rollout tail is re-read
// every tick, but a call is counted once, when its bytes first appear.
type Collector struct {
	mu    sync.Mutex
	rates map[string]rateState
}

func New() *Collector { return &Collector{rates: map[string]rateState{}} }

var shared = New()

func Collect(home string, fds map[int32][]string) ([]types.Overlay, error) {
	return shared.Collect(home, fds)
}

// Collect holds the lock for the whole refresh. A tail is read and noted as one
// step, so an older read is never noted after a newer one and mistaken for a
// file that shrank.
//
// A rollout makes one row, and a process reads the newest rollout it holds
// that no other row has taken. The process holding the fewest chooses first:
// a CLI holding one thread keeps it, and an app holding that thread among
// dozens falls to its next newest. Ties go to the lower pid. The order of fds
// (a map) never decides which process gets a row.
func (c *Collector) Collect(home string, fds map[int32][]string) ([]types.Overlay, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	type holder struct {
		pid      int32
		rollouts []string
	}
	var holders []holder
	held := map[string]bool{}
	for pid, paths := range fds {
		rollouts := rolloutsNewestFirst(paths)
		if len(rollouts) == 0 {
			continue
		}
		for _, r := range rollouts {
			held[r] = true
		}
		holders = append(holders, holder{pid: pid, rollouts: rollouts})
	}
	sort.Slice(holders, func(i, j int) bool {
		if len(holders[i].rollouts) != len(holders[j].rollouts) {
			return len(holders[i].rollouts) < len(holders[j].rollouts)
		}
		return holders[i].pid < holders[j].pid
	})
	var out []types.Overlay
	taken := map[string]bool{}
	for _, h := range holders {
		for _, rollout := range h.rollouts {
			if taken[rollout] {
				continue
			}
			ov, head, tail, tailOff, err := parseRollout(rollout)
			if err != nil {
				// Unreadable: an older rollout that reads is still a row.
				continue
			}
			taken[rollout] = true
			ov.PID = h.pid
			ov.TokPerSec = c.noteRead(rollout, head, tail, tailOff)
			if home != "" && !strings.HasPrefix(rollout, home) {
				// still accept; live fds point at ~/.codex
			}
			out = append(out, ov)
			break
		}
	}
	c.sweep(held)
	return out, nil
}

// rolloutsNewestFirst lists the rollouts among a process's open files, the
// one written last first. One process can hold many (the desktop app keeps
// one per thread) and the row is the process, so it reads
// the thread being written. The first fd is whichever thread opened first,
// often one idle for hours. Equal times fall to the later name, which for
// rollout files is the later session. A path that cannot be stat'ed is left
// out: that is a file renamed or removed since the fds were listed.
func rolloutsNewestFirst(paths []string) []string {
	type cand struct {
		path string
		at   time.Time
	}
	var cands []cand
	for _, p := range paths {
		if !strings.Contains(p, "rollout-") || !strings.HasSuffix(p, ".jsonl") {
			continue
		}
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		cands = append(cands, cand{path: p, at: st.ModTime()})
	}
	sort.Slice(cands, func(i, j int) bool {
		if !cands[i].at.Equal(cands[j].at) {
			return cands[i].at.After(cands[j].at)
		}
		return cands[i].path > cands[j].path
	})
	out := make([]string, 0, len(cands))
	for i, c := range cands {
		if i > 0 && c.path == cands[i-1].path {
			continue // the same file open on two fds
		}
		out = append(out, c.path)
	}
	return out
}

// sweep drops rate state for rollouts no live process holds. State outlives
// the row moving to another thread of the same process: when it moves back,
// the calls already counted are still there. Caller holds c.mu.
func (c *Collector) sweep(held map[string]bool) {
	for p := range c.rates {
		if !held[p] {
			delete(c.rates, p)
		}
	}
}

// noteRead counts unseen calls in both bounded windows. Adjacent windows are
// joined so a record split by the head boundary stays whole. Caller holds c.mu.
func (c *Collector) noteRead(path string, head, tail []byte, tailOff int64) *float64 {
	st := c.rates[path]
	end := tailOff + int64(len(tail))
	if st.offset > end {
		st = rateState{} // the file shrank: a different rollout under this name
	}
	if tailOff == int64(len(head)) {
		st.note(append(head, tail...), 0)
	} else {
		st.note(head, 0)
		st.note(tail, tailOff)
	}
	c.rates[path] = st
	return callrate.Pooled(st.calls)
}

func (st *rateState) note(data []byte, off int64) {
	if st.offset >= off+int64(len(data)) {
		return
	}
	from := st.offset
	if from < off {
		// First sight, or more was appended than one tail holds. Records were
		// skipped, so a marker from before the gap cannot start a call after it.
		// A window that opens mid-record needs no special case: the fragment
		// cannot decode as a record, and scanCalls drops what it cannot decode.
		st.pending = time.Time{}
		from = off
	}
	fresh := data[from-off:]
	// Only complete lines count; a torn final line waits for the next tick.
	if last := bytes.LastIndexByte(fresh, '\n'); last >= 0 {
		scanCalls(fresh[:last+1], st)
		st.offset = from + int64(last+1)
	} else {
		st.offset = from
	}
}

func scanCalls(data []byte, st *rateState) {
	for len(data) > 0 {
		var line []byte
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i], data[i+1:]
		} else {
			line, data = data, nil
		}
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var rec struct {
			Timestamp string `json:"timestamp"`
			Type      string `json:"type"`
			Payload   struct {
				Type  string `json:"type"`
				Usage *struct {
					Output *int64 `json:"output_tokens"`
				} `json:"usage"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &rec) != nil {
			// A record that cannot be read hides what it was. If it was this
			// call's usage record, the marker before it belongs to a call that
			// is now lost, and must not start the next one.
			st.pending = time.Time{}
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, rec.Timestamp)
		if err != nil {
			if rec.Type == "token_usage_record" {
				st.pending = time.Time{}
			}
			continue
		}
		switch {
		case rec.Type == "turn_context",
			rec.Type == "event_msg" && (rec.Payload.Type == "task_started" || rec.Payload.Type == "token_count"):
			st.pending = at
		case rec.Type == "token_usage_record":
			start := st.pending
			st.pending = time.Time{}
			if start.IsZero() || rec.Payload.Usage == nil || rec.Payload.Usage.Output == nil {
				continue
			}
			st.calls = callrate.Push(st.calls, callrate.Call{Start: start, End: at, Output: *rec.Payload.Usage.Output})
		}
	}
}

func ParseRollout(path string) (types.Overlay, error) {
	ov, _, _, _, err := parseRollout(path)
	return ov, err
}

// parseRollout also returns the head, tail, and the tail's file offset.
func parseRollout(path string) (types.Overlay, []byte, []byte, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return types.Overlay{}, nil, nil, 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return types.Overlay{}, nil, nil, 0, err
	}
	headN := int64(headBytes)
	if st.Size() < headN {
		headN = st.Size()
	}
	head := make([]byte, headN)
	if _, err := io.ReadFull(f, head); err != nil && err != io.ErrUnexpectedEOF {
		return types.Overlay{}, nil, nil, 0, err
	}
	// The first record names the session and where it runs, and it carries the
	// base instructions: about 28 KiB from codex-cli 0.174, well past headBytes.
	// A head that stops inside it yields no session and no project, so read on
	// to the end of that record.
	for bytes.IndexByte(head, '\n') < 0 && int64(len(head)) < st.Size() && len(head) < maxHeadBytes {
		more := make([]byte, min(len(head), maxHeadBytes-len(head)))
		n, err := io.ReadFull(f, more)
		head = append(head, more[:n]...)
		if i := bytes.IndexByte(head, '\n'); i >= 0 {
			head = head[:i+1]
		}
		if err != nil {
			break
		}
	}
	headN = int64(len(head))
	var tail []byte
	off := headN
	if st.Size() > headN {
		off = st.Size() - tailBytes
		if off < headN {
			off = headN
		}
		if _, err := f.Seek(off, io.SeekStart); err == nil {
			tail, _ = io.ReadAll(f)
		}
	}
	ov := types.Overlay{Runtime: types.RuntimeCodex, SessionPath: path, UpdatedAt: st.ModTime()}
	scanJSONL(head, &ov)
	if len(tail) > 0 {
		scanJSONL(tail, &ov)
	}
	return ov, head, tail, off, nil
}

func scanJSONL(chunk []byte, ov *types.Overlay) {
	sc := bufio.NewScanner(bytes.NewReader(chunk))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var rec struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(line, &rec) != nil {
			continue
		}
		switch rec.Type {
		case "session_meta":
			var p struct {
				SessionID string `json:"session_id"`
				CWD       string `json:"cwd"`
			}
			if json.Unmarshal(rec.Payload, &p) == nil {
				if p.SessionID != "" {
					ov.SessionID = p.SessionID
				}
				if p.CWD != "" {
					ov.OverlayCWD = p.CWD
					ov.Project = join.ProjectName(p.CWD)
				}
			}
		case "turn_context":
			var p struct {
				Model string `json:"model"`
				CWD   string `json:"cwd"`
			}
			if json.Unmarshal(rec.Payload, &p) == nil {
				if p.Model != "" {
					ov.Model = p.Model
					ov.ProvenName = seatName(p.Model)
				}
				if p.CWD != "" && ov.Project == "" {
					ov.OverlayCWD = p.CWD
					ov.Project = join.ProjectName(p.CWD)
				}
			}
		case "token_usage_record":
			// Every call names the model that served it. In a long thread the
			// last turn_context can sit megabytes behind the tail; the calls
			// do not. A record without the field leaves a known model alone.
			var p struct {
				Model string `json:"model"`
			}
			if json.Unmarshal(rec.Payload, &p) == nil && p.Model != "" {
				ov.Model = p.Model
				ov.ProvenName = seatName(p.Model)
			}
		case "event_msg":
			var p struct {
				Type string `json:"type"`
				Info struct {
					Last struct {
						Total int64 `json:"total_tokens"`
					} `json:"last_token_usage"`
					Total struct {
						Input      int64 `json:"input_tokens"`
						Cached     int64 `json:"cached_input_tokens"`
						CacheWrite int64 `json:"cache_write_input_tokens"`
						Output     int64 `json:"output_tokens"`
						Total      int64 `json:"total_tokens"`
					} `json:"total_token_usage"`
					Window int64 `json:"model_context_window"`
				} `json:"info"`
			}
			if json.Unmarshal(rec.Payload, &p) == nil && p.Type == "token_count" {
				if p.Info.Last.Total != 0 {
					v := p.Info.Last.Total
					ov.TokensUsed = &v
				}
				if p.Info.Window != 0 {
					w := p.Info.Window
					ov.ContextWindow = &w
				}
				if tt := p.Info.Total; tt.Total != 0 {
					// input_tokens is the whole prompt; cached is the subset
					// served from cache. Bill the difference as fresh input.
					ov.Usage = types.Usage{
						Input:      tt.Input - tt.Cached,
						CacheRead:  tt.Cached,
						CacheWrite: tt.CacheWrite,
						Output:     tt.Output,
						Known:      true,
					}
				}
			}
		}
	}
}

func seatName(model string) string {
	switch model {
	case "gpt-5.6-sol":
		return "Sol"
	case "gpt-5.6-luna":
		return "Luna"
	case "gpt-5.6-terra":
		return "Terra"
	default:
		return ""
	}
}

func LiveFDs(procRoot string) map[int32][]string {
	if runtime.GOOS == "darwin" && (procRoot == "" || procRoot == "/proc") {
		return liveFDsDarwin(procRoot)
	}
	return liveFDsProc(procRoot)
}

func liveFDsProc(procRoot string) map[int32][]string {
	if procRoot == "" {
		procRoot = "/proc"
	}
	ents, err := os.ReadDir(procRoot)
	if err != nil {
		return nil
	}
	out := map[int32][]string{}
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		pid, err := parsePID(e.Name())
		if err != nil {
			continue
		}
		comm, _ := os.ReadFile(filepath.Join(procRoot, e.Name(), "comm"))
		c := strings.TrimSpace(string(comm))
		if c != "codex" && c != "ChatGPT" {
			continue
		}
		fdDir := filepath.Join(procRoot, e.Name(), "fd")
		fds, err := os.ReadDir(fdDir)
		if err != nil {
			continue
		}
		var paths []string
		for _, fd := range fds {
			t, err := os.Readlink(filepath.Join(fdDir, fd.Name()))
			if err != nil {
				continue
			}
			if strings.Contains(t, "rollout-") || strings.Contains(t, "thread-writer-locks") {
				paths = append(paths, t)
			}
		}
		if len(paths) > 0 {
			out[pid] = paths
		}
	}
	return out
}

const lsofTimeout = 750 * time.Millisecond

// liveFDsDarwin uses one bounded lsof call over the native process list. macOS
// has no /proc/<pid>/fd tree; keeping this off the 100ms process tick and
// bounding the command means a permissions prompt or a wedged lsof cannot
// stall the rest of the snapshot engine.
func liveFDsDarwin(procRoot string) map[int32][]string {
	if procRoot == "" {
		procRoot = "/proc"
	}
	procs, err := proc.Walk(procRoot)
	if err != nil {
		return nil
	}
	var pids []string
	for _, p := range procs {
		if isCodexProcess(p.Comm) {
			pids = append(pids, strconv.FormatInt(int64(p.PID), 10))
		}
	}
	if len(pids) == 0 {
		return map[int32][]string{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), lsofTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "lsof", "-nP", "-a", "-p", strings.Join(pids, ","), "-Fpn")
	raw, err := cmd.CombinedOutput()
	if err != nil && len(raw) == 0 {
		return nil
	}
	return parseLsofFDs(raw)
}

func isCodexProcess(comm string) bool {
	return strings.EqualFold(strings.TrimSpace(comm), "codex") || comm == "ChatGPT"
}

// parseLsofFDs consumes lsof's machine-readable -Fpn stream. Only rollout
// and writer-lock paths are retained; all other descriptors are irrelevant to
// session identity and would make the overlay noisy.
func parseLsofFDs(raw []byte) map[int32][]string {
	out := map[int32][]string{}
	var pid int32
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := sc.Text()
		if len(line) < 2 {
			continue
		}
		switch line[0] {
		case 'p':
			n, err := strconv.ParseInt(line[1:], 10, 32)
			if err != nil || n <= 0 {
				pid = 0
				continue
			}
			pid = int32(n)
		case 'n':
			if pid == 0 {
				continue
			}
			name := strings.TrimSuffix(line[1:], " (deleted)")
			if !strings.Contains(name, "rollout-") && !strings.Contains(name, "thread-writer-locks") {
				continue
			}
			seen := false
			for _, prior := range out[pid] {
				if prior == name {
					seen = true
					break
				}
			}
			if !seen {
				out[pid] = append(out[pid], name)
			}
		}
	}
	return out
}

func parsePID(name string) (int32, error) {
	n := 0
	for i := 0; i < len(name); i++ {
		if name[i] < '0' || name[i] > '9' {
			return 0, os.ErrInvalid
		}
		n = n*10 + int(name[i]-'0')
	}
	return int32(n), nil
}
