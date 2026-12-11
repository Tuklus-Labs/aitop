package callrate

import (
	"math"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 5, 4, 0, 0, 0, time.UTC)

// call starts at t0+startS and runs for durS seconds.
func call(startS, durS float64, out int64) Call {
	start := t0.Add(time.Duration(startS * float64(time.Second)))
	return Call{Start: start, End: start.Add(time.Duration(durS * float64(time.Second))), Output: out}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// 200 tokens in 4 s, 50 in 6 s, 600 in 10 s. Pooled is 850/20 = 42.5. The
// mean of the three per-call rates is (50 + 8.33 + 60)/3 = 39.4, so the two
// formulas cannot be confused by this fixture.
func TestPooledIsTotalTokensOverTotalSeconds(t *testing.T) {
	got := Pooled([]Call{call(0, 4, 200), call(10, 6, 50), call(20, 10, 600)})
	if got == nil || !near(*got, 42.5) {
		t.Fatalf("callrate-pooled-not-mean-of-ratios violated: got %v want 42.5", deref(got))
	}
}

func TestPooledUsesOnlyTheNewestWindow(t *testing.T) {
	// Two old slow calls (1 tok/s) followed by Window fast ones (100 tok/s).
	calls := []Call{call(0, 100, 100), call(100, 100, 100)}
	for i := 0; i < Window; i++ {
		calls = append(calls, call(1000+float64(i), 1, 100))
	}
	got := Pooled(calls)
	if got == nil || !near(*got, 100) {
		t.Fatalf("callrate-window-is-newest-%d violated: got %v want 100 (old calls leaked in)", Window, deref(got))
	}
}

func TestPooledUnknownStaysNil(t *testing.T) {
	cases := map[string][]Call{
		"no calls":         nil,
		"zero duration":    {{Start: t0, End: t0, Output: 50}},
		"end before start": {{Start: t0.Add(time.Second), End: t0, Output: 50}},
		"no start":         {{End: t0, Output: 50}},
		"negative output":  {call(0, 1, -5)},
		"zero output only": {call(0, 3, 0)},
		"absurd rate":      {{Start: t0, End: t0.Add(time.Microsecond), Output: 5000}},
	}
	for name, calls := range cases {
		if got := Pooled(calls); got != nil {
			t.Errorf("callrate-unknown-is-nil violated (%s): got %v", name, *got)
		}
	}
}

// A call with zero output still costs its seconds, as a pooled figure demands.
func TestPooledKeepsZeroOutputSeconds(t *testing.T) {
	got := Pooled([]Call{call(0, 5, 100), call(10, 5, 0)})
	if got == nil || !near(*got, 10) {
		t.Fatalf("callrate-zero-output-call-costs-its-seconds violated: got %v want 10", deref(got))
	}
}

// Invalid calls are skipped without using up the Window. One slow valid call,
// nine fast ones, then three invalid: all ten valid calls pool to 1000/109.
// Counting the invalid three toward the Window would drop the slow call and
// two fast ones and report 100.
func TestPooledInvalidCallsDoNotUseUpTheWindow(t *testing.T) {
	calls := []Call{call(0, 100, 100)}
	for i := 0; i < Window-1; i++ {
		calls = append(calls, call(200+float64(i)*2, 1, 100))
	}
	for i := 0; i < 3; i++ {
		calls = append(calls, Call{Start: t0, End: t0, Output: 100})
	}
	got := Pooled(calls)
	if got == nil || !near(*got, 1000.0/109.0) {
		t.Fatalf("callrate-invalid-calls-do-not-use-up-the-window violated: got %v want %v", deref(got), 1000.0/109.0)
	}
}

// A negative count is not a call. Pooling it would subtract from the others:
// 100 over 5 s is 20, and with the bad call folded in it reads 5.
func TestPooledSkipsNegativeOutput(t *testing.T) {
	got := Pooled([]Call{call(0, 5, 100), call(10, 5, -50)})
	if got == nil || !near(*got, 20) {
		t.Fatalf("callrate-negative-output-is-not-a-call violated: got %v want 20", deref(got))
	}
}

func TestPushKeepsNewestWindow(t *testing.T) {
	var calls []Call
	for i := 0; i < Window+5; i++ {
		calls = Push(calls, call(float64(i), 1, int64(i)))
	}
	if len(calls) != Window {
		t.Fatalf("callrate-push-caps-at-window violated: len %d", len(calls))
	}
	if calls[0].Output != 5 || calls[Window-1].Output != int64(Window+4) {
		t.Fatalf("callrate-push-keeps-newest violated: first %d last %d", calls[0].Output, calls[Window-1].Output)
	}
}

func deref(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}
