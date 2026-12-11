// Package inference asks local model servers what they are doing. A local
// backend has no session file; its tokens live behind HTTP:
//
//   - llama.cpp-family servers (llama-server, local-brain, Conflux): /slots,
//     /props and, when enabled, /metrics.
//   - vLLM and SGLang: Prometheus /metrics plus model/context metadata.
//   - Ollama: /api/ps (loaded models, context, VRAM; it has no token counters).
//   - TGI: /info and /metrics.
//   - Generic OpenAI-compatible servers: /v1/models.
//
// A busy llama-server answered /slots in >2s while generating, so probes run
// on their own goroutine and publish the last good answer; the overlay
// refresh never waits on a model server.
package inference

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tuklus-Labs/aitop/internal/classify"
	"github.com/Tuklus-Labs/aitop/internal/proc"
	"github.com/Tuklus-Labs/aitop/internal/types"
)

// Server is one local model server found in the process list.
type Server struct {
	PID         int32
	StartTime   uint64
	Kind        string // adapter selected by KindOf
	Host        string
	Port        int
	MetricsPort int // dedicated TGI Prometheus listener when available
}

// Discover scans procRoot for supported model-server processes and reads
// their HTTP endpoints from argv and readable per-process configuration.
func Discover(procRoot string) []Server {
	if procRoot == "" {
		procRoot = "/proc"
	}
	// The native collector owns the real process view on Darwin. Keep the
	// procfs reader below for Linux and for the small /proc-shaped fixtures
	// used by tests; those fixtures intentionally do not contain stat files,
	// so sending them through proc.Walk would make the test harness disappear.
	if runtime.GOOS == "darwin" && procRoot == "/proc" {
		if procs, err := proc.Walk(procRoot); err == nil {
			return discoverProcesses(procs)
		}
		return nil
	}
	return discoverProcFS(procRoot)
}

func discoverProcesses(procs []types.Process) []Server {
	var out []Server
	for _, p := range procs {
		kind := KindOf(p.Cmdline)
		if kind == "" {
			// Keep the same contract as the procfs reader: without argv we
			// cannot know the endpoint or distinguish a server from a helper.
			continue
		}
		s := serverEndpoint(p.Cmdline, kind, nil)
		s.PID, s.StartTime = p.PID, p.StartTime
		out = append(out, s)
	}
	return out
}

func discoverProcFS(procRoot string) []Server {
	ents, err := os.ReadDir(procRoot)
	if err != nil {
		return nil
	}
	var out []Server
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "cmdline"))
		if err != nil || len(raw) == 0 {
			continue
		}
		argv := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		kind := KindOf(argv)
		if kind == "" {
			continue
		}
		var env map[string]string
		if kind == "ollama" || kind == "tgi" {
			env = readEnv(filepath.Join(procRoot, e.Name(), "environ"))
		}
		s := serverEndpoint(argv, kind, env)
		s.PID = int32(pid)
		if st, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "stat")); err == nil {
			if r := strings.LastIndexByte(string(st), ')'); r >= 0 {
				f := strings.Fields(string(st)[r+1:])
				if len(f) > 19 {
					s.StartTime, _ = strconv.ParseUint(f[19], 10, 64)
				}
			}
		}
		out = append(out, s)
	}
	return out
}

func readEnv(path string) map[string]string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	out := map[string]string{}
	for _, entry := range strings.Split(string(raw), "\x00") {
		if k, v, ok := strings.Cut(entry, "="); ok {
			out[k] = v
		}
	}
	return out
}

// KindOf recognizes a model server from argv. Conflux's router parent is
// deliberately excluded: it has a preset file, while its model child has the
// actual --model and serves the llama.cpp-compatible telemetry endpoints.
func KindOf(argv []string) string {
	switch name := classify.LocalBackend(argv); name {
	case "llama-server", "local-brain":
		return "llama"
	case "conflux":
		if hasModelArg(argv) {
			return name
		}
	case "vllm", "ollama", "sglang", "tgi", "localai":
		return name
	case "llamafile", "llama-swap", "koboldcpp", "trtllm-serve", "tritonserver", "ovms", "tabbyapi":
		return "openai"
	}
	return ""
}

func hasModelArg(argv []string) bool {
	for _, a := range argv[1:] {
		if a == "-m" || a == "--model" || strings.HasPrefix(a, "--model=") {
			return true
		}
	}
	return false
}

// HostPort reads --host/--port (also --host=x, --port=N). A wildcard bind
// is probed on loopback.
func HostPort(argv []string, kind string) (string, int) {
	s := serverEndpoint(argv, kind, nil)
	return s.Host, s.Port
}

func validPort(value string, fallback int) int {
	n, err := strconv.ParseUint(value, 10, 16)
	if err != nil || n == 0 {
		return fallback
	}
	return int(n)
}

func serverEndpoint(argv []string, kind string, env map[string]string) Server {
	var metricsPort int
	host := "127.0.0.1"
	port := 8080
	switch kind {
	case "vllm", "openai":
		port = 8000
	case "ollama":
		port = 11434
	case "sglang":
		port = 30000
	case "tgi":
		host = env["HOSTNAME"]
		port = validPort(env["PORT"], 3000)
		metricsPort = validPort(env["PROMETHEUS_PORT"], 9000)
	}
	if kind == "openai" && len(argv) > 0 {
		switch path.Base(argv[0]) {
		case "llamafile", "llama-swap":
			port = 8080
		case "koboldcpp":
			port = 5001
		}
	}
	for i := 0; i < len(argv); i++ {
		key, value, inline := strings.Cut(argv[i], "=")
		switch key {
		case "--host", "--port", "--address":
		case "--hostname", "-p", "--prometheus-port":
			if kind != "tgi" {
				continue
			}
		default:
			continue
		}
		if !inline {
			i++
			if i >= len(argv) {
				break
			}
			value = argv[i]
		}
		switch key {
		case "--host", "--hostname":
			host = value
		case "--port", "-p":
			port = validPort(value, port)
		case "--address":
			host, port = parseEndpoint(value, host, port)
		case "--prometheus-port":
			metricsPort = validPort(value, metricsPort)
		}
	}
	if kind == "ollama" && env["OLLAMA_HOST"] != "" {
		host, port = parseEndpoint(env["OLLAMA_HOST"], host, port)
	}
	if kind == "tgi" && net.ParseIP(host) == nil {
		// TGI falls back to a wildcard bind for non-IP hostnames.
		host = "127.0.0.1"
	}
	if kind == "tgi" && host == "::" {
		host = "::1"
	}
	if host == "0.0.0.0" || host == "::" || host == "" || host == "*" {
		host = "127.0.0.1"
	}
	return Server{Kind: kind, Host: host, Port: port, MetricsPort: metricsPort}
}

func (s Server) baseURL(port int) string {
	return "http://" + net.JoinHostPort(s.Host, strconv.Itoa(port))
}

func parseEndpoint(raw, fallbackHost string, fallbackPort int) (string, int) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallbackHost, fallbackPort
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fallbackHost, fallbackPort
	}
	host := u.Hostname()
	if host == "" || host == "0.0.0.0" || host == "::" || host == "*" {
		host = "127.0.0.1"
	}
	port := fallbackPort
	if u.Port() != "" {
		if p, err := strconv.Atoi(u.Port()); err == nil && p > 0 {
			port = p
		}
	}
	return host, port
}

type slotKey struct {
	pid int32
	idx int
}

type decodeSample struct {
	n  int64
	at time.Time
}

// Poller probes servers on its own clock and keeps the last good overlays.
type Poller struct {
	ProcRoot string
	Client   *http.Client
	Interval time.Duration
	Discover func(string) []Server // tests inject
	now      func() time.Time      // tests inject; nil is time.Now

	latest atomic.Pointer[[]types.Overlay]
	mu     sync.Mutex
	static map[int32]staticInfo // per pid: things that do not change while it lives
	decode map[slotKey]decodeSample
	wg     sync.WaitGroup
}

type staticInfo struct {
	start     uint64
	model     string
	title     string // model file and quant, for servers with no unit description
	window    int64
	metricsOK bool
	checked   time.Time
}

func NewPoller(procRoot string) *Poller {
	return &Poller{
		ProcRoot: procRoot,
		Client:   &http.Client{Timeout: 1500 * time.Millisecond},
		Interval: time.Second,
		Discover: Discover,
		static:   map[int32]staticInfo{},
		decode:   map[slotKey]decodeSample{},
	}
}

func (p *Poller) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// Latest returns the overlays from the most recent completed poll.
func (p *Poller) Latest() []types.Overlay {
	if v := p.latest.Load(); v != nil {
		return *v
	}
	return nil
}

// Start runs Poll on its own goroutine until ctx is canceled.
func (p *Poller) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	iv := p.Interval
	if iv <= 0 {
		iv = time.Second
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		t := time.NewTicker(iv)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			p.Poll(ctx)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

func (p *Poller) Wait() {
	p.wg.Wait()
}

// Poll probes every server once and publishes. Servers that do not answer
// keep whatever they last said for this poll only; a server gone from
// /proc is dropped.
func (p *Poller) Poll(ctx context.Context) {
	servers := p.Discover(p.ProcRoot)
	prevByPID := map[int32][]types.Overlay{}
	for _, o := range p.Latest() {
		if o.Kind == "slot" || o.PID == 0 {
			continue
		}
		prevByPID[o.PID] = []types.Overlay{o}
	}
	const pfx = "local-pid:"
	for _, o := range p.Latest() {
		if o.Kind != "slot" || !strings.HasPrefix(o.ParentSession, pfx) {
			continue
		}
		pid, err := strconv.Atoi(o.ParentSession[len(pfx):])
		if err != nil {
			continue
		}
		prevByPID[int32(pid)] = append(prevByPID[int32(pid)], o)
	}
	live := map[int32]struct{}{}
	var out []types.Overlay
	var wg sync.WaitGroup
	var mu sync.Mutex
	now := p.clock()
	for _, s := range servers {
		live[s.PID] = struct{}{}
		wg.Add(1)
		go func(s Server) {
			defer wg.Done()
			ov, ok := p.probe(ctx, s, now)
			if !ok {
				if old := prevByPID[s.PID]; len(old) > 0 {
					ov, ok = old, true
				}
			}
			if ok {
				mu.Lock()
				out = append(out, ov...)
				mu.Unlock()
			}
		}(s)
	}
	wg.Wait()
	p.dropDecode(live)
	p.latest.Store(&out)
}

func (p *Poller) probe(ctx context.Context, s Server, now time.Time) ([]types.Overlay, bool) {
	base := s.baseURL(s.Port)
	ov := types.Overlay{PID: s.PID, StartTime: s.StartTime, Runtime: types.RuntimeLocal}
	switch s.Kind {
	case "llama", "conflux":
		return p.probeLlama(ctx, base, s, ov, now)
	case "vllm":
		o, ok := p.probeVLLM(ctx, base, s, ov)
		if !ok {
			return nil, false
		}
		return []types.Overlay{o}, true
	case "sglang":
		return p.probeSGLang(ctx, base, s, ov, now)
	case "tgi":
		return p.probeTGI(ctx, base, s, ov, now)
	case "ollama":
		return p.probeOllama(ctx, base, ov)
	case "localai", "openai":
		return p.probeOpenAI(ctx, base, s, ov)
	}
	return nil, false
}

func (p *Poller) getJSON(ctx context.Context, url string, v any) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	resp, err := p.Client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return false
	}
	return json.Unmarshal(body, v) == nil
}

// ---- llama-server ----

type llamaSlot struct {
	ID           int   `json:"id"`
	NCtx         int64 `json:"n_ctx"`
	IsProcessing bool  `json:"is_processing"`
	NPrompt      int64 `json:"n_prompt_tokens"`
	NextToken    []struct {
		NDecoded int64 `json:"n_decoded"`
	} `json:"next_token"`
}

type llamaProps struct {
	TotalSlots      int    `json:"total_slots"`
	ModelAlias      string `json:"model_alias"`
	ModelPath       string `json:"model_path"`
	ModelFtype      string `json:"model_ftype"`
	BuildInfo       string `json:"build_info"`
	EndpointMetrics bool   `json:"endpoint_metrics"`
	Defaults        struct {
		NCtx int64 `json:"n_ctx"`
	} `json:"default_generation_settings"`
}

func (p *Poller) probeLlama(ctx context.Context, base string, s Server, ov types.Overlay, now time.Time) ([]types.Overlay, bool) {
	st := p.staticFor(s)
	if st.model == "" || st.checked.IsZero() {
		var pr llamaProps
		if p.getJSON(ctx, base+"/props", &pr) {
			st.model = pr.ModelAlias
			if st.model == "" {
				st.model = modelBase(pr.ModelPath)
			}
			st.window = pr.Defaults.NCtx * int64(max(pr.TotalSlots, 1))
			st.title = modelBase(pr.ModelPath)
			if pr.ModelFtype != "" {
				st.title += " · " + pr.ModelFtype
			}
			if pr.BuildInfo != "" {
				st.title += " · " + kindLabel(s.Kind) + " " + pr.BuildInfo
			} else {
				st.title += " · " + kindLabel(s.Kind)
			}
			st.metricsOK = pr.EndpointMetrics
			st.checked = time.Now()
			p.setStatic(s, st)
		}
	}
	var slots []llamaSlot
	if !p.getJSON(ctx, base+"/slots", &slots) {
		return nil, false
	}
	var used, window int64
	busy := 0
	parent := "local-pid:" + strconv.Itoa(int(s.PID))
	children := make([]types.Overlay, 0, len(slots))
	for i, sl := range slots {
		n := sl.NPrompt
		decoded := int64(0)
		if len(sl.NextToken) > 0 {
			decoded = sl.NextToken[0].NDecoded
			n += decoded
		}
		used += n
		window += sl.NCtx
		if sl.IsProcessing {
			busy++
		}
		idx := i
		if sl.ID != 0 {
			idx = sl.ID
		}
		si := idx
		tok := n
		child := types.Overlay{
			Runtime:       types.RuntimeLocal,
			ParentSession: parent,
			Kind:          "slot",
			SlotIndex:     &si,
			Status:        "idle",
			TokensUsed:    &tok,
		}
		if sl.IsProcessing {
			child.Status = "busy"
			child.TokPerSec = p.tokPerSec(s.PID, idx, decoded, now)
		} else {
			p.noteDecode(s.PID, idx, decoded, now)
		}
		if sl.NCtx > 0 {
			w := sl.NCtx
			child.ContextWindow = &w
		}
		children = append(children, child)
	}
	if window == 0 {
		window = st.window
	}
	ov.Model = st.model
	ov.Title = st.title
	ov.TokensUsed = &used
	if window > 0 {
		w := window
		ov.ContextWindow = &w
	}
	ov.SubagentLive = busy
	ov.SubagentDeclared = len(slots)
	if busy > 0 {
		ov.Status = "busy"
	} else {
		ov.Status = "idle"
	}
	if st.metricsOK {
		if m, ok := p.metrics(ctx, base+"/metrics"); ok {
			ov.Usage = types.Usage{
				Input:  int64(m["llamacpp:prompt_tokens_total"]),
				Output: int64(m["llamacpp:tokens_predicted_total"]),
				Known:  true,
			}
			if busy > 0 {
				if rate, has := m["llamacpp:predicted_tokens_seconds"]; has && rate > 0 {
					ov.TokPerSec = &rate
				} else if rate := p.tokPerSec(s.PID, -1, int64(m["llamacpp:tokens_predicted_total"]), now); rate != nil {
					ov.TokPerSec = rate
				}
			}
		}
	}
	return append([]types.Overlay{ov}, children...), true
}

func (p *Poller) tokPerSec(pid int32, idx int, decoded int64, now time.Time) *float64 {
	key := slotKey{pid: pid, idx: idx}
	p.mu.Lock()
	defer p.mu.Unlock()
	prev, ok := p.decode[key]
	p.decode[key] = decodeSample{n: decoded, at: now}
	if !ok {
		return nil
	}
	dt := now.Sub(prev.at).Seconds()
	if dt <= 0 {
		return nil
	}
	d := decoded - prev.n
	if d < 0 {
		return nil
	}
	rate := float64(d) / dt
	return &rate
}

func (p *Poller) noteDecode(pid int32, idx int, decoded int64, now time.Time) {
	p.mu.Lock()
	p.decode[slotKey{pid: pid, idx: idx}] = decodeSample{n: decoded, at: now}
	p.mu.Unlock()
}

func (p *Poller) dropDecode(live map[int32]struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k := range p.decode {
		if _, ok := live[k.pid]; !ok {
			delete(p.decode, k)
		}
	}
}

// ---- vLLM ----

type vllmModels struct {
	Data []struct {
		ID               string `json:"id"`
		MaxModelLen      int64  `json:"max_model_len"`
		ContextLength    int64  `json:"context_length"`
		MaxContextLength int64  `json:"max_context_length"`
	} `json:"data"`
}

func (p *Poller) probeVLLM(ctx context.Context, base string, s Server, ov types.Overlay) (types.Overlay, bool) {
	st := p.staticFor(s)
	if st.checked.IsZero() {
		var vm vllmModels
		if p.getJSON(ctx, base+"/v1/models", &vm) && len(vm.Data) > 0 {
			st.model = vm.Data[0].ID
			st.window = modelWindow(vm)
			st.checked = time.Now()
			p.setStatic(s, st)
		}
	}
	m, ok := p.metrics(ctx, base+"/metrics")
	ov.Model = st.model
	if st.model != "" {
		ov.Title = "vLLM · " + st.model
	}
	if st.window > 0 {
		w := st.window
		ov.ContextWindow = &w
	}
	if !ok {
		if st.model == "" {
			return ov, false
		}
		return ov, true
	}
	if fill, has := m["vllm:gpu_cache_usage_perc"]; has {
		f := fill
		ov.ContextFill = &f
	}
	running := int(m["vllm:num_requests_running"])
	ov.SubagentLive = running
	if running > 0 {
		ov.Status = "busy"
	} else {
		ov.Status = "idle"
	}
	in, hasIn := m["vllm:prompt_tokens_total"]
	out, hasOut := m["vllm:generation_tokens_total"]
	if hasIn || hasOut {
		ov.Usage = types.Usage{Input: int64(in), Output: int64(out), Known: true}
	}
	if rate, has := m["vllm:avg_generation_throughput_toks_per_s"]; has && rate > 0 {
		ov.TokPerSec = &rate
	}
	return ov, true
}

// metrics parses a Prometheus exposition into name -> value, summing series
// that share a name (labels dropped). Counters with no samples are absent.
func (p *Poller) metrics(ctx context.Context, url string) (map[string]float64, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false
	}
	resp, err := p.Client.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, false
	}
	out := map[string]float64{}
	sc := bufio.NewScanner(io.LimitReader(resp.Body, 4<<20))
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		name := line
		if i := strings.IndexAny(line, "{ "); i >= 0 {
			name = line[:i]
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		v, err := strconv.ParseFloat(f[len(f)-1], 64)
		if err != nil {
			// "name{labels} value [timestamp]" with a timestamp: value is second-last
			if len(f) >= 3 {
				v, err = strconv.ParseFloat(f[len(f)-2], 64)
			}
			if err != nil {
				continue
			}
		}
		out[name] += v
	}
	return out, true
}

func (p *Poller) staticFor(s Server) staticInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	st, ok := p.static[s.PID]
	if !ok || st.start != s.StartTime {
		return staticInfo{start: s.StartTime}
	}
	return st
}

func (p *Poller) setStatic(s Server, st staticInfo) {
	st.start = s.StartTime
	p.mu.Lock()
	p.static[s.PID] = st
	p.mu.Unlock()
}

func modelBase(pth string) string {
	b := path.Base(pth)
	for _, ext := range []string{".gguf", ".safetensors", ".bin"} {
		b = strings.TrimSuffix(b, ext)
	}
	return b
}
