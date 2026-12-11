// Package hermes rates Hermes gateway processes from the gateway's own call
// log.
//
// A gateway runs every session of its home, so the row is the gateway and it
// shows the session that made the latest call, as a Codex row shows the thread
// being written. Two files say what is needed, and neither is a database:
//
//   - <home>/gateway_state.json names the gateway process of a home;
//   - <home>/logs/agent.log, and one per profile under <home>/profiles, has a
//     line for every completed model call: session, model, provider, prompt
//     and output tokens, and the latency Hermes measured for it. Those are the
//     numbers behind Hermes's own status bar.
//
// The rate is output tokens over those latencies, pooled across the session's
// ten most recent calls on its current model. The backend does not matter: a
// session on Ollama Cloud, on an API, or on the local model logs the same
// line. A provider that reports no usage logs the call without token counts;
// such a session is still the one on the row, with a model and no rate.
//
// What the log cannot say is which process wrote a line. Everything in a
// gateway's logs is put on the gateway's row, including calls made by another
// Hermes process that shares the home and its log (the dashboard does).
package hermes

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/Tuklus-Labs/aitop/internal/callrate"
	"github.com/Tuklus-Labs/aitop/internal/types"
)

// tailBytes is how far back a log is read when it is first seen, or after
// more than this was appended between two refreshes.
const tailBytes = 512 * 1024

// maxSessions bounds the sessions remembered per log. A gateway that has run
// for weeks has logged thousands; only the recent ones can be on a row.
const maxSessions = 64

// stamp is the layout of a log line's time. Hermes writes local time.
const stamp = "2006-01-02 15:04:05,000"

// stickyFor is how long the row stays on a session after its last call while
// other sessions are calling. A gateway runs sessions side by side, and a row
// that followed the latest line would switch between concurrent sessions on every update.
const stickyFor = time.Minute

// maxLatency rejects a latency no call has. A line that claims more was not
// written by the format this reads.
const maxLatency = 24 * time.Hour

type procKey struct {
	pid   int32
	start uint64
}

// session is what the log has said about one session's recent calls.
type session struct {
	calls  []callrate.Call
	model  string
	prompt int64     // prompt tokens of the latest call: what is in the window
	last   time.Time // when the latest call was logged
}

type logState struct {
	offset   int64
	file     os.FileInfo // the file the offset belongs to
	sessions map[string]*session
}

// shown is the session a gateway's row is on.
type shown struct {
	log string
	id  string
}

// Collector keeps what has been read between refreshes: where each log was
// left, the recent calls of each session, and the home of each live process.
// The environment of a process is fixed when it starts, so it is read once.
type Collector struct {
	mu       sync.Mutex
	procRoot string
	homes    map[procKey]string
	logs     map[string]*logState
	rows     map[int32]shown
	envFn    func(string) ([]byte, error)
	loc      *time.Location
}

func New() *Collector {
	return &Collector{homes: map[procKey]string{}, logs: map[string]*logState{}, rows: map[int32]shown{}, envFn: os.ReadFile, loc: time.Local}
}

var shared = New()

// Collect returns one overlay per live Hermes gateway that has logged a call.
func Collect(procRoot string, procs []types.Process) []types.Overlay {
	return shared.Collect(procRoot, procs)
}

func (c *Collector) Collect(procRoot string, procs []types.Process) []types.Overlay {
	c.mu.Lock()
	defer c.mu.Unlock()
	if procRoot != c.procRoot {
		c.procRoot = procRoot
		c.homes = map[procKey]string{}
	}
	live := map[int32]types.Process{}
	alive := map[procKey]bool{}
	homes := map[string]bool{}
	for _, p := range procs {
		if p.Comm != "hermes" && p.Runtime != types.RuntimeHermes {
			continue
		}
		live[p.PID] = p
		key := procKey{pid: p.PID, start: p.StartTime}
		home, known := c.homes[key]
		if !known {
			raw, err := c.envFn(filepath.Join(procRoot, strconv.Itoa(int(p.PID)), "environ"))
			if err != nil {
				continue
			}
			home = hermesHome(raw)
			c.homes[key] = home
		}
		alive[key] = true
		if home != "" {
			homes[home] = true
		}
	}
	for k := range c.homes {
		if !alive[k] {
			delete(c.homes, k)
		}
	}

	// A home names its gateway. Mode homes mirror one gateway's state file,
	// so several homes can name the same process: it gets one overlay.
	gateways := map[int32]gateway{}
	for home := range homes {
		g, ok := gatewayOf(home)
		if !ok {
			continue
		}
		p, isLive := live[g.pid]
		if !isLive || (g.start != 0 && g.start != p.StartTime) {
			continue // a state file left by a gateway that is gone; its pid may be someone else's now
		}
		if _, dup := gateways[g.pid]; !dup {
			gateways[g.pid] = g
		}
	}

	used := map[string]bool{}
	var out []types.Overlay
	pids := make([]int32, 0, len(gateways))
	for pid := range gateways {
		pids = append(pids, pid)
	}
	// A log belongs to one gateway. Where two can reach it (neither states its
	// profiles, and one's home lies under the other's), the gateway whose home
	// is nearer the log has it: the deeper home chooses first.
	sort.Slice(pids, func(i, j int) bool {
		a, b := gateways[pids[i]].home, gateways[pids[j]].home
		if len(a) != len(b) {
			return len(a) > len(b)
		}
		return pids[i] < pids[j]
	})
	for _, pid := range pids {
		var newest *session
		var newestAt shown
		for _, path := range gateways[pid].logs() {
			if used[path] {
				continue // one log, one gateway
			}
			used[path] = true
			st := c.logs[path]
			if st == nil {
				st = &logState{offset: -1, sessions: map[string]*session{}}
				c.logs[path] = st
			}
			st.read(path, c.loc)
			for id, s := range st.sessions {
				if newest == nil || s.last.After(newest.last) || (s.last.Equal(newest.last) && id > newestAt.id) {
					newest, newestAt = s, shown{log: path, id: id}
				}
			}
		}
		if newest == nil {
			delete(c.rows, pid)
			continue
		}
		// Stay on the session already shown while it is still calling.
		on, at := newest, newestAt
		if cur, ok := c.rows[pid]; ok && cur != newestAt {
			if st := c.logs[cur.log]; st != nil && used[cur.log] {
				if s := st.sessions[cur.id]; s != nil && newest.last.Sub(s.last) <= stickyFor {
					on, at = s, cur
				}
			}
		}
		c.rows[pid] = at
		ov := types.Overlay{
			PID:       pid,
			StartTime: live[pid].StartTime,
			Runtime:   types.RuntimeHermes,
			SessionID: at.id,
			Model:     on.model,
			UpdatedAt: on.last,
			TokPerSec: callrate.Pooled(on.calls),
		}
		if on.prompt > 0 {
			n := on.prompt
			ov.TokensUsed = &n
		}
		out = append(out, ov)
	}
	for path := range c.logs {
		if !used[path] {
			delete(c.logs, path)
		}
	}
	for pid := range c.rows {
		if _, ok := gateways[pid]; !ok {
			delete(c.rows, pid)
		}
	}
	return out
}

// hermesHome is the home a Hermes process was started with: HERMES_HOME, or
// ~/.hermes of the process's own HOME when it is not set. Empty when neither
// is an absolute path.
func hermesHome(environ []byte) string {
	var home, user string
	for _, kv := range bytes.Split(environ, []byte{0}) {
		switch {
		case bytes.HasPrefix(kv, []byte("HERMES_HOME=")):
			home = string(kv[len("HERMES_HOME="):])
		case bytes.HasPrefix(kv, []byte("HOME=")):
			user = string(kv[len("HOME="):])
		}
	}
	if home == "" && filepath.IsAbs(user) {
		home = filepath.Join(user, ".hermes")
	}
	if !filepath.IsAbs(home) {
		return ""
	}
	return filepath.Clean(home)
}

// gateway is what a home's gateway_state.json says of its gateway.
type gateway struct {
	pid      int32
	start    uint64   // the process's start time as /proc counts it; 0 = not stated
	home     string   // the home the gateway itself reports: where its logs are
	profiles []string // the profiles it serves; none stated = every profile under the home
}

// gatewayOf reads a home's gateway_state.json.
func gatewayOf(home string) (gateway, bool) {
	raw, err := os.ReadFile(filepath.Join(home, "gateway_state.json"))
	if err != nil {
		return gateway{}, false
	}
	var st struct {
		PID      int32    `json:"pid"`
		Kind     string   `json:"kind"`
		Start    uint64   `json:"start_time"`
		Home     string   `json:"hermes_home"`
		Profiles []string `json:"served_profiles"`
	}
	if json.Unmarshal(raw, &st) != nil || st.PID <= 0 || st.Kind != "hermes-gateway" {
		return gateway{}, false
	}
	if filepath.IsAbs(st.Home) {
		home = filepath.Clean(st.Home)
	}
	return gateway{pid: st.PID, start: st.Start, home: home, profiles: st.Profiles}, true
}

// logs lists the gateway's call logs as real paths, so a log reached through
// two names is one. A gateway that states the profiles it serves has those
// logs and no others: a profile served by another gateway is that gateway's.
func (g gateway) logs() []string {
	var cands []string
	if len(g.profiles) == 0 {
		cands = append(cands, filepath.Join(g.home, "logs", "agent.log"))
		more, _ := filepath.Glob(filepath.Join(g.home, "profiles", "*", "logs", "agent.log"))
		cands = append(cands, more...)
	}
	for _, name := range g.profiles {
		switch {
		case name == "default":
			cands = append(cands, filepath.Join(g.home, "logs", "agent.log"))
		case name != "" && name == filepath.Base(name) && name != "." && name != "..":
			cands = append(cands, filepath.Join(g.home, "profiles", name, "logs", "agent.log"))
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, p := range cands {
		real, err := filepath.EvalSymlinks(p)
		if err != nil || seen[real] {
			continue
		}
		seen[real] = true
		out = append(out, real)
	}
	sort.Strings(out)
	return out
}

// read folds the part of the log not yet seen into the sessions. A log that
// is another file than last time, or got smaller, was rotated and is read
// from its start; the calls already counted stay. Only complete lines count.
func (st *logState) read(path string, loc *time.Location) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return
	}
	size := info.Size()
	from := st.offset
	if st.file != nil && !os.SameFile(st.file, info) && from > 0 {
		from = 0
	}
	st.file = info
	skipPartial := false
	switch {
	case from < 0, size-from > tailBytes:
		// First sight, or too much to catch up on: start one tail back.
		from = 0
		if size > tailBytes {
			from, skipPartial = size-tailBytes, true
		}
	case size < from:
		from = 0
	}
	if size == from {
		st.offset = from
		return
	}
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return
	}
	data, err := io.ReadAll(io.LimitReader(f, size-from))
	if err != nil {
		return
	}
	if skipPartial {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			st.offset = from
			return
		}
		data, from = data[i+1:], from+int64(i+1)
	}
	last := bytes.LastIndexByte(data, '\n')
	if last < 0 {
		st.offset = from
		return
	}
	st.offset = from + int64(last+1)
	for _, line := range bytes.Split(data[:last], []byte{'\n'}) {
		id, c, ok := parseCall(line, loc)
		if !ok {
			continue
		}
		s := st.sessions[id]
		if s == nil {
			s = &session{}
			st.sessions[id] = s
		}
		if c.model != s.model {
			// Another model is another speed: its rate starts from its own calls.
			s.calls, s.prompt = nil, 0
		}
		s.model, s.last = c.model, c.End
		if c.rated {
			s.calls = callrate.Push(s.calls, c.Call)
			s.prompt = c.prompt
		}
	}
	for len(st.sessions) > maxSessions {
		var oldest string
		for id, s := range st.sessions {
			if oldest == "" || s.last.Before(st.sessions[oldest].last) {
				oldest = id
			}
		}
		delete(st.sessions, oldest)
	}
}

type call struct {
	callrate.Call
	model  string
	prompt int64
	rated  bool // the line carried usage: output tokens to put over its latency
}

// parseCall reads one "API call" line of agent.conversation_loop:
//
//	2026-12-05 00:17:09,793 INFO [<session>] agent.conversation_loop: API call #71: model=M provider=P in=I out=O total=T latency=100.9s ...
//
// The call ended when the line was written and began latency before that. A
// provider that reports no usage gets the same line with in=? out=? total=?:
// still a call of that session on that model, with nothing to rate. The same
// logger writes other lines that mention an API call by number (errors,
// retries); this one is the message that begins "API call #N: model=".
func parseCall(line []byte, loc *time.Location) (string, call, bool) {
	const mark = "API call #"
	at := bytes.Index(line, []byte(mark))
	// The message is the whole of what follows the logger's name.
	if at < 0 || len(line) < len(stamp) || !bytes.HasSuffix(line[:at], []byte("agent.conversation_loop: ")) {
		return "", call{}, false
	}
	rest := line[at+len(mark):]
	digits := 0
	for digits < len(rest) && rest[digits] >= '0' && rest[digits] <= '9' {
		digits++
	}
	if digits == 0 || !bytes.HasPrefix(rest[digits:], []byte(": model=")) {
		return "", call{}, false
	}
	end, err := time.ParseInLocation(stamp, string(line[:len(stamp)]), loc)
	if err != nil {
		return "", call{}, false
	}
	var id string
	if open := bytes.IndexByte(line[:at], '['); open >= 0 {
		if n := bytes.IndexByte(line[open:at], ']'); n > 0 {
			id = string(line[open+1 : open+n])
		}
	}
	var c call
	var out int64 = -1
	latency := -1.0
	unrated := false
	for _, f := range bytes.Fields(rest) {
		eq := bytes.IndexByte(f, '=')
		if eq < 0 {
			continue
		}
		key, val := string(f[:eq]), string(f[eq+1:])
		switch key {
		case "model":
			c.model = val
		case "in":
			c.prompt, _ = strconv.ParseInt(val, 10, 64)
		case "out":
			if val == "?" {
				unrated = true
			} else if n, err := strconv.ParseInt(val, 10, 64); err == nil {
				out = n
			}
		case "latency":
			if len(val) > 1 && val[len(val)-1] == 's' {
				if v, err := strconv.ParseFloat(val[:len(val)-1], 64); err == nil && !math.IsNaN(v) && v >= 0 && v < maxLatency.Seconds() {
					latency = v
				}
			}
		}
	}
	if c.model == "" || latency < 0 {
		return "", call{}, false
	}
	c.End = end
	switch {
	case unrated:
		c.prompt = 0
	case out >= 0:
		c.rated = true
		c.Call = callrate.Call{Start: end.Add(-time.Duration(latency * float64(time.Second))), End: end, Output: out}
	default:
		return "", call{}, false
	}
	return id, c, true
}
