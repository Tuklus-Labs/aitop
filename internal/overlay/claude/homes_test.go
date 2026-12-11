package claude

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/Tuklus-Labs/aitop/internal/types"
)

// seatSession writes one live session into a config directory: its sidecar
// and a transcript holding one timed reply from the given model.
func seatSession(t *testing.T, home string, pid int, session, cwd, model string, seconds float64, tokens int64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0755); err != nil {
		t.Fatal(err)
	}
	sidecar := `{"pid":` + strconv.Itoa(pid) + `,"sessionId":"` + session + `","cwd":"` + cwd + `","kind":"interactive","entrypoint":"sdk-cli","status":"busy"}`
	if err := os.WriteFile(filepath.Join(home, "sessions", strconv.Itoa(pid)+".json"), []byte(sidecar), 0644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, "projects", EncodeProjectDir(cwd))
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	body := reqLine("r1", 0) +
		`{"type":"assistant","timestamp":"` + stamp(seconds) + `","requestRef":"r1","message":{"id":"msg_1","model":"` + model +
		`","usage":{"input_tokens":10,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":` + itoa(tokens) + `}}}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, session+".jsonl"), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

// procEnv writes /proc/<pid>/environ in a fake proc root.
func procEnv(t *testing.T, procRoot string, pid int, kv ...string) {
	t.Helper()
	dir := filepath.Join(procRoot, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	for _, e := range kv {
		raw = append(raw, e...)
		raw = append(raw, 0)
	}
	if err := os.WriteFile(filepath.Join(dir, "environ"), raw, 0644); err != nil {
		t.Fatal(err)
	}
}

func byPID(ovs []types.Overlay) map[int32]types.Overlay {
	m := map[int32]types.Overlay{}
	for _, ov := range ovs {
		m[ov.PID] = ov
	}
	return m
}

// A seat drives the CLI against another backend from its own config
// directory. Its session is found through the CLAUDE_CONFIG_DIR it was started
// with, and it gets a model and a rate like any other. Other programs'
// environments are not read, and a relative directory names nothing.
func TestHomesFindsTheConfigDirAClaudeProcessWasStartedWith(t *testing.T) {
	procRoot := t.TempDir()
	def, seat := "/home/u/.claude", "/home/u/.config/alternate-backend/claude"
	procEnv(t, procRoot, 10, "HOME=/home/u", "PATH=/bin")
	procEnv(t, procRoot, 11, "HOME=/home/u", "CLAUDE_CONFIG_DIR="+seat+"/", "ANTHROPIC_BASE_URL=http://127.0.0.1:11434")
	procEnv(t, procRoot, 12, "CLAUDE_CONFIG_DIR=/home/u/.config/not-claude")
	procEnv(t, procRoot, 13, "CLAUDE_CONFIG_DIR=relative/dir")
	// The name inside another variable's name or value is not the variable.
	// pid 16's entry is laid out so that a reader matching the name anywhere
	// and cutting at its length would be left holding an absolute path.
	procEnv(t, procRoot, 14, "XCLAUDE_CONFIG_DIR=/wrong/prefix", "CLAUDE_CONFIG_DIR_OLD=/wrong/suffix")
	procEnv(t, procRoot, 16, "SEVENTEEN_CHARS_X=/wrong/value/CLAUDE_CONFIG_DIR=/x")
	procs := []types.Process{
		{PID: 10, StartTime: 1, Comm: "claude"},
		{PID: 11, StartTime: 1, Comm: "claude"},
		{PID: 12, StartTime: 1, Comm: "node"},
		{PID: 13, StartTime: 1, Comm: "claude"},
		{PID: 14, StartTime: 1, Comm: "claude"},
		{PID: 15, StartTime: 1, Comm: "claude"}, // no environ: gone, or not ours to read
		{PID: 16, StartTime: 1, Comm: "claude"},
	}
	got := New().Homes(procRoot, def, procs)
	if want := []string{def, seat}; !reflect.DeepEqual(got, want) {
		t.Fatalf("claude-homes-are-the-default-plus-each-process-config-dir violated: got %v want %v", got, want)
	}
}

// The environment is read once per process. A pid that comes back with
// another start time is another process and is read again; a process that is
// gone is forgotten; one whose environment could not be read is retried.
func TestHomesReadsEachProcessEnvironmentOnce(t *testing.T) {
	procRoot := t.TempDir()
	def := "/home/u/.claude"
	procEnv(t, procRoot, 11, "CLAUDE_CONFIG_DIR=/seat/a")
	c := New()
	procs := []types.Process{{PID: 11, StartTime: 1, Comm: "claude"}, {PID: 12, StartTime: 1, Comm: "claude"}}
	if got := c.Homes(procRoot, def, procs); !reflect.DeepEqual(got, []string{def, "/seat/a"}) {
		t.Fatalf("setup: %v", got)
	}
	// The file changes under the same process: not read again.
	procEnv(t, procRoot, 11, "CLAUDE_CONFIG_DIR=/seat/b")
	// pid 12 had no environ on the first pass; now it does.
	procEnv(t, procRoot, 12, "CLAUDE_CONFIG_DIR=/seat/late")
	if got := c.Homes(procRoot, def, procs); !reflect.DeepEqual(got, []string{def, "/seat/a", "/seat/late"}) {
		t.Fatalf("claude-environ-read-once-per-process-and-retried-when-unreadable violated: got %v", got)
	}
	// Same pid, new start time: another process.
	procs[0].StartTime = 2
	if got := c.Homes(procRoot, def, procs); !reflect.DeepEqual(got, []string{def, "/seat/b", "/seat/late"}) {
		t.Fatalf("claude-reused-pid-is-read-again violated: got %v", got)
	}
	if got := c.Homes(procRoot, def, nil); !reflect.DeepEqual(got, []string{def}) || len(c.homes) != 0 {
		t.Fatalf("claude-homes-forget-exited-processes violated: got %v, %d held", got, len(c.homes))
	}
}

// Two config directories in one refresh: both sessions come back, each with
// its own model and rate (500 tokens in 5 s, 1675 in 6.25 s).
func TestCollectHomesReadsEveryConfigDir(t *testing.T) {
	def, seat := t.TempDir(), t.TempDir()
	seatSession(t, def, 100, "s-def", "/home/u/work", "claude-opus-5", 5, 500)
	seatSession(t, seat, 200, "s-seat", "/home/u/work", "deepseek-v4.1-flash", 6.25, 1675)
	ovs, err := New().CollectHomes([]string{def, seat, def, ""})
	if err != nil || len(ovs) != 2 {
		t.Fatalf("claude-every-config-dir-is-read-once violated: err=%v, %d overlays (a repeated or empty home must add none)", err, len(ovs))
	}
	got := byPID(ovs)
	a, b := got[100], got[200]
	if a.Model != "claude-opus-5" || a.TokPerSec == nil || *a.TokPerSec < 99.9 || *a.TokPerSec > 100.1 {
		t.Fatalf("claude-default-home-session-read violated: model=%q rate=%v", a.Model, a.TokPerSec)
	}
	if b.Model != "deepseek-v4.1-flash" || b.TokPerSec == nil || *b.TokPerSec < 267.9 || *b.TokPerSec > 268.1 {
		t.Fatalf("claude-seat-home-session-gets-model-and-rate violated: model=%q rate=%v", b.Model, b.TokPerSec)
	}
}

// The transcript cache is swept once per refresh, against every directory.
// Swept per directory, the second directory's refresh would drop the first's
// parse, and every refresh would read every transcript from the start.
func TestCollectHomesKeepsEveryDirectorysTranscriptCache(t *testing.T) {
	def, seat := t.TempDir(), t.TempDir()
	seatSession(t, def, 100, "s-def", "/home/u/work", "claude-opus-5", 5, 500)
	seatSession(t, seat, 200, "s-seat", "/home/u/work", "deepseek-v4.1-flash", 6.25, 1675)
	c := New()
	sp := installSpy(c)
	homes := []string{def, seat}
	if _, err := c.CollectHomes(homes); err != nil {
		t.Fatal(err)
	}
	first := sp.opens
	if first != 2 {
		t.Fatalf("setup: %d transcript opens on the first refresh, want 2", first)
	}
	for i := 0; i < 3; i++ {
		if _, err := c.CollectHomes(homes); err != nil {
			t.Fatal(err)
		}
	}
	if sp.opens != first {
		t.Fatalf("claude-cache-swept-once-across-all-config-dirs violated: %d transcript opens over 3 refreshes of unchanged files", sp.opens-first)
	}
	// A session that ends leaves the cache; the other directory's stays.
	if err := os.Remove(filepath.Join(seat, "sessions", "200.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CollectHomes(homes); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	n := len(c.cache)
	c.mu.Unlock()
	if n != 1 {
		t.Fatalf("claude-ended-session-leaves-the-cache violated: %d transcripts cached, want 1", n)
	}
}

// One directory that cannot be read costs its own sessions and no others.
// Only when no directory gives anything is its error the result.
func TestCollectHomesSurvivesAnUnreadableDirectory(t *testing.T) {
	def, bad := t.TempDir(), t.TempDir()
	seatSession(t, def, 100, "s-def", "/home/u/work", "claude-opus-5", 5, 500)
	// "sessions" is a file, so reading it as a directory fails.
	if err := os.WriteFile(filepath.Join(bad, "sessions"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	ovs, err := New().CollectHomes([]string{bad, def})
	if err != nil || len(ovs) != 1 || ovs[0].PID != 100 {
		t.Fatalf("claude-unreadable-config-dir-costs-only-itself violated: err=%v overlays=%d", err, len(ovs))
	}
	if ovs, err := New().CollectHomes([]string{bad}); err == nil || len(ovs) != 0 {
		t.Fatalf("claude-all-config-dirs-unreadable-is-an-error violated: err=%v overlays=%d", err, len(ovs))
	}
	if ovs, err := New().CollectHomes([]string{filepath.Join(def, "missing")}); err != nil || len(ovs) != 0 {
		t.Fatalf("claude-missing-config-dir-is-absence violated: err=%v overlays=%d", err, len(ovs))
	}
}

// The versioned binary run directly has its version for a comm, and the
// classifier still names it Claude. Its config directory is found too.
func TestHomesReadsAProcessTheClassifierNamedClaude(t *testing.T) {
	procRoot := t.TempDir()
	procEnv(t, procRoot, 11, "CLAUDE_CONFIG_DIR=/seat/versioned")
	procEnv(t, procRoot, 12, "CLAUDE_CONFIG_DIR=/seat/other-runtime")
	procs := []types.Process{
		{PID: 11, StartTime: 1, Comm: "2.1.337", Runtime: types.RuntimeClaude},
		{PID: 12, StartTime: 1, Comm: "2.1.337", Runtime: types.RuntimeCodex},
	}
	got := New().Homes(procRoot, "/home/u/.claude", procs)
	if want := []string{"/home/u/.claude", "/seat/versioned"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("claude-homes-cover-processes-classified-as-claude violated: got %v want %v", got, want)
	}
}

// An environment holds tokens. Only a claude process's is opened: not a
// shell's, not a node server's, whatever they carry.
func TestHomesOpensNoOtherProgramsEnvironment(t *testing.T) {
	procRoot := t.TempDir()
	for pid := 10; pid <= 13; pid++ {
		procEnv(t, procRoot, pid, "CLAUDE_CONFIG_DIR=/seat/x", "SECRET_TOKEN=do-not-read")
	}
	c := New()
	var opened []string
	c.envFn = func(path string) ([]byte, error) {
		opened = append(opened, path)
		return os.ReadFile(path)
	}
	c.Homes(procRoot, "/home/u/.claude", []types.Process{
		{PID: 10, StartTime: 1, Comm: "zsh"},
		{PID: 11, StartTime: 1, Comm: "claude"},
		{PID: 12, StartTime: 1, Comm: "node", Runtime: types.RuntimeCodex},
		{PID: 13, StartTime: 1, Comm: "python3"},
	})
	if want := []string{filepath.Join(procRoot, "11", "environ")}; !reflect.DeepEqual(opened, want) {
		t.Fatalf("claude-homes-open-only-claude-environments violated: opened %v, want %v", opened, want)
	}
}

// A config directory that is the default home under another name is the
// default home. Collected as a second home, every session would be parsed
// and cached twice.
func TestHomesTreatsASymlinkToTheDefaultHomeAsTheDefaultHome(t *testing.T) {
	procRoot, base := t.TempDir(), t.TempDir()
	def := filepath.Join(base, "dot-claude")
	if err := os.Mkdir(def, 0755); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(def, alias); err != nil {
		t.Fatal(err)
	}
	procEnv(t, procRoot, 11, "CLAUDE_CONFIG_DIR="+alias)
	got := New().Homes(procRoot, def, []types.Process{{PID: 11, StartTime: 1, Comm: "claude"}})
	if want := []string{def}; !reflect.DeepEqual(got, want) {
		t.Fatalf("claude-default-home-under-another-name-is-one-home violated: got %v want %v", got, want)
	}
}

// The cache of who lives where belongs to one /proc. Another root is another
// machine's processes: pid 11 there is not pid 11 here.
func TestHomesStartsOverOnAnotherProcRoot(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	procEnv(t, a, 11, "CLAUDE_CONFIG_DIR=/seat/a")
	procEnv(t, b, 11, "CLAUDE_CONFIG_DIR=/seat/b")
	procs := []types.Process{{PID: 11, StartTime: 1, Comm: "claude"}}
	c := New()
	c.Homes(a, "/home/u/.claude", procs)
	if got := c.Homes(b, "/home/u/.claude", procs); !reflect.DeepEqual(got, []string{"/home/u/.claude", "/seat/b"}) {
		t.Fatalf("claude-homes-start-over-on-another-proc-root violated: got %v", got)
	}
}

// A directory that fails to read for one refresh has not lost its sessions.
// Nothing is swept on that refresh: when the directory reads again, its
// transcripts are served from the cache, not parsed from the first byte.
func TestCollectHomesKeepsTheCacheWhenADirectoryFailsToRead(t *testing.T) {
	def, seat := t.TempDir(), t.TempDir()
	seatSession(t, def, 100, "s-def", "/home/u/work", "claude-opus-5", 5, 500)
	seatSession(t, seat, 200, "s-seat", "/home/u/work", "deepseek-v4.1-flash", 6.25, 1675)
	c := New()
	sp := installSpy(c)
	homes := []string{def, seat}
	if _, err := c.CollectHomes(homes); err != nil {
		t.Fatal(err)
	}
	opens := sp.opens
	// The default home's sessions directory stops reading for one refresh.
	sessions := filepath.Join(def, "sessions")
	if err := os.Rename(sessions, sessions+".away"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sessions, []byte("not a directory"), 0644); err != nil {
		t.Fatal(err)
	}
	ovs, err := c.CollectHomes(homes)
	if err != nil || len(ovs) != 1 || ovs[0].PID != 200 {
		t.Fatalf("setup: the seat home alone should answer, got err=%v overlays=%d", err, len(ovs))
	}
	if err := os.Remove(sessions); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(sessions+".away", sessions); err != nil {
		t.Fatal(err)
	}
	if ovs, err := c.CollectHomes(homes); err != nil || len(ovs) != 2 {
		t.Fatalf("setup: both homes should answer again, got err=%v overlays=%d", err, len(ovs))
	}
	if sp.opens != opens {
		t.Fatalf("claude-failed-refresh-keeps-the-transcript-cache violated: %d transcripts were opened again after one failed read", sp.opens-opens)
	}
}

// A session that died without cleaning up left pid 200's sidecar in the
// default home. Pid 200 now belongs to a seat process with its own sidecar.
// The seat's directory answers for it; the stale file does not.
func TestCollectHomesBelievesASidecarOnlyInItsProcesssOwnHome(t *testing.T) {
	procRoot, def, seat := t.TempDir(), t.TempDir(), t.TempDir()
	seatSession(t, def, 200, "s-dead", "/home/u/old", "claude-opus-5", 5, 500)
	seatSession(t, def, 100, "s-live", "/home/u/work", "claude-opus-5", 5, 500)
	seatSession(t, seat, 200, "s-seat", "/home/u/work", "deepseek-v4.1-flash", 6.25, 1675)
	procEnv(t, procRoot, 100, "HOME=/home/u")
	procEnv(t, procRoot, 200, "CLAUDE_CONFIG_DIR="+seat)
	c := New()
	homes := c.Homes(procRoot, def, []types.Process{{PID: 100, StartTime: 1, Comm: "claude"}, {PID: 200, StartTime: 1, Comm: "claude"}})
	ovs, err := c.CollectHomes(homes)
	if err != nil {
		t.Fatal(err)
	}
	var for200 []string
	for _, ov := range ovs {
		if ov.PID == 200 {
			for200 = append(for200, ov.SessionID)
		}
	}
	if !reflect.DeepEqual(for200, []string{"s-seat"}) || len(ovs) != 2 {
		t.Fatalf("claude-sidecar-believed-only-in-its-process-home violated: pid 200 answered by %v, %d overlays in all (want s-seat only, 2 in all)", for200, len(ovs))
	}
	// A sidecar whose process Homes never saw still stands.
	seatSession(t, def, 300, "s-unseen", "/home/u/work", "claude-opus-5", 5, 500)
	if ovs, _ := c.CollectHomes(homes); len(ovs) != 3 {
		t.Fatalf("claude-sidecar-of-an-unseen-process-stands violated: %d overlays, want 3", len(ovs))
	}
}
