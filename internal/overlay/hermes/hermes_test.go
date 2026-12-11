package hermes

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Tuklus-Labs/aitop/internal/types"
)

var base = time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)

// callLine is one line as agent.conversation_loop writes it, logged sec
// seconds after base.
func callLine(sec float64, session, model string, in, out int64, latency float64) string {
	at := base.Add(time.Duration(sec * float64(time.Second))).Format(stamp)
	tag := ""
	if session != "" {
		tag = " [" + session + "]"
	}
	return fmt.Sprintf("%s INFO%s agent.conversation_loop: API call #7: model=%s provider=ollama-cloud in=%d out=%d total=%d latency=%.1fs cache=10/%d (1%%) id=chatcmpl-x\n",
		at, tag, model, in, out, in+out, latency, in)
}

// world is a fake /proc plus one Hermes home.
type world struct {
	t        *testing.T
	procRoot string
	home     string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, procRoot: t.TempDir(), home: filepath.Join(t.TempDir(), "hermes-home")}
	if err := os.MkdirAll(filepath.Join(w.home, "logs"), 0755); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *world) env(pid int, kv ...string) {
	w.t.Helper()
	dir := filepath.Join(w.procRoot, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "environ"), []byte(strings.Join(kv, "\x00")+"\x00"), 0644); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) gateway(home string, pid int, kind string, extra ...string) {
	w.t.Helper()
	body := fmt.Sprintf(`{"pid":%d,"kind":%q,"hermes_home":%q,"gateway_state":"running","active_agents":1%s}`, pid, kind, w.home, strings.Join(extra, ""))
	if err := os.WriteFile(filepath.Join(home, "gateway_state.json"), []byte(body), 0644); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) log(rel, body string) string {
	w.t.Helper()
	path := filepath.Join(w.home, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		w.t.Fatal(err)
	}
	return path
}

func appendTo(t *testing.T, path, body string) {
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

func newCollector() *Collector {
	c := New()
	c.loc = time.UTC
	return c
}

var gw = types.Process{PID: 100, StartTime: 77, Comm: "hermes"}

// standard is the usual set: gateway pid 100 started with this home.
func (w *world) standard() []types.Process {
	w.env(100, "HOME=/home/u", "HERMES_HOME="+w.home)
	w.gateway(w.home, 100, "hermes-gateway")
	return []types.Process{gw}
}

func one(t *testing.T, ovs []types.Overlay) types.Overlay {
	t.Helper()
	if len(ovs) != 1 {
		t.Fatalf("setup: %d overlays, want 1: %+v", len(ovs), ovs)
	}
	return ovs[0]
}

func wantRate(t *testing.T, rule string, got *float64, want float64) {
	t.Helper()
	if got == nil || *got < want-0.001 || *got > want+0.001 {
		v := "nil"
		if got != nil {
			v = strconv.FormatFloat(*got, 'f', 4, 64)
		}
		t.Fatalf("%s violated: got %s want %.4f", rule, v, want)
	}
}

func TestParseCallReadsTheLineHermesWrites(t *testing.T) {
	line := "2026-12-05 00:17:09,793 INFO [example-session] agent.conversation_loop: API call #71: model=model-a provider=openai-api in=3200 out=240 total=3440 latency=10.5s cache=1600/3200 (50%) write=120 id=resp_example"
	id, c, ok := parseCall([]byte(line), time.UTC)
	end := time.Date(2026, 12, 5, 0, 17, 9, 793e6, time.UTC)
	if !ok || id != "example-session" || c.model != "model-a" || c.prompt != 3200 || c.Output != 240 ||
		!c.End.Equal(end) || !c.Start.Equal(end.Add(-10500*time.Millisecond)) {
		t.Fatalf("hermes-call-line-fields violated: ok=%v id=%q %+v", ok, id, c)
	}
	// No session tag is a session of its own, not a dropped call.
	untagged := "2026-12-05 00:17:09,793 INFO agent.conversation_loop: API call #3: model=model-b provider=ollama-cloud in=10 out=20 total=30 latency=2.0s"
	if id, _, ok := parseCall([]byte(untagged), time.UTC); !ok || id != "" {
		t.Fatalf("hermes-untagged-line-is-read violated: ok=%v id=%q", ok, id)
	}
}

// A provider that reports no usage logs the call with question marks. It is
// still a call of that session on that model, at that time; it has no tokens
// to rate.
func TestParseCallKeepsACallWithoutUsageAsUnrated(t *testing.T) {
	line := "2026-12-04 15:13:02,714 INFO [s9] agent.conversation_loop: API call #10: model=example-model provider=example-provider in=? out=? total=? latency=22.3s usage=unavailable"
	id, c, ok := parseCall([]byte(line), time.UTC)
	if !ok || id != "s9" || c.rated || c.model != "example-model" || c.prompt != 0 || !c.End.Equal(time.Date(2026, 12, 4, 15, 13, 2, 714e6, time.UTC)) {
		t.Fatalf("hermes-call-without-usage-is-an-unrated-call violated: ok=%v id=%q %+v", ok, id, c)
	}
}

// The same logger mentions API calls by number in other lines. Only the usage
// line is a call, and a latency no call has is not one either.
func TestParseCallRejectsWhatIsNotACallLine(t *testing.T) {
	head := "2026-12-05 00:17:09,793 INFO [s] agent.conversation_loop: "
	cases := map[string]string{
		"outer loop error": "2026-12-05 00:17:09,793 ERROR [s] agent.conversation_loop: Outer loop error in API call #4",
		"api error":        "2026-12-05 00:17:09,793 WARNING [s] agent.conversation_loop: Retrying after rate limit during API call #4 (attempt 2) model=m out=5 latency=3.2s",
		// The nearest miss: number, colon and fields, but the message does not begin with "API call".
		"error with text":  "2026-12-05 00:17:09,793 ERROR [s] agent.conversation_loop: Error during API call #4: model=m gave out=5 after latency=3.2s",
		"no number":        head + "API call #: model=m provider=p in=1 out=5 total=6 latency=3.2s",
		"no latency":       head + "API call #4: model=m provider=p in=1 out=5 total=6",
		"bad latency":      head + "API call #4: model=m provider=p in=1 out=5 total=6 latency=fast",
		"nan latency":      head + "API call #4: model=m provider=p in=1 out=5 total=6 latency=nans",
		"inf latency":      head + "API call #4: model=m provider=p in=1 out=5 total=6 latency=infs",
		"absurd latency":   head + "API call #4: model=m provider=p in=1 out=5 total=6 latency=1e30s",
		"negative latency": head + "API call #4: model=m provider=p in=1 out=5 total=6 latency=-3.0s",
		"negative out":     head + "API call #4: model=m provider=p in=1 out=-5 total=6 latency=3.2s",
		"no out":           head + "API call #4: model=m provider=p in=1 total=6 latency=3.2s",
		"other logger":     "2026-12-05 00:17:09,793 INFO [s] agent.turn_recovery: API call #4: model=m provider=p in=1 out=5 total=6 latency=3.2s",
		"no stamp":         "INFO [s] agent.conversation_loop: API call #4: model=m provider=p in=1 out=5 total=6 latency=3.2s and some more text",
		"not that line":    head + "Compression budget rearmed after provider-confirmed recovery",
		"short":            "API call #4",
	}
	for name, line := range cases {
		if id, c, ok := parseCall([]byte(line), time.UTC); ok {
			t.Errorf("hermes-only-the-usage-line-is-a-call violated (%s): id=%q %+v", name, id, c)
		}
	}
}

// Two sessions in one gateway's log. The row is the gateway, it shows the
// session that called last, and its rate is that session's tokens over that
// session's latencies: b is 50+150+10 tokens in 1+3+2 s = 35. Session a alone
// is 400/10 = 40, and both together 610/16 = 38.1.
func TestCollectRatesTheGatewayFromItsLatestSession(t *testing.T) {
	w := newWorld(t)
	procs := w.standard()
	w.log("logs/agent.log",
		callLine(10, "a", "model-a", 9000, 100, 4)+
			callLine(20, "a", "model-a", 9100, 300, 6)+
			"2026-12-05 00:00:25,000 INFO hermes_cli.mem_trim: memory trim: nothing to see\n"+
			callLine(30, "b", "model-c", 5000, 50, 1)+
			callLine(40, "b", "model-c", 5200, 150, 3)+
			callLine(50, "b", "model-c", 5400, 10, 2))
	ov := one(t, newCollector().Collect(w.procRoot, procs))
	// The mean of b's per-call rates is (50+50+5)/3 = 35 as well: pooling is
	// pinned by callrate's own tests. This test pins which calls are pooled.
	wantRate(t, "hermes-rate-is-the-latest-sessions-calls", ov.TokPerSec, 35)
	if ov.PID != 100 || ov.StartTime != 77 || ov.Runtime != types.RuntimeHermes || ov.SessionID != "b" || ov.Model != "model-c" {
		t.Fatalf("hermes-row-is-the-gateway-showing-its-latest-session violated: %+v", ov)
	}
	if ov.TokensUsed == nil || *ov.TokensUsed != 5400 {
		t.Fatalf("hermes-tokens-are-the-latest-calls-prompt violated: %v", ov.TokensUsed)
	}
	if !ov.UpdatedAt.Equal(base.Add(50 * time.Second)) {
		t.Fatalf("hermes-updated-at-is-the-latest-call violated: %v", ov.UpdatedAt)
	}
}

// Who is the gateway comes from the home's state file, and only a live Hermes
// process can be it.
func TestCollectFindsTheGatewayThroughTheHomesStateFile(t *testing.T) {
	log := callLine(10, "a", "model-b", 100, 100, 2)
	t.Run("a dashboard shares the home: the overlay still goes to the gateway", func(t *testing.T) {
		w := newWorld(t)
		procs := append(w.standard(), types.Process{PID: 200, StartTime: 5, Comm: "hermes"})
		w.env(200, "HERMES_HOME="+w.home)
		w.log("logs/agent.log", log)
		if ov := one(t, newCollector().Collect(w.procRoot, procs)); ov.PID != 100 {
			t.Fatalf("hermes-overlay-goes-to-the-gateway-pid violated: pid %d", ov.PID)
		}
	})
	t.Run("a mode home mirrors the state file: still one overlay", func(t *testing.T) {
		w := newWorld(t)
		procs := w.standard()
		mode := filepath.Join(t.TempDir(), "phone")
		if err := os.Mkdir(mode, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(w.home, "gateway_state.json"), filepath.Join(mode, "gateway_state.json")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(w.home, "logs"), filepath.Join(mode, "logs")); err != nil {
			t.Fatal(err)
		}
		w.env(200, "HERMES_HOME="+mode)
		procs = append(procs, types.Process{PID: 200, StartTime: 5, Comm: "hermes"})
		w.log("logs/agent.log", log)
		c := newCollector()
		if ov := one(t, c.Collect(w.procRoot, procs)); ov.PID != 100 {
			t.Fatalf("hermes-mirrored-home-names-the-same-gateway violated: pid %d", ov.PID)
		}
		if len(c.logs) != 1 {
			t.Fatalf("hermes-a-log-reached-two-ways-is-one-log violated: %d logs tracked", len(c.logs))
		}
	})
	t.Run("the state file names a process that is gone", func(t *testing.T) {
		w := newWorld(t)
		w.env(200, "HERMES_HOME="+w.home)
		w.gateway(w.home, 100, "hermes-gateway")
		w.log("logs/agent.log", log)
		if ovs := newCollector().Collect(w.procRoot, []types.Process{{PID: 200, StartTime: 5, Comm: "hermes"}}); len(ovs) != 0 {
			t.Fatalf("hermes-dead-gateway-gets-no-overlay violated: %+v", ovs)
		}
	})
	t.Run("the state file is not a gateway's", func(t *testing.T) {
		w := newWorld(t)
		procs := w.standard()
		w.gateway(w.home, 100, "hermes-dashboard")
		w.log("logs/agent.log", log)
		if ovs := newCollector().Collect(w.procRoot, procs); len(ovs) != 0 {
			t.Fatalf("hermes-only-a-gateway-state-file-names-a-gateway violated: %+v", ovs)
		}
	})
	t.Run("no HERMES_HOME: the process's own ~/.hermes", func(t *testing.T) {
		w := newWorld(t)
		user := filepath.Dir(w.home)
		if err := os.Rename(w.home, filepath.Join(user, ".hermes")); err != nil {
			t.Fatal(err)
		}
		w.home = filepath.Join(user, ".hermes")
		w.env(100, "HOME="+user, "PATH=/bin")
		w.gateway(w.home, 100, "hermes-gateway")
		w.log("logs/agent.log", log)
		wantRate(t, "hermes-default-home-is-home-dot-hermes", one(t, newCollector().Collect(w.procRoot, []types.Process{gw})).TokPerSec, 50)
	})
	t.Run("the classifier named it Hermes though its comm is python3", func(t *testing.T) {
		w := newWorld(t)
		w.standard()
		w.log("logs/agent.log", log)
		p := types.Process{PID: 100, StartTime: 77, Comm: "python3", Runtime: types.RuntimeHermes}
		if ov := one(t, newCollector().Collect(w.procRoot, []types.Process{p})); ov.PID != 100 {
			t.Fatalf("hermes-process-is-comm-or-classified violated: %+v", ov)
		}
	})
}

// An environment holds tokens. Only a Hermes process's is opened.
func TestCollectOpensNoOtherProgramsEnvironment(t *testing.T) {
	w := newWorld(t)
	procs := w.standard()
	for pid := 201; pid <= 203; pid++ {
		w.env(pid, "HERMES_HOME="+w.home, "SECRET=do-not-read")
	}
	procs = append(procs, types.Process{PID: 201, StartTime: 1, Comm: "zsh"}, types.Process{PID: 202, StartTime: 1, Comm: "claude", Runtime: types.RuntimeClaude}, types.Process{PID: 203, StartTime: 1, Comm: "node"})
	c := newCollector()
	var opened []string
	c.envFn = func(path string) ([]byte, error) {
		opened = append(opened, path)
		return os.ReadFile(path)
	}
	c.Collect(w.procRoot, procs)
	c.Collect(w.procRoot, procs)
	if want := []string{filepath.Join(w.procRoot, "100", "environ")}; !reflect.DeepEqual(opened, want) {
		t.Fatalf("hermes-opens-only-hermes-environments-once violated: opened %v, want %v", opened, want)
	}
}

// A named profile has its own log under the home. The session that called
// last is shown wherever it was logged.
func TestCollectReadsProfileLogs(t *testing.T) {
	w := newWorld(t)
	procs := w.standard()
	w.log("logs/agent.log", callLine(10, "default-session", "model-a", 100, 100, 4))
	w.log("profiles/alpha/logs/agent.log", callLine(20, "alpha-session", "model-c", 200, 893, 2.9))
	ov := one(t, newCollector().Collect(w.procRoot, procs))
	if ov.SessionID != "alpha-session" || ov.Model != "model-c" {
		t.Fatalf("hermes-profile-logs-are-read violated: %+v", ov)
	}
	wantRate(t, "hermes-profile-session-rate", ov.TokPerSec, 893/2.9)
}

func kept(c *Collector, path, session string) int {
	real, _ := filepath.EvalSymlinks(path)
	st := c.logs[real]
	if st == nil || st.sessions[session] == nil {
		return 0
	}
	return len(st.sessions[session].calls)
}

// The log is read once. A refresh with nothing new counts nothing again, an
// appended call joins the pool, a torn last line waits for its newline, and
// only the newest ten calls of a session are kept.
func TestCollectCountsEachLoggedCallOnce(t *testing.T) {
	w := newWorld(t)
	procs := w.standard()
	path := w.log("logs/agent.log", callLine(10, "a", "model-b", 100, 200, 4))
	c := newCollector()
	wantRate(t, "setup", one(t, c.Collect(w.procRoot, procs)).TokPerSec, 50)
	wantRate(t, "hermes-rate-stable-on-an-unchanged-log", one(t, c.Collect(w.procRoot, procs)).TokPerSec, 50)
	if n := kept(c, path, "a"); n != 1 {
		t.Fatalf("hermes-call-counted-once violated: %d calls after two reads of one line", n)
	}
	appendTo(t, path, callLine(20, "a", "model-b", 100, 400, 6))
	wantRate(t, "hermes-appended-call-joins-the-pool", one(t, c.Collect(w.procRoot, procs)).TokPerSec, 60)
	torn := callLine(30, "a", "model-b", 100, 100, 2)
	appendTo(t, path, torn[:len(torn)-7])
	wantRate(t, "hermes-torn-line-waits", one(t, c.Collect(w.procRoot, procs)).TokPerSec, 60)
	appendTo(t, path, torn[len(torn)-7:])
	wantRate(t, "hermes-torn-line-counts-when-complete", one(t, c.Collect(w.procRoot, procs)).TokPerSec, 700.0/12.0)
	var more string
	for i := 0; i < 12; i++ {
		more += callLine(100+float64(i), "a", "model-b", 100, 300, 1)
	}
	appendTo(t, path, more)
	wantRate(t, "hermes-window-is-the-newest-ten", one(t, c.Collect(w.procRoot, procs)).TokPerSec, 300)
	if n := kept(c, path, "a"); n != 10 {
		t.Fatalf("hermes-session-state-is-bounded violated: %d calls kept", n)
	}
}

// A log is first read one tail back, not from its beginning: what a gateway
// did days ago is not on the row. When the log is rotated, the new file is
// read from its start and the calls already counted stay.
func TestCollectReadsATailAndFollowsRotation(t *testing.T) {
	w := newWorld(t)
	procs := w.standard()
	old := callLine(1, "ancient", "model-a", 100, 999, 1)
	pad := strings.Repeat("2026-12-05 00:00:02,000 INFO hermes_cli.mem_trim: "+strings.Repeat("x", 180)+"\n", (tailBytes/230)+50)
	path := w.log("logs/agent.log", old+pad+callLine(10, "a", "model-b", 100, 200, 4))
	c := newCollector()
	ov := one(t, c.Collect(w.procRoot, procs))
	if ov.SessionID != "a" || kept(c, path, "ancient") != 0 {
		t.Fatalf("hermes-first-read-is-one-tail violated: session %q, %d ancient calls kept", ov.SessionID, kept(c, path, "ancient"))
	}
	// Rotation: agent.log starts again, smaller.
	if err := os.WriteFile(path, []byte(callLine(20, "a", "model-b", 100, 400, 6)), 0644); err != nil {
		t.Fatal(err)
	}
	wantRate(t, "hermes-rotated-log-is-read-from-its-start", one(t, c.Collect(w.procRoot, procs)).TokPerSec, 60)
	// More than one tail arrives between two refreshes: the middle is skipped.
	appendTo(t, path, callLine(30, "skipped", "model-b", 100, 77777, 1)+pad+callLine(40, "a", "model-b", 100, 100, 2))
	ov = one(t, c.Collect(w.procRoot, procs))
	wantRate(t, "hermes-catches-up-from-one-tail-back", ov.TokPerSec, 700.0/12.0)
	if kept(c, path, "skipped") != 0 {
		t.Fatalf("hermes-catches-up-from-one-tail-back violated: the skipped middle was read")
	}
}

// The sessions remembered per log are bounded, oldest first out.
func TestCollectBoundsTheSessionsItRemembers(t *testing.T) {
	w := newWorld(t)
	procs := w.standard()
	var body string
	for i := 0; i < maxSessions+20; i++ {
		body += callLine(float64(i), "s"+strconv.Itoa(i), "model-b", 100, 100, 2)
	}
	path := w.log("logs/agent.log", body)
	c := newCollector()
	ov := one(t, c.Collect(w.procRoot, procs))
	real, _ := filepath.EvalSymlinks(path)
	if n := len(c.logs[real].sessions); n != maxSessions || ov.SessionID != "s"+strconv.Itoa(maxSessions+19) || kept(c, path, "s0") != 0 {
		t.Fatalf("hermes-sessions-remembered-are-bounded violated: %d sessions kept, row shows %q", n, ov.SessionID)
	}
}

// State belongs to the gateways that are alive. When the gateway goes, its
// log is forgotten; another /proc is another machine.
func TestCollectForgetsWhatNoLiveGatewayOwns(t *testing.T) {
	w := newWorld(t)
	procs := w.standard()
	w.log("logs/agent.log", callLine(10, "a", "model-b", 100, 200, 4))
	c := newCollector()
	one(t, c.Collect(w.procRoot, procs))
	if ovs := c.Collect(w.procRoot, nil); len(ovs) != 0 || len(c.logs) != 0 || len(c.homes) != 0 {
		t.Fatalf("hermes-state-follows-the-live-gateways violated: %d overlays, %d logs, %d homes", len(ovs), len(c.logs), len(c.homes))
	}
	other := newWorld(t)
	other.env(100, "HERMES_HOME="+other.home)
	other.gateway(other.home, 100, "hermes-gateway")
	other.log("logs/agent.log", callLine(10, "elsewhere", "model-b", 100, 300, 3))
	one(t, c.Collect(w.procRoot, procs))
	if ov := one(t, c.Collect(other.procRoot, []types.Process{gw})); ov.SessionID != "elsewhere" {
		t.Fatalf("hermes-homes-start-over-on-another-proc-root violated: %+v", ov)
	}
}

// A gateway that has logged no call has nothing to say, and says nothing.
func TestCollectUnknownStaysAbsent(t *testing.T) {
	w := newWorld(t)
	procs := w.standard()
	w.log("logs/agent.log", "2026-12-05 00:00:02,000 INFO run_agent: OpenAI client created\n")
	if ovs := newCollector().Collect(w.procRoot, procs); len(ovs) != 0 {
		t.Fatalf("hermes-no-logged-call-no-overlay violated: %+v", ovs)
	}
	// A call logged with a latency that rounds to zero has no duration to rate.
	w.log("logs/agent.log", callLine(10, "a", "model-b", 100, 5, 0))
	ov := one(t, newCollector().Collect(w.procRoot, procs))
	if ov.TokPerSec != nil || ov.Model != "model-b" {
		t.Fatalf("hermes-zero-latency-call-has-no-rate violated: rate=%v model=%q", ov.TokPerSec, ov.Model)
	}
}

// A session on a provider that reports no usage is still the session the
// gateway is on. The row shows it, with its model and no rate, and not an
// older session that happens to have numbers.
func TestCollectShowsASessionThatLogsNoUsage(t *testing.T) {
	w := newWorld(t)
	procs := w.standard()
	noUsage := func(sec float64, session, model string) string {
		at := base.Add(time.Duration(sec * float64(time.Second))).Format(stamp)
		return at + " INFO [" + session + "] agent.conversation_loop: API call #3: model=" + model + " provider=example-provider in=? out=? total=? latency=22.3s usage=unavailable\n"
	}
	w.log("logs/agent.log",
		callLine(10, "old", "model-a", 9000, 400, 4)+
			noUsage(100, "muse", "example-model")+
			noUsage(130, "muse", "example-model"))
	ov := one(t, newCollector().Collect(w.procRoot, procs))
	if ov.SessionID != "muse" || ov.Model != "example-model" || ov.TokPerSec != nil || ov.TokensUsed != nil {
		t.Fatalf("hermes-session-without-usage-is-shown-unrated violated: session=%q model=%q rate=%v tokens=%v", ov.SessionID, ov.Model, ov.TokPerSec, ov.TokensUsed)
	}
}

// A rate belongs to a model. When a session changes model its rate starts
// again from that model's calls: 400 tokens in 4 s on the first model is not
// the speed of the second, whose one call is 90 tokens in 3 s. A call without
// usage on the same model leaves the rate alone.
func TestCollectRateStartsAgainWhenTheModelChanges(t *testing.T) {
	w := newWorld(t)
	procs := w.standard()
	path := w.log("logs/agent.log", callLine(10, "a", "model-a", 9000, 400, 4)+callLine(20, "a", "model-b", 9100, 90, 3))
	c := newCollector()
	ov := one(t, c.Collect(w.procRoot, procs))
	wantRate(t, "hermes-rate-is-the-current-models-calls", ov.TokPerSec, 30)
	if ov.Model != "model-b" {
		t.Fatalf("setup: model %q", ov.Model)
	}
	at := base.Add(30 * time.Second).Format(stamp)
	appendTo(t, path, at+" INFO [a] agent.conversation_loop: API call #3: model=model-b provider=ollama-cloud in=? out=? total=? latency=2.0s usage=unavailable\n")
	ov = one(t, c.Collect(w.procRoot, procs))
	wantRate(t, "hermes-unrated-call-on-the-same-model-keeps-the-rate", ov.TokPerSec, 30)
	if ov.TokensUsed == nil || *ov.TokensUsed != 9100 {
		t.Fatalf("hermes-unrated-call-keeps-the-known-prompt violated: %v", ov.TokensUsed)
	}
}

// A state file outlives its gateway. After a reboot its pid can belong to
// another Hermes process; the start time in the file says it is not that one.
func TestCollectIgnoresAStateFileForAnotherProcessWithThatPID(t *testing.T) {
	w := newWorld(t)
	w.env(100, "HERMES_HOME="+w.home)
	w.log("logs/agent.log", callLine(10, "a", "model-b", 100, 100, 2))
	w.gateway(w.home, 100, "hermes-gateway", `,"start_time":5716325`)
	if ovs := newCollector().Collect(w.procRoot, []types.Process{gw}); len(ovs) != 0 {
		t.Fatalf("hermes-state-file-start-time-must-match-the-process violated: %+v (the process started at 77, the file says 5716325)", ovs)
	}
	w.gateway(w.home, 100, "hermes-gateway", `,"start_time":77`)
	if ov := one(t, newCollector().Collect(w.procRoot, []types.Process{gw})); ov.PID != 100 {
		t.Fatalf("hermes-matching-start-time-is-the-gateway violated: %+v", ov)
	}
}

// A gateway that states the profiles it serves owns those logs and no others.
// Here the main gateway serves default and alpha; beta has its own gateway
// with its own home under profiles/. Each row shows its own session, whichever
// pid is lower, and the name "../x" in a state file reads nothing outside.
func TestCollectGivesEachGatewayTheProfilesItServes(t *testing.T) {
	for _, pids := range [][2]int{{100, 200}, {200, 100}} {
		w := newWorld(t)
		mainPID, betaPID := pids[0], pids[1]
		beta := filepath.Join(w.home, "profiles", "beta")
		w.log("logs/agent.log", callLine(10, "default-s", "model-a", 100, 100, 4))
		w.log("profiles/alpha/logs/agent.log", callLine(20, "alpha-s", "model-b", 100, 100, 2))
		w.log("profiles/beta/logs/agent.log", callLine(30, "beta-s", "model-c", 100, 300, 2))
		w.log("x/logs/agent.log", callLine(40, "outside", "model-b", 100, 100, 1))
		w.env(mainPID, "HERMES_HOME="+w.home)
		w.env(betaPID, "HERMES_HOME="+beta)
		w.gateway(w.home, mainPID, "hermes-gateway", `,"served_profiles":["default","alpha","../x",""]`)
		body := fmt.Sprintf(`{"pid":%d,"kind":"hermes-gateway","hermes_home":%q,"served_profiles":["default"]}`, betaPID, beta)
		if err := os.WriteFile(filepath.Join(beta, "gateway_state.json"), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
		procs := []types.Process{{PID: int32(mainPID), StartTime: 1, Comm: "hermes"}, {PID: int32(betaPID), StartTime: 2, Comm: "hermes"}}
		got := map[int32]string{}
		for _, ov := range newCollector().Collect(w.procRoot, procs) {
			got[ov.PID] = ov.SessionID
		}
		want := map[int32]string{int32(mainPID): "alpha-s", int32(betaPID): "beta-s"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("hermes-each-gateway-reads-the-profiles-it-serves violated (main pid %d, beta pid %d): got %v want %v", mainPID, betaPID, got, want)
		}
	}
}

// A gateway runs sessions side by side. The row stays on the session it shows
// while that session is still calling, and moves when it has been quiet for a
// minute and another has called.
func TestCollectRowStaysOnASessionWhileItIsCalling(t *testing.T) {
	w := newWorld(t)
	procs := w.standard()
	path := w.log("logs/agent.log", callLine(10, "a", "model-a", 100, 400, 4))
	c := newCollector()
	shown := func(when string, want string) {
		t.Helper()
		if ov := one(t, c.Collect(w.procRoot, procs)); ov.SessionID != want {
			t.Fatalf("hermes-row-stays-on-a-session-while-it-calls violated (%s): row shows %q, want %q", when, ov.SessionID, want)
		}
	}
	shown("first sight", "a")
	appendTo(t, path, callLine(15, "b", "model-b", 100, 100, 1))
	shown("b calls 5 s after a", "a")
	appendTo(t, path, callLine(20, "a", "model-a", 100, 400, 4)+callLine(25, "b", "model-b", 100, 100, 1))
	shown("both keep calling", "a")
	appendTo(t, path, callLine(80, "b", "model-b", 100, 100, 1))
	shown("a quiet for exactly a minute", "a")
	appendTo(t, path, callLine(81, "b", "model-b", 100, 100, 1))
	shown("a quiet for more than a minute", "b")
	appendTo(t, path, callLine(90, "a", "model-a", 100, 400, 4))
	shown("a calls again while b is current", "b")
	// A new collector has no row to stay on: it shows the latest.
	if ov := one(t, newCollector().Collect(w.procRoot, procs)); ov.SessionID != "a" {
		t.Fatalf("hermes-first-sight-shows-the-latest-session violated: %q", ov.SessionID)
	}
}

// A rotated log can already be longer than the place the old one was left at.
// It is another file: it is read from its start, not from the old offset.
func TestCollectReadsARotatedLogThatOutgrewTheOldOffset(t *testing.T) {
	w := newWorld(t)
	procs := w.standard()
	path := w.log("logs/agent.log", callLine(10, "a", "model-b", 100, 200, 4))
	c := newCollector()
	wantRate(t, "setup", one(t, c.Collect(w.procRoot, procs)).TokPerSec, 50)
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	// Four calls in the new file, the first of them inside the old offset.
	var body string
	for i := 0; i < 4; i++ {
		body += callLine(20+float64(i), "a", "model-b", 100, 300, 1)
	}
	w.log("logs/agent.log", body)
	ov := one(t, c.Collect(w.procRoot, procs))
	wantRate(t, "hermes-rotated-log-is-another-file", ov.TokPerSec, 1400.0/8.0)
	if n := kept(c, path, "a"); n != 5 {
		t.Fatalf("hermes-rotated-log-is-another-file violated: %d calls kept, want 5 (1 from before, 4 new)", n)
	}
}

// Older gateways do not state the profiles they serve. A profile with its own
// gateway keeps its home under the main one, so both can reach its log: the
// main gateway by looking through profiles/, the profile's gateway as its own
// logs/. The log is rated once, on the gateway whose home it is in, whichever
// pid is lower; the main gateway shows its own session.
func TestCollectRatesASharedLogOnTheGatewayNearestToIt(t *testing.T) {
	for _, pids := range [][2]int{{100, 200}, {200, 100}} {
		w := newWorld(t)
		mainPID, profPID := pids[0], pids[1]
		prof := filepath.Join(w.home, "profiles", "p")
		w.log("logs/agent.log", callLine(10, "main-s", "model-a", 100, 100, 4))
		w.log("profiles/p/logs/agent.log", callLine(30, "p-s", "model-b", 100, 300, 2))
		w.env(mainPID, "HERMES_HOME="+w.home)
		w.env(profPID, "HERMES_HOME="+prof)
		w.gateway(w.home, mainPID, "hermes-gateway")
		body := fmt.Sprintf(`{"pid":%d,"kind":"hermes-gateway","hermes_home":%q}`, profPID, prof)
		if err := os.WriteFile(filepath.Join(prof, "gateway_state.json"), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
		procs := []types.Process{{PID: int32(mainPID), StartTime: 1, Comm: "hermes"}, {PID: int32(profPID), StartTime: 2, Comm: "hermes"}}
		got := map[int32]string{}
		for _, ov := range newCollector().Collect(w.procRoot, procs) {
			got[ov.PID] = ov.SessionID
		}
		want := map[int32]string{int32(mainPID): "main-s", int32(profPID): "p-s"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("hermes-a-shared-log-is-rated-on-the-nearest-gateway violated (main pid %d, profile pid %d): got %v want %v", mainPID, profPID, got, want)
		}
	}
}
