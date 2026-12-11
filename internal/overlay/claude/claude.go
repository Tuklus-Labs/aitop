package claude

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Tuklus-Labs/aitop/internal/callrate"
	"github.com/Tuklus-Labs/aitop/internal/join"
	"github.com/Tuklus-Labs/aitop/internal/types"
)

// tailBytes is the most of any transcript we ever read. Transcripts run to many
// MB; the occupancy of the current turn lives in the last few records.
const tailBytes = 256 * 1024

// maxTail caps how far the window widens when the tail holds no assistant
// record (a 200 KB tool result can fill the whole first window). Past this we
// accept the miss; the previous parse's values stay via the cache merge.
const maxTail = 4 * 1024 * 1024

// maxLine is the scanner token ceiling. No line inside a tailBytes window can
// exceed it, so ErrTooLong is unreachable today; the ceiling is there for the
// day tailBytes grows.
const maxLine = 1024 * 1024

// syntheticModel marks records the CLI wrote on its own behalf (refusals, API
// errors). They carry an all-zero usage block, so letting one win would report
// a live session as model "<synthetic>" holding zero tokens.
const syntheticModel = "<synthetic>"

type sidecar struct {
	PID        json.RawMessage `json:"pid"`
	SessionID  string          `json:"sessionId"`
	CWD        string          `json:"cwd"`
	ProcStart  json.RawMessage `json:"procStart"`
	Kind       string          `json:"kind"`
	Entrypoint string          `json:"entrypoint"`
	Name       string          `json:"name"`
	Status     string          `json:"status"`
	StartedAt  json.RawMessage `json:"startedAt"`
	UpdatedAt  json.RawMessage `json:"updatedAt"`
}

// transcript is one parse of a transcript tail. Plain values, never pointers:
// the cache hands out copies, so no row can mutate another row's numbers.
type transcript struct {
	model     string
	tokens    int64
	hasTokens bool
	title     string
	cwd       string
	branch    string
	effort    string
	usage     types.Usage // lifetime, deduped by message id
	rate      float64     // output tokens per second over the recent calls
	hasRate   bool
}

// lifetime is the incremental state behind transcript.usage: how many bytes
// of complete lines have been counted, and which message ids already were.
// Claude Code writes one line per content block with the SAME message id and
// the SAME usage on each, so counting lines would multiply a turn by its
// block count.
//
// reqs and calls are the state behind transcript.rate. The CLI writes an
// "api-request" record when a request leaves and stamps every line of the
// reply with that record's id (requestRef), so a call's wall time is read
// from the file, never inferred from neighbouring records.
type lifetime struct {
	offset int64
	seen   map[string]struct{}
	usage  types.Usage
	reqs   map[string]time.Time // api-request id -> when it left, until a reply claims it
	calls  []reply              // newest last, at most callrate.Window
}

// reply is one assistant message as a timed call.
type reply struct {
	id string
	callrate.Call
}

// maxOpenReqs bounds reqs. A request whose reply never reaches the transcript
// (a title or compaction query) would otherwise sit there for the session.
const maxOpenReqs = 64

func (l *lifetime) noteRequest(id string, at time.Time) {
	if l.reqs == nil {
		l.reqs = map[string]time.Time{}
	}
	l.reqs[id] = at
	for len(l.reqs) > maxOpenReqs {
		var oldest string
		for k, v := range l.reqs {
			if oldest == "" || v.Before(l.reqs[oldest]) {
				oldest = k
			}
		}
		delete(l.reqs, oldest)
	}
}

// noteReply records one line of an assistant message. The first line opens
// the call at its request's send time; later lines (one per content block)
// move the end to the last block and keep the largest output count seen.
// A reply with no recorded request has no known start and is not a call.
func (l *lifetime) noteReply(id, ref string, at time.Time, output int64) {
	for i := len(l.calls) - 1; i >= 0; i-- {
		if l.calls[i].id != id {
			continue
		}
		if at.After(l.calls[i].End) {
			l.calls[i].End = at
		}
		if output > l.calls[i].Output {
			l.calls[i].Output = output
		}
		return
	}
	start, ok := l.reqs[ref]
	if !ok {
		return
	}
	delete(l.reqs, ref)
	l.calls = append(l.calls, reply{id: id, Call: callrate.Call{Start: start, End: at, Output: output}})
	if over := len(l.calls) - callrate.Window; over > 0 {
		l.calls = append(l.calls[:0], l.calls[over:]...)
	}
}

func (l *lifetime) rate() (float64, bool) {
	calls := make([]callrate.Call, len(l.calls))
	for i, r := range l.calls {
		calls[i] = r.Call
	}
	if v := callrate.Pooled(calls); v != nil {
		return *v, true
	}
	return 0, false
}

type cacheEntry struct {
	size  int64
	mtime time.Time
	res   transcript
	life  lifetime
}

// transcriptFile is the seam the collector reads transcripts through. Tests
// substitute a counting implementation to observe opens and bytes read.
type transcriptFile interface {
	io.Reader
	io.Seeker
	io.Closer
	Stat() (os.FileInfo, error)
}

// Collector holds the transcript parse cache. The overlay refresh runs about
// once a second; re-parsing every transcript on every tick is pure waste, so a
// path whose size and mtime are unchanged is served from the last parse.
type Collector struct {
	mu     sync.Mutex
	cache  map[string]cacheEntry
	openFn func(string) (transcriptFile, error)
	statFn func(string) (os.FileInfo, error)

	// homes is the config directory of each live claude process, never empty:
	// a process with none of its own is recorded under the default home.
	// procRoot is the /proc it was read from; another root starts it over.
	homes    map[procKey]string
	procRoot string
	envFn    func(string) ([]byte, error)
}

// procKey names one process: a pid, and the start time that tells it from the
// next process to get that pid.
type procKey struct {
	pid   int32
	start uint64
}

func New() *Collector {
	return &Collector{
		cache:  map[string]cacheEntry{},
		homes:  map[procKey]string{},
		openFn: openOS,
		statFn: os.Stat,
		envFn:  os.ReadFile,
	}
}

func openOS(path string) (transcriptFile, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return f, nil
}

var shared = New()

// Collect reads every <claudeHome>/sessions/<pid>.json sidecar and left-joins
// the tail of each session transcript onto it. A missing or unreadable
// transcript is absence, not a dropped row: the sidecar-only overlay stands.
func Collect(claudeHome string) ([]types.Overlay, error) { return shared.Collect(claudeHome) }

func (c *Collector) Collect(claudeHome string) ([]types.Overlay, error) {
	return c.CollectHomes([]string{claudeHome})
}

// CollectHomes is Collect over several config directories as one refresh.
//
// The transcript cache is swept once, against every directory together: a
// sweep per directory would throw away the others' parses and counted calls
// on every refresh. When a directory cannot be read its sessions are not
// known to be gone, so nothing is swept on that refresh; a transient error
// must not cost every transcript a re-read from the first byte. A directory
// that cannot be read costs its own sessions and nothing else, and the error
// is returned only when no directory gave any.
//
// A sidecar is believed only in its process's own directory. A session that
// died without cleaning up leaves a sidecar behind, and its pid can later
// belong to a process that keeps its sessions elsewhere; the stale file must
// not answer for it. Where Homes has not seen the process, the sidecar stands.
func CollectHomes(homes []string) ([]types.Overlay, error) { return shared.CollectHomes(homes) }

func (c *Collector) CollectHomes(homes []string) ([]types.Overlay, error) {
	c.mu.Lock()
	owner := make(map[int32]string, len(c.homes))
	for k, h := range c.homes {
		owner[k.pid] = h
	}
	c.mu.Unlock()
	live := map[string]bool{}
	seen := map[string]bool{}
	var out []types.Overlay
	var firstErr error
	for _, home := range homes {
		if home == "" || seen[home] {
			continue
		}
		seen[home] = true
		ovs, err := c.collectHome(home, live)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		for _, ov := range ovs {
			if h, known := owner[ov.PID]; known && h != home {
				continue
			}
			out = append(out, ov)
		}
	}
	if firstErr == nil {
		c.sweep(live)
	}
	if len(out) == 0 {
		return nil, firstErr
	}
	return out, nil
}

// Homes lists the config directories that live Claude Code processes use:
// defaultHome first, then every CLAUDE_CONFIG_DIR a claude process was
// started with. A CLI configured for another backend can keep its sessions
// under its own directory, and a collector that reads one home never sees
// them.
//
// A claude process is one whose comm is claude or that the classifier named
// Claude (the versioned binary run directly has its version for a comm). No
// other program's environment is opened. A process's environment is fixed
// when it starts, so it is read once per process; one that cannot be read is
// tried again next time. A directory that is the default home under another
// name (a symlink to it) is the default home.
func Homes(procRoot, defaultHome string, procs []types.Process) []string {
	return shared.Homes(procRoot, defaultHome, procs)
}

func (c *Collector) Homes(procRoot, defaultHome string, procs []types.Process) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if procRoot != c.procRoot {
		c.procRoot = procRoot
		c.homes = map[procKey]string{}
	}
	realDefault := realDir(defaultHome)
	alive := make(map[procKey]bool, len(c.homes))
	extra := map[string]bool{}
	for _, p := range procs {
		if p.Comm != "claude" && p.Runtime != types.RuntimeClaude {
			continue
		}
		key := procKey{pid: p.PID, start: p.StartTime}
		home, known := c.homes[key]
		if !known {
			raw, err := c.envFn(filepath.Join(procRoot, strconv.Itoa(int(p.PID)), "environ"))
			if err != nil {
				continue
			}
			home = configDir(raw)
			if home == "" || realDir(home) == realDefault {
				home = defaultHome
			}
			c.homes[key] = home
		}
		alive[key] = true
		if home != defaultHome {
			extra[home] = true
		}
	}
	for k := range c.homes {
		if !alive[k] {
			delete(c.homes, k)
		}
	}
	out := make([]string, 0, len(extra)+1)
	if defaultHome != "" {
		out = append(out, defaultHome)
	}
	rest := make([]string, 0, len(extra))
	for h := range extra {
		rest = append(rest, h)
	}
	sort.Strings(rest)
	return append(out, rest...)
}

// realDir is a directory with its symlinks resolved, or the path cleaned when
// it cannot be resolved (it does not exist yet).
func realDir(path string) string {
	if path == "" {
		return ""
	}
	if r, err := filepath.EvalSymlinks(path); err == nil {
		return r
	}
	return filepath.Clean(path)
}

// configDir is the CLAUDE_CONFIG_DIR in a /proc/<pid>/environ block, cleaned.
// Empty means the process uses the default home. A relative path is ignored:
// it is relative to a directory this reader does not know.
func configDir(environ []byte) string {
	const name = "CLAUDE_CONFIG_DIR="
	for _, kv := range bytes.Split(environ, []byte{0}) {
		if !bytes.HasPrefix(kv, []byte(name)) {
			continue
		}
		v := string(kv[len(name):])
		if !filepath.IsAbs(v) {
			return ""
		}
		return filepath.Clean(v)
	}
	return ""
}

// collectHome reads one config directory. Every transcript it uses is marked
// in live, which the caller sweeps the cache against.
func (c *Collector) collectHome(claudeHome string, live map[string]bool) ([]types.Overlay, error) {
	dir := filepath.Join(claudeHome, "sessions")
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []types.Overlay
	for _, e := range ents {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var s sidecar
		if json.Unmarshal(raw, &s) != nil {
			continue
		}
		pid, ok := parseUint32(s.PID)
		if !ok || pid == 0 {
			continue
		}
		start, _ := parseUint64(s.ProcStart)
		ov := types.Overlay{
			SessionID:   s.SessionID,
			PID:         int32(pid),
			StartTime:   start,
			Runtime:     types.RuntimeClaude,
			Entrypoint:  s.Entrypoint,
			Project:     join.ProjectName(s.CWD),
			OverlayCWD:  s.CWD,
			SessionName: s.Name,
			Status:      strings.ToLower(strings.TrimSpace(s.Status)),
			StartedAt:   msTime(s.StartedAt),
			UpdatedAt:   msTime(s.UpdatedAt),
		}
		if path := transcriptPath(claudeHome, s); path != "" {
			live[path] = true
			if t, ok := c.transcript(path); ok {
				applyTranscript(&ov, t)
			}
		}
		out = append(out, ov)
	}
	return out, nil
}

// transcriptPath is where the CLI keeps this session's JSONL: the project dir
// is the launch cwd with every non-alphanumeric byte replaced.
func transcriptPath(claudeHome string, s sidecar) string {
	if s.SessionID == "" || s.CWD == "" {
		return ""
	}
	if strings.ContainsAny(s.SessionID, `/\`) || strings.Contains(s.SessionID, "..") {
		return ""
	}
	return filepath.Join(claudeHome, "projects", EncodeProjectDir(s.CWD), s.SessionID+".jsonl")
}

// EncodeProjectDir maps a cwd to the CLI's project directory name: every byte
// that is not [A-Za-z0-9] becomes '-'. Verified against the live directory,
// including the double dash a dotfile path produces.
func EncodeProjectDir(cwd string) string {
	b := []byte(cwd)
	for i := 0; i < len(b); i++ {
		ch := b[i]
		switch {
		case ch >= 'a' && ch <= 'z':
		case ch >= 'A' && ch <= 'Z':
		case ch >= '0' && ch <= '9':
		default:
			b[i] = '-'
		}
	}
	return string(b)
}

func (c *Collector) transcript(path string) (transcript, bool) {
	st, err := c.statFn(path)
	if err != nil || st.IsDir() {
		return transcript{}, false
	}
	c.mu.Lock()
	ent, hit := c.cache[path]
	c.mu.Unlock()
	if hit && ent.size == st.Size() && ent.mtime.Equal(st.ModTime()) {
		return ent.res, true
	}
	var prior lifetime
	if hit {
		prior = ent.life
	}
	t, life, size, mtime, err := c.parse(path, prior)
	if err != nil {
		return transcript{}, false
	}
	if hit {
		// Append-only file: a value the previous parse saw is still the last
		// one until a newer record replaces it. A window that happens to
		// hold only tool output must not blank a known model or token count.
		t = t.mergeOnto(ent.res)
	}
	t.usage = life.usage
	t.rate, t.hasRate = life.rate()
	c.mu.Lock()
	c.cache[path] = cacheEntry{size: size, mtime: mtime, res: t, life: life}
	c.mu.Unlock()
	return t, true
}

// mergeOnto fills fields this parse did not see from an older parse of the
// same file.
func (t transcript) mergeOnto(old transcript) transcript {
	if t.model == "" {
		t.model = old.model
	}
	if !t.hasTokens && old.hasTokens {
		t.tokens, t.hasTokens = old.tokens, true
	}
	if t.title == "" {
		t.title = old.title
	}
	if t.cwd == "" {
		t.cwd = old.cwd
	}
	if t.branch == "" {
		t.branch = old.branch
	}
	if t.effort == "" {
		t.effort = old.effort
	}
	return t
}

func (c *Collector) parse(path string, prior lifetime) (transcript, lifetime, int64, time.Time, error) {
	f, err := c.openFn(path)
	if err != nil {
		return transcript{}, lifetime{}, 0, time.Time{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return transcript{}, lifetime{}, 0, time.Time{}, err
	}
	size := st.Size()
	// Read the last window. If it holds no assistant record, widen and read
	// again from the same handle, up to maxTail.
	var t transcript
	for window := int64(tailBytes); ; window *= 4 {
		t = transcript{}
		var off int64
		if size > window {
			off = size - window
		}
		if _, err := f.Seek(off, io.SeekStart); err != nil {
			return transcript{}, lifetime{}, 0, time.Time{}, err
		}
		data, err := io.ReadAll(f)
		if err != nil {
			return transcript{}, lifetime{}, 0, time.Time{}, err
		}
		if off > 0 {
			// The window opened mid-record: everything up to and including
			// the first newline is the tail of a line whose head we never saw.
			if i := bytes.IndexByte(data, '\n'); i >= 0 {
				data = data[i+1:]
			} else {
				data = nil
			}
		}
		scan(data, &t)
		if t.model != "" || off == 0 || window >= maxTail {
			break
		}
	}
	// Lifetime usage: continue from the prior offset on the same handle. A
	// file that shrank (rotation) starts over.
	life := prior
	if life.seen == nil || size < life.offset {
		life = lifetime{seen: map[string]struct{}{}}
	}
	if size > life.offset {
		if _, err := f.Seek(life.offset, io.SeekStart); err != nil {
			return transcript{}, lifetime{}, 0, time.Time{}, err
		}
		data, err := io.ReadAll(f)
		if err != nil {
			return transcript{}, lifetime{}, 0, time.Time{}, err
		}
		// Only complete lines count; a torn final line waits for next time.
		if last := bytes.LastIndexByte(data, '\n'); last >= 0 {
			countUsage(data[:last+1], &life)
			life.offset += int64(last + 1)
		}
	}
	return t, life, size, st.ModTime(), nil
}

// countUsage folds assistant usage into lifetime totals, once per message id,
// and times each reply against the request record it names.
func countUsage(data []byte, life *lifetime) {
	for len(data) > 0 {
		var line []byte
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i], data[i+1:]
		} else {
			line, data = data, nil
		}
		if len(line) == 0 || line[0] != '{' || len(line) > maxLine {
			continue
		}
		if !bytes.Contains(line, []byte(`"assistant"`)) && !bytes.Contains(line, []byte(`"api-request"`)) {
			continue
		}
		var rec struct {
			Type       string `json:"type"`
			ID         string `json:"id"` // api-request records only
			Timestamp  string `json:"timestamp"`
			RequestRef string `json:"requestRef"`
			Message    struct {
				ID    string `json:"id"`
				Model string `json:"model"`
				Usage *struct {
					Input     int64 `json:"input_tokens"`
					CacheCrea int64 `json:"cache_creation_input_tokens"`
					CacheRead int64 `json:"cache_read_input_tokens"`
					Output    int64 `json:"output_tokens"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &rec) != nil {
			continue
		}
		at, timed := parseStamp(rec.Timestamp)
		if rec.Type == "api-request" {
			if timed && rec.ID != "" {
				life.noteRequest(rec.ID, at)
			}
			continue
		}
		if rec.Type != "assistant" || rec.Message.Usage == nil {
			continue
		}
		if rec.Message.Model == "" || rec.Message.Model == syntheticModel {
			continue
		}
		id := rec.Message.ID
		if timed && id != "" && rec.RequestRef != "" {
			life.noteReply(id, rec.RequestRef, at, rec.Message.Usage.Output)
		}
		if id != "" {
			if _, dup := life.seen[id]; dup {
				continue
			}
			life.seen[id] = struct{}{}
		}
		u := rec.Message.Usage
		life.usage.Input += u.Input
		life.usage.CacheWrite += u.CacheCrea
		life.usage.CacheRead += u.CacheRead
		life.usage.Output += u.Output
		life.usage.Known = true
	}
}

// scan splits on newlines by hand: bufio.Scanner stops dead at a line over
// its ceiling, which would drop every record after one giant tool result.
// An oversized line is skipped on its own.
func scan(data []byte, t *transcript) {
	for len(data) > 0 {
		var line []byte
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i], data[i+1:]
		} else {
			line, data = data, nil
		}
		if len(line) > maxLine {
			continue
		}
		parseLine(line, t)
	}
}

func parseLine(line []byte, t *transcript) {
	if len(line) == 0 || line[0] != '{' {
		return
	}
	var rec struct {
		Type      string          `json:"type"`
		AITitle   string          `json:"aiTitle"`
		CWD       string          `json:"cwd"`
		GitBranch string          `json:"gitBranch"`
		Effort    string          `json:"effort"`
		Message   json.RawMessage `json:"message"`
	}
	// A line we cannot read is skipped, never fatal: a torn write at the end of
	// a live transcript must not cost us the records before it.
	if json.Unmarshal(line, &rec) != nil {
		return
	}
	// Last non-empty wins. The sidecar holds the launch cwd; the transcript
	// holds where the agent actually is.
	if rec.CWD != "" {
		t.cwd = rec.CWD
	}
	if rec.GitBranch != "" {
		t.branch = rec.GitBranch
	}
	switch rec.Type {
	case "ai-title":
		if rec.AITitle != "" {
			t.title = rec.AITitle
		}
	case "assistant":
		var msg struct {
			Model string `json:"model"`
			Usage *struct {
				Input     int64 `json:"input_tokens"`
				CacheCrea int64 `json:"cache_creation_input_tokens"`
				CacheRead int64 `json:"cache_read_input_tokens"`
			} `json:"usage"`
		}
		if len(rec.Message) == 0 || json.Unmarshal(rec.Message, &msg) != nil {
			return
		}
		if msg.Model == "" || msg.Model == syntheticModel {
			return
		}
		t.model = msg.Model
		if rec.Effort != "" {
			t.effort = rec.Effort
		}
		if msg.Usage == nil {
			return
		}
		// Context occupancy of the last turn, not a lifetime sum: the three
		// input families are what is resident in the window. output_tokens is
		// spend, not occupancy, and is excluded.
		n := msg.Usage.Input + msg.Usage.CacheCrea + msg.Usage.CacheRead
		if n > 0 {
			t.tokens = n
			t.hasTokens = true
		}
	}
}

func applyTranscript(ov *types.Overlay, t transcript) {
	if t.model != "" {
		ov.Model = t.model
	}
	if t.hasTokens {
		n := t.tokens
		ov.TokensUsed = &n
	}
	if t.title != "" {
		ov.Title = t.title
	}
	if t.cwd != "" {
		ov.OverlayCWD = t.cwd
		ov.Project = join.ProjectName(t.cwd)
	}
	if t.branch != "" {
		ov.Branch = t.branch
	}
	if t.effort != "" {
		ov.Effort = t.effort
	}
	if t.usage.Known {
		ov.Usage = t.usage
	}
	if t.hasRate {
		r := t.rate
		ov.TokPerSec = &r
	}
	// ContextWindow and CostUSD stay nil. No file here carries either, and a
	// window guessed from a model name is a number we made up.
}

// sweep drops cache entries for sessions that no longer have a sidecar, so a
// long-lived TUI does not accumulate parses of dead sessions.
func (c *Collector) sweep(live map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for p := range c.cache {
		if !live[p] {
			delete(c.cache, p)
		}
	}
}

// parseStamp reads a record's ISO-8601 timestamp.
func parseStamp(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	return t, err == nil
}

func msTime(raw json.RawMessage) time.Time {
	ms, ok := parseUint64(raw)
	if !ok || ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(int64(ms))
}

func parseUint32(raw json.RawMessage) (uint32, bool) {
	v, ok := parseUint64(raw)
	return uint32(v), ok
}

func parseUint64(raw json.RawMessage) (uint64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var n uint64
	if json.Unmarshal(raw, &n) == nil {
		return n, true
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		n, err := strconv.ParseUint(s, 10, 64)
		return n, err == nil
	}
	return 0, false
}
