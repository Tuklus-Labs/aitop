// Package callrate turns completed model calls into one throughput figure.
//
// A remote API has no slot counter to poll, so the rate comes from what the
// agent's own session file records about each call: when the request left,
// when the reply finished, and how many output tokens the provider counted.
// The figure is end to end. Queueing, prompt processing and time to first
// token all sit inside the wall time, so it reads below a decode-only rate,
// and output counts that include hidden reasoning raise it.
package callrate

import (
	"math"
	"time"
)

// Window is how many of the most recent calls are pooled.
const Window = 10

// maxRate rejects a figure no provider produces. A rate above it means the
// timestamps were wrong, not that the model was fast.
const maxRate = 1e6

// Call is one completed model call.
type Call struct {
	Start  time.Time // when the request left
	End    time.Time // when the reply finished
	Output int64     // output tokens the provider reported for it
}

func (c Call) valid() bool {
	return !c.Start.IsZero() && c.End.After(c.Start) && c.Output >= 0
}

// Pooled is total output tokens over total wall seconds across the last
// Window valid calls, oldest first in calls. It is pooled throughput, not a
// mean of per-call rates: a long call weighs more than a short one. Nil means
// unknown, and a rate that is not positive and finite is unknown too.
func Pooled(calls []Call) *float64 {
	var tokens int64
	var seconds float64
	n := 0
	for i := len(calls) - 1; i >= 0 && n < Window; i-- {
		c := calls[i]
		if !c.valid() {
			continue
		}
		tokens += c.Output
		seconds += c.End.Sub(c.Start).Seconds()
		n++
	}
	if n == 0 || seconds <= 0 {
		return nil
	}
	rate := float64(tokens) / seconds
	if math.IsNaN(rate) || math.IsInf(rate, 0) || rate <= 0 || rate >= maxRate {
		return nil
	}
	return &rate
}

// Push appends c and keeps the newest Window calls, reusing the backing array.
func Push(calls []Call, c Call) []Call {
	calls = append(calls, c)
	if over := len(calls) - Window; over > 0 {
		calls = append(calls[:0], calls[over:]...)
	}
	return calls
}
