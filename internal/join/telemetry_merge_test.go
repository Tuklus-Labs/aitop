package join

import (
	"testing"

	"github.com/Tuklus-Labs/aitop/internal/types"
)

func TestMergeKeepsInferenceTelemetry(t *testing.T) {
	tokens := int64(1234)
	window := int64(32768)
	fill := 0.375
	rate := 88.5
	unit := types.Overlay{PID: 42, Runtime: types.RuntimeLocal, Title: "unit description"}
	telemetry := types.Overlay{
		PID:           42,
		Runtime:       types.RuntimeLocal,
		Model:         "Example-Model",
		TokensUsed:    &tokens,
		ContextWindow: &window,
		ContextFill:   &fill,
		TokPerSec:     &rate,
		Usage:         types.Usage{Input: 5000, Output: 700, Known: true},
		WindowSource:  "table",
	}
	got := merge(unit, telemetry)
	if got.Model != "Example-Model" || got.TokensUsed == nil || *got.TokensUsed != tokens {
		t.Fatalf("merge-model-occupancy violated: %+v", got)
	}
	if !got.Usage.Known || got.Usage.Input != 5000 || got.Usage.Output != 700 {
		t.Fatalf("merge-lifetime-usage violated: %+v", got.Usage)
	}
	if got.TokPerSec == nil || *got.TokPerSec != rate {
		t.Fatalf("merge-token-rate violated: %v", got.TokPerSec)
	}
	if got.ContextFill == nil || *got.ContextFill != fill {
		t.Fatalf("merge-context-fill violated: %v", got.ContextFill)
	}
	if got.WindowSource != "table" {
		t.Fatalf("merge-window-provenance violated: %q", got.WindowSource)
	}
}

func TestMergePreservesKnownTelemetry(t *testing.T) {
	zero := 0.0
	fallbackRate := 88.5
	preferred := types.Overlay{PID: 42, Usage: types.Usage{Known: true}, TokPerSec: &zero, WindowSource: "table"}
	fallback := types.Overlay{PID: 42, Usage: types.Usage{Input: 50, Output: 70, Known: true}, TokPerSec: &fallbackRate, WindowSource: "other"}
	got := merge(preferred, fallback)
	if got.Usage != preferred.Usage || got.TokPerSec == nil || *got.TokPerSec != zero || got.WindowSource != preferred.WindowSource {
		t.Fatalf("merge must preserve known telemetry, including zero values: %+v", got)
	}
}
