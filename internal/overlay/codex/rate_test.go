package codex

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Rollout shapes follow codex-cli 0.174.0: every record carries a top-level
// timestamp, a call ends in a token_usage_record, and the step that held it
// closes with a token_count event after its tool output.
var rateBase = time.Date(2026, 12, 5, 4, 0, 0, 0, time.UTC)

func at(sec float64) string {
	return rateBase.Add(time.Duration(math.Round(sec*1000)) * time.Millisecond).Format("2006-01-02T15:04:05.000Z")
}

func ev(sec float64, kind string) string {
	return `{"timestamp":"` + at(sec) + `","type":"event_msg","payload":{"type":"` + kind + `"}}` + "\n"
}

func rec(sec float64, kind string) string {
	return `{"timestamp":"` + at(sec) + `","type":"` + kind + `","payload":{"model":"gpt-6.1-sol"}}` + "\n"
}

func item(sec float64, kind string) string {
	return `{"timestamp":"` + at(sec) + `","type":"response_item","payload":{"type":"` + kind + `"}}` + "\n"
}

func usage(sec float64, out int64) string {
	return `{"timestamp":"` + at(sec) + `","type":"token_usage_record","payload":{"model":"gpt-6.1-sol","usage":{"input_tokens":1000,"output_tokens":` +
		strconv.FormatInt(out, 10) + `,"reasoning_output_tokens":10}}}` + "\n"
}

// head keeps the timed calls beyond the metadata head read.
func head() string { return headFor("01abc") }

func headFor(session string) string {
	meta := `{"timestamp":"` + at(-100) + `","type":"session_meta","payload":{"session_id":"` + session + `","cwd":"/home/example/Projects/sample"}}` + "\n"
	pad := `{"timestamp":"` + at(-99) + `","type":"event_msg","payload":{"type":"noise","pad":"` + strings.Repeat("x", headBytes) + `"}}` + "\n"
	return meta + pad + ev(-98, "noise")
}

func writeRollout(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rollout-2026-12-05T04-00-00-01abc.jsonl")
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

func appendRollout(t *testing.T, path, body string) {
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

func collectRate(t *testing.T, c *Collector, path string) *float64 {
	t.Helper()
	ovs, err := c.Collect("", map[int32][]string{42: {path}})
	if err != nil || len(ovs) != 1 {
		t.Fatalf("setup: collect err=%v n=%d", err, len(ovs))
	}
	return ovs[0].TokPerSec
}

func wantRate(t *testing.T, rule string, got *float64, want float64) {
	t.Helper()
	if got == nil || *got < want-0.001 || *got > want+0.001 {
		v := "nil"
		if got != nil {
			v = strconv.FormatFloat(*got, 'f', 3, 64)
		}
		t.Fatalf("%s violated: got %s want %.3f", rule, v, want)
	}
}

func kept(c *Collector, path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.rates[path].calls)
}

func TestCodexRateIncludesShortRollouts(t *testing.T) {
	body := rec(-1, "session_meta") + ev(0, "task_started") + usage(4, 400)
	if len(body) >= headBytes {
		t.Fatalf("setup: short rollout is %d bytes, must fit inside the %d-byte head", len(body), headBytes)
	}
	path := writeRollout(t, body)
	c := New()
	wantRate(t, "codex-call-inside-the-head-counts", collectRate(t, c, path), 100)
	wantRate(t, "codex-head-call-is-stable-on-refresh", collectRate(t, c, path), 100)
	appendRollout(t, path, ev(5, "token_count")+usage(9, 200))
	wantRate(t, "codex-appended-head-call-joins-the-pool", collectRate(t, c, path), 75)
	if n := kept(c, path); n != 2 {
		t.Fatalf("codex-head-calls-count-once violated: %d calls kept, want 2", n)
	}
}

func TestCodexRateReadsAUsageRecordAcrossTheHeadBoundary(t *testing.T) {
	prefix := rec(-1, "session_meta") + ev(0, "task_started") + usage(4, 400) + ev(5, "token_count")
	open, close := `{"type":"event_msg","payload":{"type":"noise","pad":"`, `"}}`+"\n"
	next := usage(9, 200)
	padding := headBytes - len(prefix) - len(open) - len(close) - len(next)/2
	body := prefix + open + strings.Repeat("x", padding) + close + next
	path := writeRollout(t, body)
	c := New()
	wantRate(t, "codex-call-spanning-head-and-tail-counts", collectRate(t, c, path), 75)
	wantRate(t, "codex-spanning-call-is-stable-on-refresh", collectRate(t, c, path), 75)
	if n := kept(c, path); n != 2 {
		t.Fatalf("codex-head-and-tail-calls-count-once violated: %d calls kept, want 2", n)
	}
}

func TestCodexRateIncludesHeadCallsWhenTheTailHasAGap(t *testing.T) {
	body := rec(-1, "session_meta") + ev(0, "task_started") + usage(2, 200) +
		`{"type":"event_msg","payload":{"type":"noise","pad":"` + strings.Repeat("x", tailBytes+headBytes) + `"}}` + "\n" +
		ev(10, "token_count") + usage(14, 200)
	path := writeRollout(t, body)
	c := New()
	wantRate(t, "codex-head-call-survives-a-bounded-read-gap", collectRate(t, c, path), 400.0/6.0)
	wantRate(t, "codex-gapped-read-is-stable-on-refresh", collectRate(t, c, path), 400.0/6.0)
	if n := kept(c, path); n != 2 {
		t.Fatalf("codex-gapped-head-and-tail-calls-count-once violated: %d calls kept, want 2", n)
	}
}

// Call 1: the turn opens at 0 s (task_started) and 1 s (turn_context), the
// reply ends at 6 s with 250 tokens: 5 s from the later marker.
// Call 2: the step closes at 8 s (token_count, after a 2 s tool run), the
// reply ends at 12 s with 150 tokens: 4 s.
// Pooled 400/9 = 44.444. Wrong readings land elsewhere: starting call 1 at
// task_started 40.0, starting call 2 at call 1's usage record 36.36, starting
// either at a tool output above 100.
func TestCodexRateRunsFromStepMarkerToUsageRecord(t *testing.T) {
	body := head() +
		ev(0, "task_started") + rec(1, "turn_context") +
		item(4, "reasoning") + item(5.5, "custom_tool_call") + item(5.9, "custom_tool_call_output") +
		usage(6, 250) +
		item(7.9, "custom_tool_call_output") + ev(8, "token_count") +
		item(10, "reasoning") + item(11.95, "function_call_output") +
		usage(12, 150) +
		// A usage record with no marker since the last one has no known start.
		usage(12.5, 99999) +
		ev(12.6, "token_count")
	c := New()
	path := writeRollout(t, body)
	wantRate(t, "codex-call-rate-is-marker-to-usage-record", collectRate(t, c, path), 400.0/9.0)
	if n := kept(c, path); n != 2 {
		t.Fatalf("codex-usage-without-a-marker-is-not-a-call violated: %d calls kept, want 2", n)
	}
}

// The tail is re-read every tick. A call already counted must not be counted
// again, and a call appended later joins the pool. The pooled ratio cannot
// see a double count of identical calls, so the kept-call count is asserted.
func TestCodexRateCountsEachCallOnce(t *testing.T) {
	path := writeRollout(t, head()+ev(0, "task_started")+usage(4, 200)+ev(4.1, "token_count"))
	c := New()
	wantRate(t, "setup", collectRate(t, c, path), 50)
	wantRate(t, "codex-rate-stable-on-unchanged-rollout", collectRate(t, c, path), 50)
	if n := kept(c, path); n != 1 {
		t.Fatalf("codex-call-counted-once violated: %d calls after two reads of one call", n)
	}
	// The marker at 4.1 s came in an earlier read; its call ends in this one.
	appendRollout(t, path, usage(10.1, 400)+ev(10.2, "token_count"))
	wantRate(t, "codex-marker-survives-between-reads", collectRate(t, c, path), 600.0/10.0)
	// A torn final line waits; completing it counts it once.
	torn := usage(12.2, 100)
	appendRollout(t, path, torn[:len(torn)-9])
	wantRate(t, "codex-torn-line-waits", collectRate(t, c, path), 60)
	appendRollout(t, path, torn[len(torn)-9:])
	wantRate(t, "codex-torn-line-counts-when-complete", collectRate(t, c, path), 700.0/12.0)
	if n := kept(c, path); n != 3 {
		t.Fatalf("codex-call-counted-once violated: %d calls, want 3", n)
	}
}

// More than one tail is appended between two reads. Records were skipped, so
// the marker from before the gap must not start the call that ends after it:
// that would time the call from 0 s and report 500/1000 = 0.5.
func TestCodexRateDropsMarkerAcrossAGap(t *testing.T) {
	path := writeRollout(t, head()+ev(0, "task_started")+usage(5, 500)+ev(5.1, "token_count"))
	c := New()
	wantRate(t, "setup", collectRate(t, c, path), 100)
	filler := `{"timestamp":"` + at(6) + `","type":"response_item","payload":{"type":"custom_tool_call_output","output":"` + strings.Repeat("y", tailBytes+4096) + `"}}` + "\n"
	appendRollout(t, path, filler+item(900, "reasoning")+usage(1005.1, 500)+ev(1005.2, "token_count")+usage(1010.2, 1000))
	// Kept: the first call (500 over 5 s) and the last (1000 over 5 s).
	wantRate(t, "codex-marker-does-not-cross-a-gap", collectRate(t, c, path), 1500.0/10.0)
}

func TestCodexRateUnknownWithoutUsageRecords(t *testing.T) {
	path := writeRollout(t, head()+ev(0, "task_started")+rec(1, "turn_context")+item(3, "reasoning")+ev(5, "token_count"))
	c := New()
	if got := collectRate(t, c, path); got != nil {
		t.Fatalf("codex-unknown-rate-is-nil violated: got %v", *got)
	}
}

func TestCodexRateStateIsSweptWithTheProcess(t *testing.T) {
	path := writeRollout(t, head()+ev(0, "task_started")+usage(4, 200))
	c := New()
	wantRate(t, "setup", collectRate(t, c, path), 50)
	if _, err := c.Collect("", map[int32][]string{}); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	n := len(c.rates)
	c.mu.Unlock()
	if n != 0 {
		t.Fatalf("codex-rate-state-swept-with-process violated: %d rollouts still tracked", n)
	}
}

// The tail opens exactly on a line boundary: a file under head+tail bytes
// whose head ends on a newline. The first record of the tail is whole and
// must count. Dropping it loses the only marker and the rate reads unknown.
func TestCodexRateKeepsAWholeFirstRecord(t *testing.T) {
	meta := `{"timestamp":"` + at(-100) + `","type":"session_meta","payload":{"session_id":"01abc","cwd":"/home/example/Projects/sample"}}` + "\n"
	open, close := `{"timestamp":"`+at(-99)+`","type":"event_msg","payload":{"type":"noise","pad":"`, `"}}`+"\n"
	exact := meta + open + strings.Repeat("x", headBytes-len(meta)-len(open)-len(close)) + close
	if len(exact) != headBytes {
		t.Fatalf("setup: head is %d bytes, want %d", len(exact), headBytes)
	}
	c := New()
	path := writeRollout(t, exact+ev(0, "task_started")+usage(4, 400))
	wantRate(t, "codex-whole-first-record-of-a-tail-counts", collectRate(t, c, path), 100)
}

// A rollout that got smaller is a different file under the same name. The
// saved offset now points past its end; the state starts over instead of
// slicing out of range, and the old file's calls leave the pool.
func TestCodexRateStartsOverWhenTheRolloutShrinks(t *testing.T) {
	path := writeRollout(t, head()+ev(0, "task_started")+usage(2, 150)+ev(2.1, "token_count")+usage(4.1, 150)+ev(4.2, "token_count"))
	c := New()
	wantRate(t, "setup", collectRate(t, c, path), 75)
	if err := os.WriteFile(path, []byte(head()+ev(100, "task_started")+usage(110, 100)), 0644); err != nil {
		t.Fatal(err)
	}
	wantRate(t, "codex-shrunk-rollout-starts-over", collectRate(t, c, path), 10)
	if n := kept(c, path); n != 1 {
		t.Fatalf("codex-shrunk-rollout-forgets-old-calls violated: %d calls kept, want 1", n)
	}
}

// A line that cannot be decoded may have been the usage record of the call in
// flight. The marker before it must not start the next call: that would time
// two calls with one call's tokens (300 over 9 s = 33.3 for the pool below).
func TestCodexRateDropsMarkerAtAnUnreadableRecord(t *testing.T) {
	body := head() + ev(0, "task_started") + usage(5, 500) + ev(5.1, "token_count") +
		`{"timestamp":"` + at(8) + `","type":"token_usage_record","payload":{"usage":{"output_tokens":"lots"}}}` + "\n" +
		usage(14.1, 300) +
		ev(14.2, "token_count") +
		`{"timestamp":"not a time","type":"token_usage_record","payload":{"usage":{"output_tokens":7}}}` + "\n" +
		usage(20, 300)
	c := New()
	path := writeRollout(t, body)
	wantRate(t, "codex-unreadable-record-ends-the-pending-call", collectRate(t, c, path), 100)
	if n := kept(c, path); n != 1 {
		t.Fatalf("codex-unreadable-record-ends-the-pending-call violated: %d calls kept, want 1", n)
	}
}

// threadRollout writes one thread's rollout: a session id that names it, one
// call at the given rate, and a last-written time.
func threadRollout(t *testing.T, dir, name, session string, tokens int64, written time.Time) string {
	t.Helper()
	path := filepath.Join(dir, name)
	body := headFor(session) + ev(0, "task_started") + usage(1, tokens)
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	touch(t, path, written)
	return path
}

func touch(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func collectOne(t *testing.T, c *Collector, paths []string) (string, *float64) {
	t.Helper()
	ovs, err := c.Collect("", map[int32][]string{42: paths})
	if err != nil || len(ovs) != 1 {
		t.Fatalf("setup: collect err=%v n=%d", err, len(ovs))
	}
	return ovs[0].SessionID, ovs[0].TokPerSec
}

// One process holds three threads open. The row reads the one written last:
// not the first fd (aaa), not the last fd, and not the latest name (ccc, the
// oldest by write time). Files that are not rollouts never compete, though
// each here is newer than every rollout. When another thread is written to,
// the row follows it, and so does the rate: aaa's call is 50 tok/s, bbb's 200.
func TestCollectReadsTheRolloutWrittenLast(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	aaa := threadRollout(t, dir, "rollout-2026-12-01T00-00-00-aaa.jsonl", "aaa", 50, base)
	bbb := threadRollout(t, dir, "rollout-2026-12-02T00-00-00-bbb.jsonl", "bbb", 200, base.Add(time.Hour))
	ccc := threadRollout(t, dir, "rollout-2026-12-03T00-00-00-ccc.jsonl", "ccc", 900, base.Add(-time.Hour))
	newest := base.Add(24 * time.Hour)
	var others []string
	for _, name := range []string{"aaa.lock", "rollout-notes.txt", "session.jsonl"} {
		other := filepath.Join(dir, name)
		if err := os.WriteFile(other, []byte("not a rollout\n"), 0644); err != nil {
			t.Fatal(err)
		}
		touch(t, other, newest)
		others = append(others, other)
	}
	paths := append([]string{aaa, others[0], bbb, others[1], ccc}, others[2])
	c := New()
	id, rate := collectOne(t, c, paths)
	if id != "bbb" {
		t.Fatalf("codex-row-reads-the-rollout-written-last violated: read %q, want bbb (aaa is the first fd, ccc the last fd and latest name)", id)
	}
	wantRate(t, "codex-rate-comes-from-the-rollout-shown", rate, 200)
	touch(t, aaa, base.Add(2*time.Hour))
	id, rate = collectOne(t, c, paths)
	if id != "aaa" {
		t.Fatalf("codex-row-follows-the-thread-being-written violated: read %q, want aaa", id)
	}
	wantRate(t, "codex-rate-follows-the-rollout-shown", rate, 50)
}

// Two threads of one process are both being written, so the row moves between
// them. A thread's counted calls must survive the row's absence: thread A has
// a 50 tok/s call, then more than one tail of tool output. If its state were
// dropped while the row showed B, the call would be behind the tail on the
// way back and A would read unknown.
func TestCodexRateSurvivesTheRowMovingToAnotherThread(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	a := threadRollout(t, dir, "rollout-2026-12-01T00-00-00-a.jsonl", "a", 50, base.Add(time.Minute))
	b := threadRollout(t, dir, "rollout-2026-12-02T00-00-00-b.jsonl", "b", 200, base)
	paths := []string{a, b}
	c := New()
	id, rate := collectOne(t, c, paths)
	if id != "a" {
		t.Fatalf("setup: read %q, want a", id)
	}
	wantRate(t, "setup", rate, 50)
	appendRollout(t, a, `{"timestamp":"`+at(2)+`","type":"response_item","payload":{"type":"custom_tool_call_output","output":"`+strings.Repeat("y", tailBytes+4096)+`"}}`+"\n")
	touch(t, a, base.Add(2*time.Minute))
	touch(t, b, base.Add(3*time.Minute))
	if id, rate = collectOne(t, c, paths); id != "b" {
		t.Fatalf("setup: read %q, want b", id)
	}
	wantRate(t, "setup", rate, 200)
	touch(t, a, base.Add(4*time.Minute))
	id, rate = collectOne(t, c, paths)
	if id != "a" {
		t.Fatalf("setup: read %q, want a", id)
	}
	wantRate(t, "codex-rate-survives-the-row-moving-away-and-back", rate, 50)
	if n := kept(c, b); n != 1 {
		t.Fatalf("codex-rate-state-kept-while-the-rollout-is-held violated: %d calls held for b, want 1", n)
	}
	// Only a still holds its rollout open: b's state goes.
	if _, _ = collectOne(t, c, []string{a}); kept(c, b) != 0 {
		t.Fatalf("codex-rate-state-swept-when-no-process-holds-the-rollout violated: %d calls still held for b", kept(c, b))
	}
}

func rowsByPID(t *testing.T, c *Collector, fds map[int32][]string) map[int32]string {
	t.Helper()
	ovs, err := c.Collect("", fds)
	if err != nil {
		t.Fatal(err)
	}
	got := map[int32]string{}
	for _, ov := range ovs {
		if _, dup := got[ov.PID]; dup {
			t.Fatalf("setup: two rows for pid %d", ov.PID)
		}
		got[ov.PID] = ov.SessionID
	}
	return got
}

// A CLI (pid 200) writes thread x. The desktop app (pid 100) holds x too,
// among others. Both are live processes and both keep a row: the CLI reads x,
// its only rollout, and the app reads its next newest. Map order must not
// decide it, so the refresh is repeated.
func TestCollectASharedRolloutGoesToTheProcessHoldingFewer(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	idle := threadRollout(t, dir, "rollout-2026-12-01T00-00-00-idle.jsonl", "idle", 50, base)
	x := threadRollout(t, dir, "rollout-2026-12-02T00-00-00-x.jsonl", "x", 200, base.Add(time.Hour))
	fds := map[int32][]string{100: {idle, x}, 200: {x}}
	for i := 0; i < 64; i++ {
		got := rowsByPID(t, New(), fds)
		if len(got) != 2 || got[200] != "x" || got[100] != "idle" {
			t.Fatalf("codex-shared-rollout-leaves-both-processes-a-row violated on refresh %d: %v, want 200:x 100:idle", i, got)
		}
	}
}

// Two processes hold exactly the same one rollout. It makes one row, and the
// same process gets it every refresh.
func TestCollectAnEvenClaimGoesToTheLowerPID(t *testing.T) {
	dir := t.TempDir()
	x := threadRollout(t, dir, "rollout-2026-12-02T00-00-00-x.jsonl", "x", 200, time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC))
	fds := map[int32][]string{900: {x}, 7: {x}, 55: {x}}
	for i := 0; i < 64; i++ {
		got := rowsByPID(t, New(), fds)
		if len(got) != 1 || got[7] != "x" {
			t.Fatalf("codex-even-claim-goes-to-the-lower-pid violated on refresh %d: %v, want 7:x only", i, got)
		}
	}
}

// The newest rollout cannot be read (here a directory under a rollout's
// name). An older one that reads is still a row.
func TestCollectFallsBackWhenTheNewestRolloutCannotBeRead(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	ok := threadRollout(t, dir, "rollout-2026-12-01T00-00-00-ok.jsonl", "ok", 100, base)
	bad := filepath.Join(dir, "rollout-2026-12-02T00-00-00-bad.jsonl")
	if err := os.Mkdir(bad, 0755); err != nil {
		t.Fatal(err)
	}
	touch(t, bad, base.Add(time.Hour))
	got := rowsByPID(t, New(), map[int32][]string{42: {bad, ok}})
	if len(got) != 1 || got[42] != "ok" {
		t.Fatalf("codex-unreadable-newest-rollout-does-not-hide-an-older-one violated: %v", got)
	}
}

// Two rollouts written at the same instant: the later name wins, every time.
// Rollout names begin with their start time, so that is the later session.
func TestCollectBreaksAWriteTimeTieByName(t *testing.T) {
	dir := t.TempDir()
	when := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	late := threadRollout(t, dir, "rollout-2026-12-02T00-00-00-late.jsonl", "late", 100, when)
	early := threadRollout(t, dir, "rollout-2026-12-01T00-00-00-early.jsonl", "early", 100, when)
	for _, paths := range [][]string{{late, early}, {early, late}} {
		if id, _ := collectOne(t, New(), paths); id != "late" {
			t.Fatalf("codex-write-time-tie-goes-to-the-later-name violated: read %q with fds %v", id, paths)
		}
	}
}

// A rollout renamed or removed between listing the fds and reading them
// cannot be stat'ed. It does not hide the one that is there. (A file deleted
// while still open is a different case: its fd reads "... (deleted)" and
// never matches a rollout name.)
func TestCollectSkipsARolloutItCannotStat(t *testing.T) {
	dir := t.TempDir()
	live := threadRollout(t, dir, "rollout-2026-12-01T00-00-00-live.jsonl", "live", 100, time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC))
	gone := filepath.Join(dir, "rollout-2026-12-09T00-00-00-gone.jsonl")
	ovs, err := New().Collect("", map[int32][]string{42: {gone, live}})
	if err != nil || len(ovs) != 1 || ovs[0].SessionID != "live" {
		t.Fatalf("codex-missing-rollout-does-not-hide-a-live-one violated: err=%v rows=%+v", err, ovs)
	}
	ovs, err = New().Collect("", map[int32][]string{42: {gone}})
	if err != nil || len(ovs) != 0 {
		t.Fatalf("codex-missing-rollout-yields-no-row violated: err=%v rows=%d", err, len(ovs))
	}
}

// A long thread: its only turn_context is far behind the tail, and the tail
// holds calls. The model comes from the calls, so the row is not left without
// one. A usage record with no model field (older CLI) does not blank it, and a
// later turn_context still wins, because that is the model the next call uses.
func TestModelComesFromCallsWhenTurnContextIsBehindTheTail(t *testing.T) {
	filler := `{"timestamp":"` + at(2) + `","type":"response_item","payload":{"type":"custom_tool_call_output","output":"` + strings.Repeat("z", tailBytes+4096) + `"}}` + "\n"
	bare := `{"timestamp":"` + at(20) + `","type":"token_usage_record","payload":{"usage":{"output_tokens":5}}}` + "\n"
	body := head() + `{"timestamp":"` + at(1) + `","type":"turn_context","payload":{"model":"gpt-5.6-luna"}}` + "\n" +
		filler + ev(10, "token_count") + usage(14, 100) + ev(14.1, "token_count") + bare
	path := writeRollout(t, body)
	ov, err := ParseRollout(path)
	if err != nil {
		t.Fatal(err)
	}
	if ov.Model != "gpt-6.1-sol" {
		t.Fatalf("codex-model-from-the-calls-in-the-tail violated: model=%q (turn_context is behind the tail; the tail holds a gpt-6.1-sol call, then one with no model)", ov.Model)
	}
	appendRollout(t, path, `{"timestamp":"`+at(30)+`","type":"turn_context","payload":{"model":"gpt-5.6-terra"}}`+"\n")
	ov, err = ParseRollout(path)
	if err != nil {
		t.Fatal(err)
	}
	if ov.Model != "gpt-5.6-terra" || ov.ProvenName != "Terra" {
		t.Fatalf("codex-later-turn-context-names-the-next-model violated: model=%q name=%q", ov.Model, ov.ProvenName)
	}
}

// codex-cli 0.174 opens a rollout with a session_meta record of about 28 KiB:
// it carries the base instructions. The head read must reach the end of that
// record or the row has no session and no project. Nothing later in this
// rollout names a cwd, as in a long thread whose turn_context is far behind.
func TestSessionAndProjectComeFromAFirstRecordLargerThanTheHead(t *testing.T) {
	meta := `{"timestamp":"` + at(-100) + `","type":"session_meta","payload":{"base_instructions":"` + strings.Repeat("i", 28000) +
		`","session_id":"01big","cwd":"/home/example/Projects/sample"}}` + "\n"
	if len(meta) <= headBytes {
		t.Fatalf("setup: first record is %d bytes, must exceed the %d-byte head", len(meta), headBytes)
	}
	c := New()
	path := writeRollout(t, meta+ev(0, "task_started")+usage(4, 400)+ev(4.1, "token_count"))
	ovs, err := c.Collect("", map[int32][]string{42: {path}})
	if err != nil || len(ovs) != 1 {
		t.Fatalf("setup: collect err=%v n=%d", err, len(ovs))
	}
	if ovs[0].SessionID != "01big" || ovs[0].Project != "sample" {
		t.Fatalf("codex-session-and-project-from-a-large-first-record violated: session=%q project=%q", ovs[0].SessionID, ovs[0].Project)
	}
	// The records after the first are still read once, as the tail.
	wantRate(t, "codex-calls-after-a-large-first-record-count", ovs[0].TokPerSec, 100)
	if n := kept(c, path); n != 1 {
		t.Fatalf("codex-calls-after-a-large-first-record-count-once violated: %d calls kept", n)
	}
}

// A first record with no end inside the cap is not read without limit: the
// head stops at the cap and the 1000 bytes past it are the tail.
func TestHeadReadStopsAtTheCap(t *testing.T) {
	open := `{"type":"session_meta","payload":{"base_instructions":"`
	path := writeRollout(t, open+strings.Repeat("i", maxHeadBytes+1000-len(open)))
	ov, head, tail, off, err := parseRollout(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(head) != maxHeadBytes || off != maxHeadBytes || len(tail) != 1000 || ov.SessionID != "" {
		t.Fatalf("codex-head-read-is-capped violated: head %d bytes (cap %d), tail starts at %d, tail %d bytes (want 1000), session=%q", len(head), maxHeadBytes, off, len(tail), ov.SessionID)
	}
}
