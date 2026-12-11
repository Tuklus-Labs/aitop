package ui

import (
	"time"

	"github.com/Tuklus-Labs/aitop/internal/graph"
	"github.com/Tuklus-Labs/aitop/internal/present"
	"github.com/Tuklus-Labs/aitop/internal/snapshot"
	"github.com/Tuklus-Labs/aitop/internal/types"
)

const idleSessionWindow = time.Hour

// currentSnapshot filters only the display. JSON and history still see the
// engine's original rows and graph.
func currentSnapshot(s *snapshot.Snapshot, now time.Time) *snapshot.Snapshot {
	view := *s
	view.Rows = make([]types.Row, 0, len(s.Rows))
	for _, r := range s.Rows {
		if !inactiveRow(r, now) {
			view.Rows = append(view.Rows, r)
		}
	}
	if s.Graph != nil {
		view.Graph = currentGraph(s.Graph, view.Rows, now)
	}
	return &view
}

func inactiveRow(r types.Row, now time.Time) bool {
	if isLocal(r) {
		return r.OverlayOnly && present.Status(r) == present.StatusOff
	}
	o := r.Overlay
	if !r.OverlayOK || o.SessionID == "" || o.UpdatedAt.IsZero() || now.Sub(o.UpdatedAt) < idleSessionWindow {
		return false
	}
	if o.Heartbeat || o.SubagentLive > 0 || present.Status(r) != present.StatusIdle {
		return false
	}
	for _, child := range r.Children {
		if !child.OverlayOnly || child.Overlay.SubagentStatus == "running" {
			return false
		}
	}
	return true
}

func currentGraph(g *graph.Snapshot, rows []types.Row, now time.Time) *graph.Snapshot {
	processes := make(map[graph.ProcessIdentity]bool, len(rows))
	for _, r := range rows {
		if r.Process.PID > 0 {
			processes[graph.ProcessIdentity{PID: r.Process.PID, StartTicks: r.Process.StartTime}] = true
		}
	}
	view := *g
	view.Nodes = make([]graph.Node, 0, len(g.Nodes))
	visible := make(map[graph.NodeID]bool, len(g.Nodes))
	for _, n := range g.Nodes {
		if graphIsGhost(n) || (n.Process != nil && !processes[*n.Process]) {
			continue
		}
		// Native heartbeats clear Stale without advancing TelemetryAt. An old
		// observation alone says nothing about an unbound thread’s liveness.
		if n.Process == nil && n.State.Stale &&
			!n.TelemetryAt.IsZero() && now.Sub(n.TelemetryAt) >= idleSessionWindow {
			continue
		}
		view.Nodes = append(view.Nodes, n)
		visible[n.ID] = true
	}
	view.Edges = make([]graph.Edge, 0, len(g.Edges))
	for _, e := range g.Edges {
		if visible[e.Source] && visible[e.Target] {
			view.Edges = append(view.Edges, e)
		}
	}
	return &view
}
