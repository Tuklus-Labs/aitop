package claude

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Tuklus-Labs/aitop/internal/types"
)

// Values the fixture pair must yield. Sourced from real redacted records, so a
// drift here is a drift against the shape the CLI actually writes.
const (
	fixturePID     = 2890787
	fixtureSession = "aef10889-693e-4768-98d5-26a21d5d6f0c"
	fixtureCWD     = "/home/aegis"
	wantModel      = "claude-fable-5"
	wantTokens     = 115728 // 326 input + 12284 cache_creation + 103118 cache_read
	wantTitle      = "aitop polish and UI refinement"
	wantProject    = "aitop"
	wantOverlayCWD = "/home/aegis/Projects/aitop"
	wantEffort     = "xhigh"
	wantBranch     = "HEAD"
	wantName       = "aegis-48"
	wantStatus     = "idle"
	wantStartedMS  = 1787257499899
	wantUpdatedMS  = 1787260488343
)

func TestCollectReadsPIDSidecar(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "sessions")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	body := `{"pid":3706024,"sessionId":"0eaefa73","cwd":"/home/aegis/Projects/theia","procStart":111,"kind":"interactive","entrypoint":"cli","name":"aegis-75"}`
	if err := os.WriteFile(filepath.Join(dir, "3706024.json"), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	ovs, err := Collect(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(ovs) != 1 || ovs[0].PID != 3706024 || ovs[0].StartTime != 111 {
		t.Fatalf("claude-pid-sidecar join fields violated: %+v", ovs)
	}
	if ovs[0].ProvenName == "Heph" {
		t.Fatalf("claude-sidecar-does-not-prove-Heph violated: %q", ovs[0].ProvenName)
	}
	if ovs[0].Project != "theia" {
		t.Fatalf("claude-project-from-sidecar-cwd violated: %q", ovs[0].Project)
	}
	if ovs[0].CostUSD != nil {
		t.Fatalf("never-invent-cost violated")
	}
}

func TestCollectProcStartString(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "sessions")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	body := `{"pid":"35037","sessionId":"19a35c8c","cwd":"/home/aegis","procStart":"28229"}`
	if err := os.WriteFile(filepath.Join(dir, "35037.json"), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	ovs, err := Collect(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(ovs) != 1 || ovs[0].PID != 35037 || ovs[0].StartTime != 28229 {
		t.Fatalf("claude-procStart-string invariant violated: %+v", ovs)
	}
}

// The whole join, end to end, against the real sidecar and the real transcript
// records: every field the TUI renders for a Claude row.
func TestCollectJoinsTranscriptOntoSidecar(t *testing.T) {
	home := newHome(t)
	writeSidecar(t, home)
	writeTranscript(t, home, readFixture(t))

	ov := collectOne(t, New(), home)

	if ov.PID != fixturePID {
		t.Fatalf("claude-pid-comes-from-sidecar violated: got %d want %d", ov.PID, fixturePID)
	}
	if ov.SessionID != fixtureSession {
		t.Fatalf("claude-sessionid-comes-from-sidecar violated: got %q want %q", ov.SessionID, fixtureSession)
	}
	if ov.Runtime != types.RuntimeClaude {
		t.Fatalf("claude-rows-are-runtime-claude violated: got %q", ov.Runtime)
	}
	if ov.Model != wantModel {
		t.Fatalf("claude-model-comes-from-last-real-assistant violated: got %q want %q", ov.Model, wantModel)
	}
	if ov.TokensUsed == nil {
		t.Fatalf("claude-tokens-are-last-turn-occupancy violated: got nil want %d", wantTokens)
	}
	if *ov.TokensUsed != wantTokens {
		t.Fatalf("claude-tokens-are-last-turn-occupancy violated: got %d want %d (input+cache_creation+cache_read, output excluded)", *ov.TokensUsed, wantTokens)
	}
	if ov.Title != wantTitle {
		t.Fatalf("claude-title-comes-from-ai-title-record violated: got %q want %q", ov.Title, wantTitle)
	}
	if ov.SessionName != wantName {
		t.Fatalf("claude-sidecar-name-is-session-name violated: got %q want %q", ov.SessionName, wantName)
	}
	if ov.ProvenName != "" {
		t.Fatalf("claude-session-name-is-a-label-not-an-identity violated: ProvenName %q", ov.ProvenName)
	}
	if ov.OverlayCWD != wantOverlayCWD {
		t.Fatalf("claude-transcript-cwd-overrides-launch-cwd violated: got %q want %q", ov.OverlayCWD, wantOverlayCWD)
	}
	if ov.Project != wantProject {
		t.Fatalf("claude-project-follows-transcript-cwd violated: got %q want %q", ov.Project, wantProject)
	}
	if ov.Effort != wantEffort {
		t.Fatalf("claude-effort-comes-from-winning-assistant-record violated: got %q want %q", ov.Effort, wantEffort)
	}
	if ov.Branch != wantBranch {
		t.Fatalf("claude-branch-comes-from-transcript violated: got %q want %q", ov.Branch, wantBranch)
	}
	if ov.Status != wantStatus {
		t.Fatalf("claude-status-passes-through-lowercase violated: got %q want %q", ov.Status, wantStatus)
	}
	if !ov.StartedAt.Equal(time.UnixMilli(wantStartedMS)) {
		t.Fatalf("claude-startedAt-is-ms-epoch violated: got %v want %v", ov.StartedAt, time.UnixMilli(wantStartedMS))
	}
	if !ov.UpdatedAt.Equal(time.UnixMilli(wantUpdatedMS)) {
		t.Fatalf("claude-updatedAt-is-ms-epoch violated: got %v want %v", ov.UpdatedAt, time.UnixMilli(wantUpdatedMS))
	}
	if ov.ContextWindow != nil {
		t.Fatalf("unknown-is-absent violated: ContextWindow %d, no claude file carries a window", *ov.ContextWindow)
	}
	if ov.CostUSD != nil {
		t.Fatalf("never-invent-cost violated: CostUSD %v", *ov.CostUSD)
	}
	if ov.ContextFill != nil {
		t.Fatalf("unknown-is-absent violated: ContextFill %v with no window to divide by", *ov.ContextFill)
	}
}

// A refusal or API error writes a "<synthetic>" record with an all-zero usage
// block. Live transcripts really do end on one, and letting it win reports a
// working session as model "<synthetic>" holding zero tokens.
func TestSyntheticAssistantDoesNotClobberRealOne(t *testing.T) {
	lines := fixtureLines(t)
	if len(lines) != 4 {
		t.Fatalf("fixture-shape violated: got %d lines want 4", len(lines))
	}
	real, synth := lines[1], lines[2]

	// Ammunition check: the synthetic record must really be a parseable
	// assistant record naming <synthetic>, or this test proves nothing.
	var probe struct {
		Type    string `json:"type"`
		Message struct {
			Model string `json:"model"`
		} `json:"message"`
	}
	if json.Unmarshal(synth, &probe) != nil || probe.Type != "assistant" || probe.Message.Model != syntheticModel {
		t.Fatalf("synthetic-fixture-must-be-live-ammunition violated: type %q model %q", probe.Type, probe.Message.Model)
	}

	home := newHome(t)
	writeSidecar(t, home)
	writeTranscript(t, home, bytes.Join([][]byte{real, synth, nil}, []byte("\n")))

	ov := collectOne(t, New(), home)
	if ov.Model != wantModel {
		t.Fatalf("claude-synthetic-records-never-win-the-model violated: got %q want %q", ov.Model, wantModel)
	}
	if ov.TokensUsed == nil || *ov.TokensUsed != wantTokens {
		t.Fatalf("claude-synthetic-records-never-zero-the-tokens violated: got %v want %d", derefTokens(ov.TokensUsed), wantTokens)
	}
}

// Transcripts run to many MB. We read the last tailBytes only, the window opens
// mid-record, and that first partial line must be thrown away.
//
// The fixture is laid out so the window opens exactly on the first byte of a
// poison ai-title record embedded mid-line, and so that NO other ai-title record
// survives into the window. Fields are last-wins, so a poison at the head of the
// window is only detectable when nothing later overwrites it: keep the discard
// and the title is empty, drop the discard and the poison is the title.
func TestTailWindowDiscardsPartialFirstLine(t *testing.T) {
	poison := `{"type":"ai-title","aiTitle":"PARTIAL LINE POISON"}`
	if !json.Valid([]byte(poison)) {
		t.Fatalf("planted-poison-must-be-live-ammunition violated: the straddled fragment does not parse, so a missing discard would be invisible")
	}
	headPoison := `{"type":"ai-title","aiTitle":"HEAD POISON BEFORE WINDOW"}` + "\n"
	const straddle = 4096

	// Everything but the real ai-title record: the poison must be the only
	// title anywhere the parser can reach.
	var bodyBuf bytes.Buffer
	for _, ln := range fixtureLines(t) {
		if bytes.Contains(ln, []byte(`"type":"ai-title"`)) {
			continue
		}
		bodyBuf.Write(ln)
		bodyBuf.WriteByte('\n')
	}
	body := bodyBuf.Bytes()
	if bytes.Contains(body, []byte("ai-title")) {
		t.Fatalf("tail-fixture-carries-no-title-of-its-own violated: a real ai-title in the window would mask the poison")
	}
	want := tailBytes - len(poison) - 1
	fillerLen := want - len(body) - 1
	if fillerLen < 16 {
		t.Fatalf("tail-window-fixture-must-fit violated: filler length %d", fillerLen)
	}
	const fillerWrap = `{"pad":""}`
	filler := `{"pad":"` + strings.Repeat("x", fillerLen-len(fillerWrap)) + `"}`
	if len(filler) != fillerLen {
		t.Fatalf("tail-window-fixture-must-fit violated: filler %d want %d", len(filler), fillerLen)
	}

	var buf bytes.Buffer
	buf.WriteString(headPoison)
	buf.WriteString(strings.Repeat("Z", straddle))
	buf.WriteString(poison)
	buf.WriteByte('\n')
	buf.WriteString(filler)
	buf.WriteByte('\n')
	buf.Write(body)
	data := buf.Bytes()

	poisonAt := int64(len(headPoison) + straddle)
	if int64(len(data))-tailBytes != poisonAt {
		t.Fatalf("tail-window-opens-on-the-poison violated: window opens at %d, poison starts at %d", int64(len(data))-tailBytes, poisonAt)
	}

	home := newHome(t)
	writeSidecar(t, home)
	writeTranscript(t, home, data)

	c := New()
	sp := installSpy(c)
	ov := collectOne(t, c, home)

	// Last-turn fields come from the tail window; lifetime usage needs one
	// full pass the first time a transcript is seen, and only the appended
	// bytes after that (asserted in TestLifetimeUsageIsIncremental).
	if sp.read > int64(len(data))+tailBytes {
		t.Fatalf("claude-first-parse-is-one-pass-plus-tail violated: read %d bytes of a %d byte transcript, cap is %d", sp.read, len(data), int64(len(data))+tailBytes)
	}
	if ov.Title != "" {
		t.Fatalf("claude-discards-the-partial-first-line violated: got title %q, a record straddling the window edge was parsed as if it were whole", ov.Title)
	}
	if ov.Model != wantModel {
		t.Fatalf("claude-tail-still-parses-the-real-records violated: got %q want %q", ov.Model, wantModel)
	}
	if ov.TokensUsed == nil || *ov.TokensUsed != wantTokens {
		t.Fatalf("claude-tail-still-parses-the-real-records violated: tokens %v want %d", derefTokens(ov.TokensUsed), wantTokens)
	}
	if ov.OverlayCWD != wantOverlayCWD {
		t.Fatalf("claude-tail-still-parses-the-real-records violated: cwd %q want %q", ov.OverlayCWD, wantOverlayCWD)
	}
}

// Left join: a session with no transcript on disk is a row with absent fields,
// never a dropped row.
func TestMissingTranscriptStillYieldsSidecarOverlay(t *testing.T) {
	home := newHome(t)
	writeSidecar(t, home)

	ov := collectOne(t, New(), home)
	if ov.PID != fixturePID || ov.SessionName != wantName || ov.Status != wantStatus {
		t.Fatalf("claude-missing-transcript-is-absence-not-a-dropped-row violated: %+v", ov)
	}
	if ov.Model != "" {
		t.Fatalf("unknown-is-absent violated: model %q with no transcript on disk", ov.Model)
	}
	if ov.TokensUsed != nil {
		t.Fatalf("unknown-is-absent violated: tokens %d with no transcript on disk", *ov.TokensUsed)
	}
	if ov.Title != "" {
		t.Fatalf("claude-title-comes-from-ai-title-record violated: got %q with no transcript on disk", ov.Title)
	}
	if ov.OverlayCWD != fixtureCWD || ov.Project != "~" {
		t.Fatalf("claude-falls-back-to-sidecar-cwd violated: cwd %q project %q", ov.OverlayCWD, ov.Project)
	}
}

// An unreadable transcript is the same story as a missing one.
func TestUnreadableTranscriptStillYieldsSidecarOverlay(t *testing.T) {
	home := newHome(t)
	writeSidecar(t, home)
	// A directory where the .jsonl should be: open succeeds on Linux, reads do not.
	dir := filepath.Join(home, "projects", EncodeProjectDir(fixtureCWD), fixtureSession+".jsonl")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	ov := collectOne(t, New(), home)
	if ov.PID != fixturePID || ov.SessionName != wantName {
		t.Fatalf("claude-unreadable-transcript-is-absence-not-a-dropped-row violated: %+v", ov)
	}
	if ov.Model != "" || ov.TokensUsed != nil {
		t.Fatalf("unknown-is-absent violated: model %q tokens %v from an unreadable transcript", ov.Model, derefTokens(ov.TokensUsed))
	}
}

func TestEncodeProjectDir(t *testing.T) {
	cases := []struct{ cwd, want string }{
		{"/home/aegis", "-home-aegis"},
		{"/home/aegis/.config/superpowers/worktrees/parlor", "-home-aegis--config-superpowers-worktrees-parlor"},
		{"/home/aegis/.grok/sessions/%2Fhome%2Faegis", "-home-aegis--grok-sessions--2Fhome-2Faegis"},
	}
	for _, tc := range cases {
		if got := EncodeProjectDir(tc.cwd); got != tc.want {
			t.Fatalf("claude-project-dir-encoding violated: %q -> %q want %q", tc.cwd, got, tc.want)
		}
	}
}

// The collector runs about once a second. An unchanged transcript must not be
// reopened, and a changed one must be.
func TestTranscriptCacheReparsesOnlyOnChange(t *testing.T) {
	home := newHome(t)
	writeSidecar(t, home)
	path := writeTranscript(t, home, readFixture(t))

	c := New()
	sp := installSpy(c)

	first := collectOne(t, c, home)
	if sp.opens != 1 {
		t.Fatalf("claude-transcript-is-opened-once-per-parse violated: opens %d want 1", sp.opens)
	}
	second := collectOne(t, c, home)
	if sp.opens != 1 {
		t.Fatalf("claude-cache-serves-unchanged-transcripts violated: opens %d want 1 after a second collect with no file change", sp.opens)
	}
	if second.Title != first.Title || second.Model != first.Model {
		t.Fatalf("claude-cache-returns-the-same-parse violated: %q/%q then %q/%q", first.Title, first.Model, second.Title, second.Model)
	}
	if first.TokensUsed == nil || second.TokensUsed == nil || *first.TokensUsed != *second.TokensUsed {
		t.Fatalf("claude-cache-returns-the-same-parse violated: tokens %v then %v", derefTokens(first.TokensUsed), derefTokens(second.TokensUsed))
	}
	if first.TokensUsed == second.TokensUsed {
		t.Fatalf("claude-cache-hands-out-fresh-pointers violated: two rows share one *int64, a write through one would rewrite the other")
	}

	appendLine(t, path, `{"type":"ai-title","aiTitle":"second title after append"}`)

	third := collectOne(t, c, home)
	if sp.opens != 2 {
		t.Fatalf("claude-cache-reparses-changed-transcripts violated: opens %d want 2 after the file grew", sp.opens)
	}
	if third.Title != "second title after append" {
		t.Fatalf("claude-cache-reparses-changed-transcripts violated: title %q want %q", third.Title, "second title after append")
	}
}

// No file here carries a context window. A model name that advertises 1M is
// still not a measurement.
func TestContextWindowStaysNilForBracketedModel(t *testing.T) {
	orig := readFixture(t)
	swapped := bytes.ReplaceAll(orig, []byte(`"model": "claude-fable-5"`), []byte(`"model": "claude-opus-5[1m]"`))
	if bytes.Equal(orig, swapped) {
		t.Fatalf("fixture-swap-must-bite violated: model string not found in the fixture, the test would pass on the wrong record")
	}

	home := newHome(t)
	writeSidecar(t, home)
	writeTranscript(t, home, swapped)

	ov := collectOne(t, New(), home)
	if ov.Model != "claude-opus-5[1m]" {
		t.Fatalf("claude-model-is-passed-through-verbatim violated: got %q", ov.Model)
	}
	if ov.ContextWindow != nil {
		t.Fatalf("no-window-is-inferred-from-a-model-name violated: ContextWindow %d", *ov.ContextWindow)
	}
	if ov.ContextFill != nil {
		t.Fatalf("no-window-is-inferred-from-a-model-name violated: ContextFill %v", *ov.ContextFill)
	}
	if ov.CostUSD != nil {
		t.Fatalf("never-invent-cost violated: CostUSD %v", *ov.CostUSD)
	}
}

// A torn final write is the normal state of a transcript being appended to.
func TestMalformedLinesAreSkippedNotFatal(t *testing.T) {
	body := readFixture(t)
	body = append(body, []byte("this is not json at all\n")...)
	body = append(body, []byte(`{"type":"assistant","message":{"model":"claude-torn-`)...)

	home := newHome(t)
	writeSidecar(t, home)
	writeTranscript(t, home, body)

	ov := collectOne(t, New(), home)
	if ov.Model != wantModel {
		t.Fatalf("claude-torn-lines-are-skipped-not-fatal violated: model %q want %q", ov.Model, wantModel)
	}
	if ov.Title != wantTitle {
		t.Fatalf("claude-torn-lines-are-skipped-not-fatal violated: title %q want %q", ov.Title, wantTitle)
	}
	if ov.TokensUsed == nil || *ov.TokensUsed != wantTokens {
		t.Fatalf("claude-torn-lines-are-skipped-not-fatal violated: tokens %v want %d", derefTokens(ov.TokensUsed), wantTokens)
	}
}

// The live sessions dir holds <pid>.key beside every <pid>.json.
func TestSessionKeyFilesAreNotSessions(t *testing.T) {
	home := newHome(t)
	writeSidecar(t, home)
	key := filepath.Join(home, "sessions", "2890787.69288170cf99a2bd0e74a7a0e7152cf8b9c3d880e904e454fb18eed33c94b046.key")
	if err := os.WriteFile(key, []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	ovs, err := New().Collect(home)
	if err != nil {
		t.Fatalf("claude-collect-survives-a-live-sessions-dir violated: %v", err)
	}
	if len(ovs) != 1 {
		t.Fatalf("claude-only-json-sidecars-are-sessions violated: got %d rows, want 1: %+v", len(ovs), ovs)
	}
}

// The fixtures are verbatim production captures, but a capture cannot prove the
// path encoding still finds files on a live tree. This runs the collector
// against the real ~/.claude when there is one. The canary: if there are live
// sessions and not one of them resolved a transcript, the collector has gone
// blind, and blind looks exactly like a quiet machine.
func TestLiveClaudeHomeCanary(t *testing.T) {
	home := filepath.Join(liveHome, ".claude")
	if _, err := os.Stat(filepath.Join(home, "sessions")); err != nil {
		t.Skipf("no live sessions dir at %s: live canary not run (this is a skip, not a pass)", filepath.Join(home, "sessions"))
	}
	ovs, err := New().Collect(home)
	if err != nil {
		t.Fatalf("claude-collect-survives-the-live-tree violated: %v", err)
	}
	if len(ovs) == 0 {
		t.Skip("live sessions dir holds no sidecars: live canary not run (this is a skip, not a pass)")
	}
	withTranscript := 0
	for _, ov := range ovs {
		if ov.Model == syntheticModel {
			t.Fatalf("claude-synthetic-records-never-win-the-model violated on live data: pid %d session %q", ov.PID, ov.SessionID)
		}
		if ov.TokensUsed != nil && *ov.TokensUsed <= 0 {
			t.Fatalf("claude-tokens-are-last-turn-occupancy violated on live data: pid %d tokens %d", ov.PID, *ov.TokensUsed)
		}
		if ov.ContextWindow != nil {
			t.Fatalf("unknown-is-absent violated on live data: pid %d ContextWindow %d", ov.PID, *ov.ContextWindow)
		}
		if ov.Model != "" {
			withTranscript++
		}
	}
	if withTranscript == 0 {
		t.Errorf("live-transcript-canary violated: %d live sidecars and not one resolved a transcript; the project-dir encoding or the tail parse has gone blind", len(ovs))
	}
	t.Logf("live canary: %d sidecars, %d resolved a transcript", len(ovs), withTranscript)
}

// ---- helpers ----

type readSpy struct {
	opens int
	read  int64
}

type countingFile struct {
	transcriptFile
	sp *readSpy
}

func (f *countingFile) Read(p []byte) (int, error) {
	n, err := f.transcriptFile.Read(p)
	f.sp.read += int64(n)
	return n, err
}

func installSpy(c *Collector) *readSpy {
	sp := &readSpy{}
	c.openFn = func(path string) (transcriptFile, error) {
		f, err := openOS(path)
		if err != nil {
			return nil, err
		}
		sp.opens++
		return &countingFile{transcriptFile: f, sp: sp}, nil
	}
	return sp
}

func newHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0755); err != nil {
		t.Fatal(err)
	}
	return home
}

func writeSidecar(t *testing.T, home string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "sidecar.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "sessions", "2890787.json"), raw, 0644); err != nil {
		t.Fatal(err)
	}
}

func writeTranscript(t *testing.T, home string, body []byte) string {
	t.Helper()
	dir := filepath.Join(home, "projects", EncodeProjectDir(fixtureCWD))
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, fixtureSession+".jsonl")
	if err := os.WriteFile(path, body, 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

func appendLine(t *testing.T, path, line string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(line + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func readFixture(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "transcript.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) == 0 || raw[len(raw)-1] != '\n' {
		t.Fatalf("fixture-transcript-ends-with-a-newline violated: byte math in the tail test depends on it")
	}
	return raw
}

func fixtureLines(t *testing.T) [][]byte {
	t.Helper()
	return bytes.Split(bytes.TrimRight(readFixture(t), "\n"), []byte("\n"))
}

func collectOne(t *testing.T, c *Collector, home string) types.Overlay {
	t.Helper()
	ovs, err := c.Collect(home)
	if err != nil {
		t.Fatalf("claude-collect-does-not-error-on-a-well-formed-home violated: %v", err)
	}
	if len(ovs) != 1 {
		t.Fatalf("claude-one-row-per-sidecar violated: got %d rows want 1: %+v", len(ovs), ovs)
	}
	return ovs[0]
}

func derefTokens(p *int64) any {
	if p == nil {
		return "nil"
	}
	return *p
}

// A 200 KB tool result can fill the whole first window after the partial-line
// discard. The parse must widen rather than report a live session with no
// model; and the widening must not cost a second open.
func TestTailWidensPastAGiantToolResult(t *testing.T) {
	assistant := `{"type":"assistant","message":{"model":"claude-fable-5","usage":{"input_tokens":1,"cache_creation_input_tokens":2,"cache_read_input_tokens":3}},"cwd":"/home/aegis/Projects/aitop"}` + "\n"
	giant := `{"type":"attachment","blob":"` + strings.Repeat("x", tailBytes+1000) + `"}` + "\n"
	data := []byte(assistant + giant + `{"type":"user","cwd":"/home/aegis/Projects/aitop"}` + "\n")
	path := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
	c := New()
	sp := installSpy(c)
	tr, ok := c.transcript(path)
	if !ok || tr.model != "claude-fable-5" || !tr.hasTokens || tr.tokens != 6 {
		t.Fatalf("claude-tail-widens-past-giant-line violated: ok=%v model=%q tokens=%d", ok, tr.model, tr.tokens)
	}
	if sp.opens != 1 {
		t.Fatalf("claude-widening-reuses-the-open-handle violated: opens=%d", sp.opens)
	}
}

// Append-only growth must never blank a value the previous parse saw.
func TestReparseKeepsKnownModelWhenWindowHoldsOnlyToolOutput(t *testing.T) {
	assistant := `{"type":"assistant","message":{"model":"claude-opus-5","usage":{"input_tokens":10,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}` + "\n"
	path := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(path, []byte(assistant), 0644); err != nil {
		t.Fatal(err)
	}
	c := New()
	sp := installSpy(c)
	if tr, _ := c.transcript(path); tr.model != "claude-opus-5" {
		t.Fatalf("setup: model %q", tr.model)
	}
	// Grow past maxTail with tool output only.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"type":"attachment","blob":"` + strings.Repeat("y", maxTail+100) + `"}` + "\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	tr, ok := c.transcript(path)
	if sp.opens != 2 {
		t.Fatalf("claude-grown-transcript-is-reparsed violated: opens=%d", sp.opens)
	}
	if !ok || tr.model != "claude-opus-5" || !tr.hasTokens || tr.tokens != 10 {
		t.Fatalf("claude-reparse-keeps-known-values violated: ok=%v model=%q tokens=%d hasTokens=%v", ok, tr.model, tr.tokens, tr.hasTokens)
	}
}

// One line over maxLine is skipped; the records after it still count.
func TestOversizedLineIsSkippedNotFatal(t *testing.T) {
	var tr transcript
	data := []byte(`{"type":"attachment","blob":"` + strings.Repeat("z", maxLine+10) + `"}` + "\n" +
		`{"type":"ai-title","aiTitle":"after the giant"}` + "\n")
	scan(data, &tr)
	if tr.title != "after the giant" {
		t.Fatalf("claude-scan-survives-oversized-line violated: title=%q", tr.title)
	}
}

// Claude Code writes one line per content block, each carrying the same
// message id and the same usage. Lifetime totals count a message once.
func TestLifetimeUsageDedupesByMessageID(t *testing.T) {
	line := func(id string, in, cw, cr, out int64) string {
		return `{"type":"assistant","message":{"id":"` + id + `","model":"claude-fable-5","usage":{"input_tokens":` + itoa(in) + `,"cache_creation_input_tokens":` + itoa(cw) + `,"cache_read_input_tokens":` + itoa(cr) + `,"output_tokens":` + itoa(out) + `}}}` + "\n"
	}
	data := line("msg_a", 100, 10, 1000, 50) + line("msg_a", 100, 10, 1000, 50) + line("msg_a", 100, 10, 1000, 50) +
		`{"type":"assistant","message":{"id":"msg_syn","model":"<synthetic>","usage":{"input_tokens":999,"output_tokens":999}}}` + "\n" +
		line("msg_b", 7, 0, 3, 2)
	path := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(path, []byte(data), 0644); err != nil {
		t.Fatal(err)
	}
	c := New()
	installSpy(c)
	tr, ok := c.transcript(path)
	if !ok || !tr.usage.Known {
		t.Fatalf("claude-lifetime-usage-known violated: ok=%v known=%v", ok, tr.usage.Known)
	}
	want := types.Usage{Input: 107, CacheWrite: 10, CacheRead: 1003, Output: 52, Known: true}
	if tr.usage != want {
		t.Fatalf("claude-lifetime-usage-dedupes-by-message-id violated: got %+v want %+v (three lines of msg_a count once, synthetic skipped)", tr.usage, want)
	}
}

func TestLifetimeUsageIsIncremental(t *testing.T) {
	first := `{"type":"assistant","message":{"id":"msg_1","model":"claude-opus-5","usage":{"input_tokens":10,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":5}}}` + "\n"
	path := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(path, []byte(first), 0644); err != nil {
		t.Fatal(err)
	}
	c := New()
	sp := installSpy(c)
	if tr, _ := c.transcript(path); tr.usage.Output != 5 {
		t.Fatalf("setup: usage %+v", tr.usage)
	}
	before := sp.read
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	appended := `{"type":"assistant","message":{"id":"msg_2","model":"claude-opus-5","usage":{"input_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":7}}}` + "\n" +
		`{"type":"assistant","message":{"id":"msg_3","model":"claude-opus-5","usage":{"input_tokens":1,"output_tokens":1` // torn: no closing, no newline
	if _, err := f.WriteString(appended); err != nil {
		t.Fatal(err)
	}
	f.Close()
	tr, _ := c.transcript(path)
	if tr.usage.Output != 12 || tr.usage.Input != 11 {
		t.Fatalf("claude-lifetime-usage-counts-appended-complete-lines violated: %+v (msg_2 counted, torn msg_3 not)", tr.usage)
	}
	if got := sp.read - before; got > int64(len(appended))+int64(len(first))+tailBytes {
		t.Fatalf("claude-reparse-reads-only-appended-plus-tail violated: read %d bytes for %d appended", got, len(appended))
	}
	// The torn line completes; it counts exactly once.
	f, _ = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0644)
	f.WriteString(`}}}` + "\n")
	f.Close()
	tr, _ = c.transcript(path)
	if tr.usage.Output != 13 || tr.usage.Input != 12 {
		t.Fatalf("claude-torn-line-counts-once-when-completed violated: %+v", tr.usage)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// Call-rate fixtures. Shapes follow what CLI 2.1.330 to 2.1.336 writes: an
// "api-request" record when the request leaves, then one "assistant" line per
// content block, each naming that record in requestRef.
var rateBase = time.Date(2026, 12, 5, 4, 0, 0, 0, time.UTC)

func stamp(sec float64) string {
	return rateBase.Add(time.Duration(math.Round(sec*1000)) * time.Millisecond).Format("2006-01-02T15:04:05.000Z")
}

func reqLine(id string, sec float64) string {
	return `{"type":"api-request","sessionId":"s","id":"` + id + `","timestamp":"` + stamp(sec) + `","querySource":"sdk"}` + "\n"
}

func replyLine(msg, ref string, sec float64, out int64) string {
	return `{"type":"assistant","timestamp":"` + stamp(sec) + `","requestRef":"` + ref + `","message":{"id":"` + msg +
		`","model":"claude-opus-5","usage":{"input_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":` + itoa(out) + `}}}` + "\n"
}

func rateOf(t *testing.T, c *Collector, path string) (float64, bool) {
	t.Helper()
	tr, ok := c.transcript(path)
	if !ok {
		t.Fatalf("setup: transcript %s unreadable", path)
	}
	return tr.rate, tr.hasRate
}

func rateTranscript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

func appendTranscript(t *testing.T, path, body string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(body); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// msg_a: sent 0 s, blocks land at 4 s and 6 s, 300 tokens: a 6 s call.
// msg_b: sent 7 s, lands at 11 s, 100 tokens: a 4 s call.
// Pooled 400/10 = 40. Every wrong reading lands elsewhere: mean of per-call
// rates 37.5, ending msg_a at its first block 50, starting msg_b at the tool
// result (6.5 s) 38.1, counting msg_a's usage once per line 70.
func TestCallRatePoolsRepliesAgainstTheirRequests(t *testing.T) {
	body := reqLine("r1", 0) +
		replyLine("msg_a", "r1", 4, 300) +
		`{"type":"user","timestamp":"` + stamp(4.5) + `","message":{"role":"user","content":[{"type":"tool_result"}]}}` + "\n" +
		replyLine("msg_a", "r1", 6, 300) +
		`{"type":"user","timestamp":"` + stamp(6.5) + `","message":{"role":"user","content":[{"type":"tool_result"}]}}` + "\n" +
		reqLine("r2", 7) +
		// Decoys that pass the byte prefilter and must be dropped by record
		// type: each reuses r2's id with a later time, which would shorten
		// msg_b's call if it were taken for a request.
		`{"type":"api-request-blob","id":"r2","timestamp":"` + stamp(10.5) + `","kind":"api-request"}` + "\n" +
		`{"type":"user","id":"r2","timestamp":"` + stamp(10.6) + `","note":"api-request","role":"assistant"}` + "\n" +
		replyLine("msg_b", "r2", 11, 100)
	c := New()
	path := rateTranscript(t, body)
	got, ok := rateOf(t, c, path)
	if !ok || got < 39.999 || got > 40.001 {
		t.Fatalf("claude-call-rate-is-pooled-request-to-last-block violated: got %v (known=%v) want 40", got, ok)
	}
	c.mu.Lock()
	open := len(c.cache[path].life.reqs)
	c.mu.Unlock()
	if open != 0 {
		t.Fatalf("claude-answered-request-is-closed violated: %d requests still open after both were answered", open)
	}
	var ov types.Overlay
	applyTranscript(&ov, transcript{rate: got, hasRate: ok})
	if ov.TokPerSec == nil || *ov.TokPerSec != got {
		t.Fatalf("claude-call-rate-reaches-overlay violated: %v", ov.TokPerSec)
	}
}

// A reply whose request record is missing has no known start. The rate stays
// unknown; it is never estimated from the record that happens to sit before it.
func TestCallRateUnknownWithoutRequestRecord(t *testing.T) {
	body := `{"type":"user","timestamp":"` + stamp(0) + `","message":{"role":"user","content":"hi"}}` + "\n" +
		replyLine("msg_a", "gone", 5, 500) +
		`{"type":"assistant","timestamp":"` + stamp(9) + `","message":{"id":"msg_b","model":"claude-opus-5","usage":{"input_tokens":1,"output_tokens":90}}}` + "\n"
	c := New()
	if got, ok := rateOf(t, c, rateTranscript(t, body)); ok {
		t.Fatalf("claude-call-rate-never-guesses-a-start violated: got %v", got)
	}
	var ov types.Overlay
	applyTranscript(&ov, transcript{})
	if ov.TokPerSec != nil {
		t.Fatalf("claude-unknown-rate-is-nil violated: %v", *ov.TokPerSec)
	}
}

// Refusals and API errors are written by the CLI as "<synthetic>" replies with
// zero usage. One must not become a zero-token call that drags the rate down.
func TestCallRateIgnoresSyntheticReplies(t *testing.T) {
	body := reqLine("r1", 0) + replyLine("msg_a", "r1", 5, 500) +
		reqLine("r2", 6) +
		`{"type":"assistant","timestamp":"` + stamp(26) + `","requestRef":"r2","message":{"id":"msg_syn","model":"<synthetic>","usage":{"input_tokens":0,"output_tokens":0}}}` + "\n"
	c := New()
	got, ok := rateOf(t, c, rateTranscript(t, body))
	if !ok || got < 99.999 || got > 100.001 {
		t.Fatalf("claude-call-rate-skips-synthetic violated: got %v (known=%v) want 100", got, ok)
	}
}

// The second parse reads only appended bytes, so the timing state has to
// survive between parses: a block that lands later extends its own call, and
// a request seen in one parse is answered in the next.
func TestCallRateIsIncremental(t *testing.T) {
	path := rateTranscript(t, reqLine("r1", 0)+replyLine("msg_a", "r1", 2, 100))
	c := New()
	if got, ok := rateOf(t, c, path); !ok || got < 49.999 || got > 50.001 {
		t.Fatalf("setup: got %v (known=%v) want 50", got, ok)
	}
	// msg_a's last block lands at 4 s (100 tokens over 4 s), and r2 leaves.
	appendTranscript(t, path, replyLine("msg_a", "r1", 4, 100)+reqLine("r2", 10))
	if got, ok := rateOf(t, c, path); !ok || got < 24.999 || got > 25.001 {
		t.Fatalf("claude-call-rate-later-block-extends-its-call violated: got %v (known=%v) want 25", got, ok)
	}
	// r2 is answered in a third parse: 6 s, 500 tokens. Pooled 600/10 = 60.
	appendTranscript(t, path, replyLine("msg_b", "r2", 16, 500))
	if got, ok := rateOf(t, c, path); !ok || got < 59.999 || got > 60.001 {
		t.Fatalf("claude-call-rate-request-survives-between-parses violated: got %v (known=%v) want 60", got, ok)
	}
}

// Two slow calls, then twelve fast ones. Only the newest ten are pooled.
func TestCallRateKeepsOnlyTheNewestCalls(t *testing.T) {
	body := reqLine("old1", 0) + replyLine("msg_old1", "old1", 100, 100) +
		reqLine("old2", 100) + replyLine("msg_old2", "old2", 200, 100)
	for i := 0; i < 12; i++ {
		at := 1000 + float64(i)*2
		n := itoa(int64(i))
		body += reqLine("r"+n, at) + replyLine("msg_"+n, "r"+n, at+1, 200)
	}
	c := New()
	got, ok := rateOf(t, c, rateTranscript(t, body))
	if !ok || got < 199.999 || got > 200.001 {
		t.Fatalf("claude-call-rate-window-is-newest-ten violated: got %v (known=%v) want 200", got, ok)
	}
	c.mu.Lock()
	n := 0
	for _, e := range c.cache {
		n = len(e.life.calls)
	}
	c.mu.Unlock()
	if n != 10 {
		t.Fatalf("claude-call-rate-state-is-bounded violated: %d calls kept", n)
	}
}

// Requests that never get a reply in the transcript must not pile up.
func TestCallRateOpenRequestsAreBounded(t *testing.T) {
	var body string
	for i := 0; i < maxOpenReqs*3; i++ {
		body += reqLine("orphan"+itoa(int64(i)), float64(i))
	}
	last := float64(maxOpenReqs * 3)
	body += reqLine("live", last) + replyLine("msg_a", "live", last+2, 100)
	c := New()
	path := rateTranscript(t, body)
	got, ok := rateOf(t, c, path)
	if !ok || got < 49.999 || got > 50.001 {
		t.Fatalf("claude-call-rate-newest-request-survives-eviction violated: got %v (known=%v) want 50", got, ok)
	}
	c.mu.Lock()
	open := len(c.cache[path].life.reqs)
	c.mu.Unlock()
	if open > maxOpenReqs {
		t.Fatalf("claude-open-requests-are-bounded violated: %d open, cap %d", open, maxOpenReqs)
	}
}
