package ui

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tuklus-Labs/aitop/internal/act"
	"github.com/Tuklus-Labs/aitop/internal/graph"
	"github.com/Tuklus-Labs/aitop/internal/snapshot"
	"github.com/Tuklus-Labs/aitop/internal/theme"
	"github.com/Tuklus-Labs/aitop/internal/types"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

func TestInactiveToggleTracksTheLiveSnapshot(t *testing.T) {
	s := fixtureSnapshot()
	old := &s.Rows[1]
	old.Overlay.UpdatedAt = now.Add(-2 * time.Hour)
	old.Overlay.Status = "idle"
	old.Overlay.Title = "parked session"
	s.Rows = append(s.Rows, types.Row{OverlayOK: true, OverlayOnly: true, Overlay: types.Overlay{
		Runtime: types.RuntimeLocal, SessionName: "hermes-parked-model", Dark: true, Status: "off",
	}})
	p := graph.ProcessIdentity{PID: old.Process.PID, StartTicks: old.Process.StartTime}
	exited := now.Add(time.Minute)
	s.Graph = &graph.Snapshot{Nodes: []graph.Node{
		{ID: "parked", ProvenName: "parked session", Process: &p},
		{ID: "finished", ProvenName: "finished session", GhostExpiresAt: &exited},
		// An unbound Codex child has no state claim. Its native heartbeat
		// clears Stale without changing the first identity's timestamp.
		{ID: "active", Runtime: types.RuntimeCodex, Role: types.RoleSubagent, ProvenName: "live child",
			TelemetryAt: now.Add(-2 * time.Hour), State: graph.NodeState{Value: graph.StateUnknown}},
		{ID: "stale", Runtime: types.RuntimeCodex, Role: types.RoleSubagent, ProvenName: "stale child",
			TelemetryAt: now.Add(-2 * time.Hour), State: graph.NodeState{Value: graph.StateUnknown, Stale: true}},
	}, Edges: []graph.Edge{{Source: "finished", Target: "active", Type: graph.EdgeSpawn}}}
	src := &atomic.Pointer[snapshot.Snapshot]{}
	src.Store(s)
	m := New(src, theme.Nightfable(), nil)
	m.now = func() time.Time { return now }
	var tui tea.Model = m
	tui, _ = tui.Update(tea.WindowSizeMsg{Width: 170, Height: 34})
	tui, _ = tui.Update(tickMsg(now))
	check := func(frame string, want, hidden []string) {
		t.Helper()
		frame = ansi.Strip(frame)
		for _, w := range want {
			if !strings.Contains(frame, w) {
				t.Fatalf("missing %q in dashboard:\n%s", w, frame)
			}
		}
		for _, w := range hidden {
			if strings.Contains(frame, w) {
				t.Fatalf("unexpected %q in dashboard:\n%s", w, frame)
			}
		}
	}
	liveTable := []string{"1 agents", "Scout Grok", "d show inactive"}
	inactiveTable := []string{"parked-model", "parked session", "done scout"}
	check(Render(s, theme.Nightfable(), 170, 34, now), liveTable, inactiveTable)
	check(tui.View(), liveTable, inactiveTable)
	tui = press(tui, "d")
	check(tui.View(), append(inactiveTable, "d hide inactive"), nil)
	tui = press(tui, "2")
	check(tui.View(), []string{"parked session", "finished session", "live child", "stale child", "4 nodes · 1 edges"}, nil)
	tui = press(tui, "d")
	check(tui.View(), []string{"live child", "1 nodes · 0 edges"}, []string{"parked session", "finished session", "stale child", "└─"})
	check(RenderGraph(s, theme.Nightfable(), 170, 34, now), []string{"live child", "1 nodes · 0 edges"}, []string{"parked session", "finished session"})
	tui = press(tui, "1")
	next := *s
	next.Rows = append([]types.Row(nil), s.Rows...)
	next.Rows[1].Overlay.UpdatedAt = now
	next.Seq++
	src.Store(&next)
	tui, _ = tui.Update(tickMsg(now))
	check(tui.View(), []string{"parked session", "2 agents"}, []string{"parked-model"})
}

func TestIdleSessionVisibilityNeedsEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		at           time.Time
		cpu          float64
		children     int
		want         bool
	}{
		{"past the idle window", "idle", now.Add(-time.Hour - time.Second), 0, 0, false},
		{"within the idle window", "idle", now.Add(-59 * time.Minute), 0, 0, true},
		{"no activity timestamp", "idle", time.Time{}, 0, 0, true},
		{"working", "busy", now.Add(-2 * time.Hour), 0, 0, true},
		{"waiting for approval", "wait", now.Add(-2 * time.Hour), 0, 0, true},
		{"active process", "idle", now.Add(-2 * time.Hour), 12, 0, true},
		{"running child", "idle", now.Add(-2 * time.Hour), 0, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fixtureSnapshot()
			row := s.Rows[1]
			row.Process.CPUPct = tc.cpu
			row.Overlay.UpdatedAt = tc.at
			row.Overlay.Status = tc.status
			row.Overlay.SubagentLive = tc.children
			s.Rows = []types.Row{row}
			got := strings.Contains(ansi.Strip(Render(s, theme.Nightfable(), 160, 26, now)), "aitop polish")
			if got != tc.want {
				t.Fatalf("session visible = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestIdleTransitionCannotRetargetAction(t *testing.T) {
	for _, key := range []string{"k", "m"} {
		t.Run(key, func(t *testing.T) {
			s := fixtureSnapshot()
			s.Rows = s.Rows[1:3] // a session followed by a group that can take its cursor
			src := &atomic.Pointer[snapshot.Snapshot]{}
			src.Store(s)
			var actions []act.Intent
			m := New(src, theme.Nightfable(), func(in act.Intent) error { actions = append(actions, in); return nil })
			m.now = func() time.Time { return now }
			var tui tea.Model = m
			tui, _ = tui.Update(tickMsg(now))
			tui = press(tui, key)
			next := *s
			next.Rows = append([]types.Row(nil), s.Rows...)
			next.Rows[0].Overlay.Status = "idle"
			next.Rows[0].Overlay.UpdatedAt = now.Add(-2 * time.Hour)
			next.Seq++
			src.Store(&next)
			tui, _ = tui.Update(tickMsg(now))
			if key == "m" {
				tui = press(tui, "f") // typed message text, even when its recipient just left
				tui = press(tui, "enter")
			} else {
				tui = press(tui, "y")
			}
			if len(actions) != 0 || tui.(Model).lastErr != "selected row left the view" {
				t.Fatalf("a pending action must stay bound to the original row: actions=%v, status=%q", actions, tui.(Model).lastErr)
			}
		})
	}
}
