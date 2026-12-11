package inference

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestConfluxRateFallsBackToLifetimeDelta(t *testing.T) {
	var predicted atomic.Int64
	predicted.Store(1000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/props":
			fmt.Fprint(w, `{"default_generation_settings":{"n_ctx":8192},"total_slots":1,"model_alias":"conflux-test","model_path":"/models/test.gguf","endpoint_metrics":true}`)
		case "/slots":
			fmt.Fprint(w, `[{"id":0,"n_ctx":8192,"is_processing":true,"n_prompt_tokens":10,"next_token":[{"n_decoded":5}]}]`)
		case "/metrics":
			fmt.Fprintf(w, "llamacpp:prompt_tokens_total 10\nllamacpp:tokens_predicted_total %d\nllamacpp:predicted_tokens_seconds 0\n", predicted.Load())
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	p := pollerWith(serverOf(t, srv, "conflux", 99))
	t0 := time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return t0 }
	p.Poll(context.Background())
	predicted.Store(1100)
	p.now = func() time.Time { return t0.Add(time.Second) }
	p.Poll(context.Background())
	o, _ := splitServerSlots(p.Latest())
	if o.TokPerSec == nil || *o.TokPerSec != 100 {
		t.Fatalf("conflux-lifetime-rate-fallback violated: %v", o.TokPerSec)
	}
}
