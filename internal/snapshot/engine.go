package snapshot

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tuklus-Labs/aitop/internal/classify"
	"github.com/Tuklus-Labs/aitop/internal/graph"
	"github.com/Tuklus-Labs/aitop/internal/join"
	"github.com/Tuklus-Labs/aitop/internal/overlay/claude"
	"github.com/Tuklus-Labs/aitop/internal/overlay/codex"
	"github.com/Tuklus-Labs/aitop/internal/overlay/forks"
	"github.com/Tuklus-Labs/aitop/internal/overlay/grok"
	"github.com/Tuklus-Labs/aitop/internal/overlay/heartbeat"
	"github.com/Tuklus-Labs/aitop/internal/overlay/hermes"
	"github.com/Tuklus-Labs/aitop/internal/overlay/inference"
	"github.com/Tuklus-Labs/aitop/internal/overlay/local"
	"github.com/Tuklus-Labs/aitop/internal/price"
	"github.com/Tuklus-Labs/aitop/internal/proc"
	"github.com/Tuklus-Labs/aitop/internal/types"
)

type OverlayFn func() ([]types.Overlay, error)

// Snapshot is one painted frame's worth of truth. The engine publishes a new
// pointer every proc tick; the TUI only ever reads the latest.
type Snapshot struct {
	Rows       []types.Row
	Graph      *graph.Snapshot
	Host       proc.HostSample
	At         time.Time
	OverlayAt  time.Time // last successful overlay refresh
	OverlayErr string    // last overlay failure, empty when healthy
	TickDur    time.Duration
	Seq        uint64
	Logs       map[string][]string // sessionID -> cached transcript lines; paint never opens files
}

type Engine struct {
	ProcRoot      string
	GrokHome      string
	ClaudeHome    string
	CodexHome     string
	HBDir         string
	ForksDir      string
	Overlay       OverlayFn // tests inject a spy
	GraphSnapshot func() *graph.Snapshot
	Prices        *price.Table      // nil = no estimates
	Inference     *inference.Poller // nil = no model-server probes
	Interval      time.Duration
	cpu           *proc.Tracker
	host          *proc.Host
	walker        *proc.Walker

	snap      atomic.Pointer[Snapshot]
	overlays  atomic.Value // []types.Overlay
	overlayAt atomic.Value // time.Time
	overlayEr atomic.Value // string
	seq       uint64
	wg        sync.WaitGroup
}

func (e *Engine) Rows() []types.Row {
	if s := e.snap.Load(); s != nil {
		return s.Rows
	}
	return nil
}

func (e *Engine) Snapshot() *Snapshot { return e.snap.Load() }

func (e *Engine) collectOverlays() ([]types.Overlay, error) {
	if e.Overlay != nil {
		return e.Overlay()
	}
	var ovs []types.Overlay
	// Some sessions are found through their process: a Claude seat's config
	// directory, a Hermes gateway's home.
	procs := e.liveProcs()
	if e.GrokHome != "" {
		if g, err := grok.Collect(e.GrokHome); err == nil {
			ovs = append(ovs, g...)
		}
	}
	if e.ClaudeHome != "" {
		// Sessions live under the config directory their process was started
		// with, which for a seat is not ClaudeHome.
		homes := claude.Homes(e.ProcRoot, e.ClaudeHome, procs)
		if c, err := claude.CollectHomes(homes); err == nil {
			ovs = append(ovs, c...)
		}
	}
	if e.CodexHome != "" {
		if x, err := codex.Collect(e.CodexHome, codex.LiveFDs(e.ProcRoot)); err == nil {
			ovs = append(ovs, x...)
		}
	}
	ovs = append(ovs, hermes.Collect(e.ProcRoot, procs)...)
	if e.HBDir != "" {
		if h, err := heartbeat.Collect(e.HBDir, time.Now(), 5*time.Second); err == nil {
			ovs = append(ovs, h...)
		}
	}
	if e.ForksDir != "" {
		if f, err := forks.Collect(e.ForksDir); err == nil {
			ovs = append(ovs, f...)
		}
	}
	ovs = append(ovs, local.Collect(e.ProcRoot, nil)...)
	if e.Inference != nil {
		ovs = append(ovs, e.Inference.Latest()...)
	}
	return ovs, nil
}

// liveProcs is every process in the latest frame, children included. Before
// the first frame there is none to read, so /proc is walked once and named
// the way a frame's processes are: an agent whose comm says nothing (a
// gateway running as python3) is still found on the first refresh.
func (e *Engine) liveProcs() []types.Process {
	s := e.snap.Load()
	if s == nil {
		procs, _ := proc.Walk(e.ProcRoot)
		return classifyAll(procs)
	}
	var out []types.Process
	var add func(rows []types.Row)
	add = func(rows []types.Row) {
		for _, r := range rows {
			if r.Process.PID != 0 {
				out = append(out, r.Process)
			}
			add(r.Children)
		}
	}
	add(s.Rows)
	return out
}

func (e *Engine) tickProc() { e.tickProcAt(time.Now()) }

// classifyAll names every process: role, runtime and the hints the classifier
// reads from its argv, cgroup and parent.
func classifyAll(procs []types.Process) []types.Process {
	byPID := make(map[int32]types.Process, len(procs))
	for _, p := range procs {
		byPID[p.PID] = p
	}
	classified := make([]types.Process, 0, len(procs))
	for _, p := range procs {
		r := classify.ClassifyCgroupParent(p, byPID[p.PPID], p.Cgroup)
		p.Role, p.Runtime, p.CollapseKey, p.AgentRoot, p.NameHint, p.ModelHint, p.Tag = r.Role, r.Runtime, r.CollapseKey, r.AgentRoot, r.ProvenNameHint, r.ModelHint, r.Tag
		classified = append(classified, p)
	}
	return classified
}

// tickProcAt is one proc tick stamped t0. The stamp is the CPU sample time
// and the age of the walker's held process details.
func (e *Engine) tickProcAt(t0 time.Time) {
	if e.host == nil {
		e.host = proc.NewHost(e.ProcRoot, proc.ClkTck())
	}
	if e.cpu == nil {
		e.cpu = proc.NewTracker(proc.ClkTck())
	}
	if e.walker == nil {
		e.walker = proc.NewWalker()
	}
	procs, err := e.walker.Walk(e.ProcRoot, t0)
	if err != nil {
		return
	}
	classified := classifyAll(procs)
	classified = e.cpu.Apply(classified, t0)
	classified, fold := rollup(classified)
	var ovs []types.Overlay
	if v := e.overlays.Load(); v != nil {
		ovs = append([]types.Overlay(nil), v.([]types.Overlay)...)
		ovs = remapFolded(ovs, fold)
	}
	host := e.host.Sample()
	e.seq++
	s := &Snapshot{
		Rows:    join.Join(classified, ovs),
		Host:    host,
		At:      t0,
		TickDur: time.Since(t0),
		Seq:     e.seq,
	}
	if e.GraphSnapshot != nil {
		s.Graph = e.GraphSnapshot()
	}
	if v := e.overlayAt.Load(); v != nil {
		s.OverlayAt = v.(time.Time)
	}
	if v := e.overlayEr.Load(); v != nil {
		s.OverlayErr = v.(string)
	}
	e.snap.Store(s)
}

func (e *Engine) refreshOverlayOnly() {
	ovs, err := e.collectOverlays()
	if err != nil {
		e.overlayEr.Store(err.Error())
		return // keep last good snapshot, never empty it
	}
	// Estimates are stamped here, off-tick, never in the joiner.
	e.Prices.Apply(ovs)
	e.overlays.Store(ovs)
	e.overlayAt.Store(time.Now())
	e.overlayEr.Store("")
}

func (e *Engine) RefreshOverlay() {
	e.refreshOverlayOnly()
	e.tickProc()
}

// Start runs the two clocks and returns the pointer the TUI paints from.
// Overlay IO never runs inside the proc tick. Both loops exit on ctx.Done.
func (e *Engine) Start(ctx context.Context) *atomic.Pointer[Snapshot] {
	if ctx == nil {
		ctx = context.Background()
	}
	iv := e.Interval
	if iv <= 0 {
		iv = 100 * time.Millisecond
	}
	if e.Inference != nil {
		e.Inference.Start(ctx)
	}
	e.RefreshOverlay()
	e.wg.Add(2)
	go func() {
		defer e.wg.Done()
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				e.refreshOverlayOnly()
			}
		}
	}()
	go func() {
		defer e.wg.Done()
		t := time.NewTicker(iv)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				e.tickProc()
			}
		}
	}()
	return &e.snap
}

func (e *Engine) Wait() {
	e.wg.Wait()
	if e.Inference != nil {
		e.Inference.Wait()
	}
}

func (e *Engine) CaptureOnce(ctx context.Context) (*Snapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e.Inference != nil {
		e.Inference.Poll(ctx)
	}
	e.RefreshOverlay()
	return e.Snapshot(), nil
}
