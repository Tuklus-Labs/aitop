package snapshot

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tuklus-Labs/aitop/internal/graph"
	"github.com/Tuklus-Labs/aitop/internal/types"
)

func TestTickProcDoesNotCallOverlay(t *testing.T) {
	var calls atomic.Int64
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "1"), 0755); err != nil {
		t.Fatal(err)
	}
	e := &Engine{
		ProcRoot: root,
		Overlay: func() ([]types.Overlay, error) {
			calls.Add(1)
			return nil, nil
		},
	}
	e.tickProc()
	if n := calls.Load(); n != 0 {
		t.Fatalf("100ms-path-must-not-touch-overlays violated: overlayParseCalls=%d during tickProc", n)
	}
	e.RefreshOverlay()
	if n := calls.Load(); n != 1 {
		t.Fatalf("overlay-parse-still-runs-off-tick violated: overlayParseCalls=%d after RefreshOverlay", n)
	}
}

func TestCollectOverlaysIncludesForkSidecar(t *testing.T) {
	dir := t.TempDir()
	body := `{"parent":"P","fork_of":"P","kind":"fork","capsule_id":"01","worktree":"/tmp/wt","child_session":"C"}`
	if err := os.WriteFile(filepath.Join(dir, "C.json"), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	e := &Engine{ForksDir: dir, ProcRoot: t.TempDir()}
	ovs, err := e.collectOverlays()
	if err != nil {
		t.Fatalf("collect-overlays-includes-fork-sidecar violated: err=%v", err)
	}
	found := false
	for _, o := range ovs {
		if o.SessionID == "C" && o.ParentSession == "P" && o.ForkOf == "P" && o.Kind == "fork" && o.Worktree == "/tmp/wt" && o.CapsuleID == "01" && o.PID == 0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("collect-overlays-includes-fork-sidecar violated: %+v", ovs)
	}
}

func TestCollectOverlaysMissingForksDirIsFine(t *testing.T) {
	e := &Engine{ForksDir: filepath.Join(t.TempDir(), "nope"), ProcRoot: t.TempDir()}
	ovs, err := e.collectOverlays()
	if err != nil {
		t.Fatalf("missing-forks-dir-must-not-crash violated: %v ovs=%+v", err, ovs)
	}
}

func TestShadowGraphPublicationLeavesOccupancyRowsUnchanged(t *testing.T) {
	t.Run("tick-pointer-only", func(t *testing.T) {
		expectedRows := []types.Row{{
			Overlay: types.Overlay{
				Runtime:     types.RuntimeLocal,
				SessionName: "shadow-engine-row",
				ProvenName:  "occupancy",
				Status:      "off",
				Dark:        true,
			},
			OverlayOK:   true,
			OverlayOnly: true,
		}}
		expectedRowsJSON, err := json.Marshal(expectedRows)
		if err != nil {
			t.Fatalf("occupancy-rows-expected-json rule violated: err=%v rows=%+v", err, expectedRows)
		}

		graphA := &graph.Snapshot{Nodes: []graph.Node{}, Edges: []graph.Edge{}, Gaps: []graph.Gap{}}
		graphB := &graph.Snapshot{Nodes: []graph.Node{}, Edges: []graph.Edge{}, Gaps: []graph.Gap{}}
		var current atomic.Pointer[graph.Snapshot]
		current.Store(graphA)
		var providerCalls atomic.Int64

		e := &Engine{ProcRoot: t.TempDir()}
		e.overlays.Store([]types.Overlay{{
			Runtime:     types.RuntimeLocal,
			SessionName: "shadow-engine-row",
			ProvenName:  "occupancy",
		}})
		e.GraphSnapshot = func() *graph.Snapshot {
			providerCalls.Add(1)
			return current.Load()
		}

		marshalRows := func(tick string, frame *Snapshot) []byte {
			if frame == nil {
				t.Fatalf("graph-frame-non-nil rule violated: tick=%s frame=%p providerCalls=%d", tick, frame, providerCalls.Load())
			}
			rowsJSON, err := json.Marshal(frame.Rows)
			if err != nil {
				t.Fatalf("occupancy-rows-json-encode rule violated: tick=%s frame=%p rows=%+v err=%v", tick, frame, frame.Rows, err)
			}
			if frame.Rows == nil || len(frame.Rows) != 1 || !reflect.DeepEqual(rowsJSON, expectedRowsJSON) {
				t.Fatalf("occupancy-rows-json-exactness rule violated: tick=%s frame=%p rowsNil=%t rowsLen=%d rows=%s want=%s", tick, frame, frame.Rows == nil, len(frame.Rows), rowsJSON, expectedRowsJSON)
			}
			return rowsJSON
		}

		e.tickProc()
		frame1 := e.Snapshot()
		if calls := providerCalls.Load(); calls != 1 {
			t.Fatalf("graph-provider-once-per-tick rule violated: tick=1 calls=%d want=1 frame=%p", calls, frame1)
		}
		if frame1 == nil {
			t.Fatalf("graph-frame-non-nil rule violated: tick=1 frame=%p providerCalls=%d", frame1, providerCalls.Load())
		}
		if frame1.Graph != graphA {
			t.Fatalf("graph-pointer-publication-direct rule violated: tick=1 frame=%p graph=%p want=%p", frame1, frame1.Graph, graphA)
		}
		frame1Rows := marshalRows("1", frame1)
		savedFrame1 := frame1
		savedFrame1Rows := append([]byte(nil), frame1Rows...)

		current.Store(graphB)
		e.tickProc()
		frame2 := e.Snapshot()
		if calls := providerCalls.Load(); calls != 2 {
			t.Fatalf("graph-provider-once-per-tick rule violated: tick=2 calls=%d want=2 frame=%p", calls, frame2)
		}
		if frame2 == nil {
			t.Fatalf("graph-frame-non-nil rule violated: tick=2 frame=%p providerCalls=%d", frame2, providerCalls.Load())
		}
		if frame2 == savedFrame1 {
			t.Fatalf("graph-frame-distinct-publication rule violated: tick=2 frame1=%p frame2=%p", savedFrame1, frame2)
		}
		if frame2.Graph != graphB {
			t.Fatalf("graph-pointer-publication-direct rule violated: tick=2 frame=%p graph=%p want=%p", frame2, frame2.Graph, graphB)
		}
		if savedFrame1.Graph != graphA {
			t.Fatalf("graph-prior-frame-pointer-immutability rule violated: tick=2 frame1=%p graph=%p want=%p frame2=%p", savedFrame1, savedFrame1.Graph, graphA, frame2)
		}
		republishedFrame1Rows, err := json.Marshal(savedFrame1.Rows)
		if err != nil {
			t.Fatalf("prior-frame-rows-json-encode rule violated: tick=2 frame1=%p rows=%+v err=%v", savedFrame1, savedFrame1.Rows, err)
		}
		if !reflect.DeepEqual(republishedFrame1Rows, savedFrame1Rows) {
			t.Fatalf("prior-frame-occupancy-rows-byte-preservation rule violated: tick=2 frame1=%p rows=%s saved=%s graph=%p", savedFrame1, republishedFrame1Rows, savedFrame1Rows, savedFrame1.Graph)
		}
		marshalRows("2", frame2)

		e.GraphSnapshot = nil
		e.tickProc()
		frame3 := e.Snapshot()
		if calls := providerCalls.Load(); calls != 2 {
			t.Fatalf("nil-graph-provider-no-call rule violated: tick=3 calls=%d want=2 frame=%p", calls, frame3)
		}
		if frame3 == nil {
			t.Fatalf("graph-frame-non-nil rule violated: tick=3 frame=%p providerCalls=%d", frame3, providerCalls.Load())
		}
		if frame3 == frame2 || frame3 == savedFrame1 {
			t.Fatalf("graph-frame-distinct-publication rule violated: tick=3 frame1=%p frame2=%p frame3=%p", savedFrame1, frame2, frame3)
		}
		if frame3.Graph != nil {
			t.Fatalf("nil-graph-provider-publishes-nil rule violated: tick=3 frame=%p graph=%p calls=%d", frame3, frame3.Graph, providerCalls.Load())
		}
		if frame2.Graph != graphB {
			t.Fatalf("graph-prior-frame-pointer-immutability rule violated: tick=3 frame2=%p graph=%p want=%p frame3=%p", frame2, frame2.Graph, graphB, frame3)
		}
		marshalRows("3", frame3)

		e.GraphSnapshot = func() *graph.Snapshot {
			providerCalls.Add(1)
			return nil
		}
		e.tickProc()
		frame4 := e.Snapshot()
		if calls := providerCalls.Load(); calls != 3 {
			t.Fatalf("nil-graph-result-provider-once rule violated: tick=4 calls=%d want=3 frame=%p", calls, frame4)
		}
		if frame4 == nil || frame4 == frame3 || frame4.Graph != nil {
			t.Fatalf("nil-graph-result-publication rule violated: tick=4 frame3=%p frame4=%p graph=%p want=distinct,non-nil,nil", frame3, frame4, func() *graph.Snapshot {
				if frame4 == nil {
					return nil
				}
				return frame4.Graph
			}())
		}
		marshalRows("4", frame4)

		e.ProcRoot = filepath.Join(t.TempDir(), "missing-proc-root")
		e.GraphSnapshot = func() *graph.Snapshot {
			providerCalls.Add(1)
			return graphA
		}
		e.tickProc()
		if calls := providerCalls.Load(); calls != 3 {
			t.Fatalf("failed-proc-walk-skips-graph-provider rule violated: calls=%d want=3 prior-frame=%p current-frame=%p", calls, frame4, e.Snapshot())
		}
		if currentFrame := e.Snapshot(); currentFrame != frame4 {
			t.Fatalf("failed-proc-walk-preserves-frame rule violated: prior-frame=%p current-frame=%p", frame4, currentFrame)
		}
	})
}

func TestEngineStopsOnContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	e := &Engine{
		ProcRoot: t.TempDir(),
		Interval: time.Hour,
		Overlay: func() ([]types.Overlay, error) {
			return nil, nil
		},
	}
	e.Start(ctx)
	cancel()
	done := make(chan struct{})
	go func() {
		e.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("engine-stops-on-context-cancellation rule violated: Wait did not return after cancel interval=%s", e.Interval)
	}
}

// The tick keeps one Walker for the engine's life. A process's details are
// read on the tick it appears and not again until they are a second old, so a
// tick does not pay for every candidate's cmdline, cwd and cgroup. A Walker
// made new on each tick would show the changed cmdline on the next tick.
func TestTickKeepsProcessDetailsForASecond(t *testing.T) {
	root := attachProcRoot(t, 20, 100)
	cmdline := filepath.Join(root, "20", "cmdline")
	write := func(arg string) {
		t.Helper()
		if err := os.WriteFile(cmdline, []byte("claude\x00"+arg), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	arg := func(e *Engine) string {
		t.Helper()
		var find func(rows []types.Row) (string, bool)
		find = func(rows []types.Row) (string, bool) {
			for _, r := range rows {
				if r.Process.PID == 20 && len(r.Process.Cmdline) == 2 {
					return r.Process.Cmdline[1], true
				}
				if v, ok := find(r.Children); ok {
					return v, true
				}
			}
			return "", false
		}
		v, ok := find(e.Snapshot().Rows)
		if !ok {
			t.Fatalf("setup: pid 20 with a two-word cmdline is not in the frame: %+v", e.Snapshot().Rows)
		}
		return v
	}
	t0 := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	write("--old")
	e := &Engine{ProcRoot: root}
	e.tickProcAt(t0)
	if got := arg(e); got != "--old" {
		t.Fatalf("setup: tick 1 read %q", got)
	}
	write("--new")
	for ms := 100; ms <= 900; ms += 100 {
		e.tickProcAt(t0.Add(time.Duration(ms) * time.Millisecond))
		if got := arg(e); got != "--old" {
			t.Fatalf("tick-keeps-process-details-for-a-second violated: the tick at +%dms read the cmdline again (%q)", ms, got)
		}
	}
	e.tickProcAt(t0.Add(time.Second))
	if got := arg(e); got != "--new" {
		t.Fatalf("tick-refreshes-process-details-after-a-second violated: the tick at +1s still has %q", got)
	}
}

// A claude process started with its own CLAUDE_CONFIG_DIR (a seat driving the
// CLI against another backend) is a row like any other: the engine finds the
// directory through the process, on the first refresh before any frame exists
// and from the frame after that, and the one-shot capture does the same.
func TestOverlayFindsASeatSessionThroughItsProcess(t *testing.T) {
	const pid = 20
	root := attachProcRoot(t, pid, 100)
	def, seat := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "20", "environ"), []byte("HOME=/home/u\x00CLAUDE_CONFIG_DIR="+seat+"\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(seat, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	cwd := "/home/u/work"
	sidecar := `{"pid":20,"sessionId":"s-seat","cwd":"` + cwd + `","kind":"interactive","entrypoint":"sdk-cli","status":"busy"}`
	if err := os.WriteFile(filepath.Join(seat, "sessions", "20.json"), []byte(sidecar), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(seat, "projects", "-home-u-work")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"type":"api-request","id":"r1","timestamp":"2026-12-05T07:05:24.000Z"}` + "\n" +
		`{"type":"assistant","timestamp":"2026-12-05T07:05:29.000Z","requestRef":"r1","message":{"id":"m1","model":"deepseek-v4.1-flash","usage":{"input_tokens":10,"output_tokens":1000}}}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "s-seat.jsonl"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	model := func(rows []types.Row) (string, *float64) {
		var find func(rows []types.Row) (string, *float64, bool)
		find = func(rows []types.Row) (string, *float64, bool) {
			for _, r := range rows {
				if r.Process.PID == pid {
					return r.Overlay.Model, r.Overlay.TokPerSec, true
				}
				if m, v, ok := find(r.Children); ok {
					return m, v, true
				}
			}
			return "", nil, false
		}
		m, v, ok := find(rows)
		if !ok {
			t.Fatalf("setup: pid %d is not in the frame", pid)
		}
		return m, v
	}
	check := func(when string, rows []types.Row) {
		t.Helper()
		m, v := model(rows)
		if m != "deepseek-v4.1-flash" || v == nil || *v < 199.9 || *v > 200.1 {
			t.Fatalf("seat-session-is-found-through-its-process violated (%s): model=%q rate=%v", when, m, v)
		}
	}
	// First refresh: no frame yet.
	e := &Engine{ProcRoot: root, ClaudeHome: def}
	e.RefreshOverlay()
	e.tickProc()
	check("refresh before the first frame", e.Snapshot().Rows)
	// Later refresh: the processes come from the frame, not from another walk
	// of /proc. With the process's stat gone a walk no longer sees it; the
	// frame still holds it, and the refresh still finds its session.
	if err := os.Rename(filepath.Join(root, "20", "stat"), filepath.Join(root, "20", "stat.away")); err != nil {
		t.Fatal(err)
	}
	e.RefreshOverlay()
	found := false
	for _, ov := range e.overlays.Load().([]types.Overlay) {
		found = found || (ov.PID == pid && ov.Model == "deepseek-v4.1-flash")
	}
	if !found {
		t.Fatalf("overlay-refresh-takes-processes-from-the-frame violated: the seat session is gone from the overlays after a refresh with no walkable process")
	}
	if err := os.Rename(filepath.Join(root, "20", "stat.away"), filepath.Join(root, "20", "stat")); err != nil {
		t.Fatal(err)
	}
	e.tickProc()
	check("refresh from the frame", e.Snapshot().Rows)
	rows, err := Capture(root, "", def)
	if err != nil {
		t.Fatal(err)
	}
	check("one-shot capture", rows)
}

// A Hermes gateway is rated from its own call log: the frame's row for the
// gateway process carries the model and the rate of the session that called
// last, from the first refresh on and in the one-shot capture. A gateway whose
// comm says nothing (python3 running hermes_cli) is found the same way,
// because the processes are classified before the first frame too.
func TestOverlayRatesAHermesGatewayFromItsLog(t *testing.T) {
	for _, tc := range []struct{ comm, cmdline string }{
		{"hermes", ""},
		{"python3", "python3\x00-m\x00hermes_cli.main\x00gateway\x00run"},
	} {
		const pid = 30
		root, home := t.TempDir(), filepath.Join(t.TempDir(), "hermes-home")
		dir := filepath.Join(root, "30")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		stat := "30 (" + tc.comm + ") S 1 30 30 0 -1 4194304 100 0 0 0 5 3 0 0 20 0 12 0 4242 1000000 5000\n"
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(tc.cmdline), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "environ"), []byte("HOME=/home/u\x00HERMES_HOME="+home+"\x00"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(home, "logs"), 0o755); err != nil {
			t.Fatal(err)
		}
		state := `{"pid":30,"kind":"hermes-gateway","start_time":4242,"hermes_home":"` + home + `","gateway_state":"running"}`
		if err := os.WriteFile(filepath.Join(home, "gateway_state.json"), []byte(state), 0o644); err != nil {
			t.Fatal(err)
		}
		log := "2026-12-05 00:00:10,000 INFO [s1] agent.conversation_loop: API call #1: model=deepseek-v4.1-flash provider=ollama-cloud in=5000 out=600 total=5600 latency=4.0s\n" +
			"2026-12-05 00:00:20,000 INFO [s1] agent.conversation_loop: API call #2: model=deepseek-v4.1-flash provider=ollama-cloud in=5600 out=400 total=6000 latency=6.0s\n"
		if err := os.WriteFile(filepath.Join(home, "logs", "agent.log"), []byte(log), 0o644); err != nil {
			t.Fatal(err)
		}
		check := func(when string, rows []types.Row) {
			t.Helper()
			var find func(rows []types.Row) (types.Overlay, bool)
			find = func(rows []types.Row) (types.Overlay, bool) {
				for _, r := range rows {
					if r.Process.PID == pid {
						return r.Overlay, true
					}
					if ov, ok := find(r.Children); ok {
						return ov, true
					}
				}
				return types.Overlay{}, false
			}
			ov, ok := find(rows)
			if !ok {
				t.Fatalf("setup (%s, comm %s): pid %d is not in the frame", when, tc.comm, pid)
			}
			if ov.Model != "deepseek-v4.1-flash" || ov.TokPerSec == nil || *ov.TokPerSec < 99.9 || *ov.TokPerSec > 100.1 || ov.TokensUsed == nil || *ov.TokensUsed != 5600 {
				t.Fatalf("hermes-gateway-row-is-rated-from-its-log violated (%s, comm %s): model=%q rate=%v tokens=%v", when, tc.comm, ov.Model, ov.TokPerSec, ov.TokensUsed)
			}
		}
		e := &Engine{ProcRoot: root}
		e.RefreshOverlay()
		e.tickProc()
		check("refresh before the first frame", e.Snapshot().Rows)
		e.RefreshOverlay()
		e.tickProc()
		check("refresh from the frame", e.Snapshot().Rows)
		rows, err := Capture(root, "", "")
		if err != nil {
			t.Fatal(err)
		}
		check("one-shot capture", rows)
	}
}
