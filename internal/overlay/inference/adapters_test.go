package inference

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tuklus-Labs/aitop/internal/types"
)

func TestConfluxUsesLlamaCompatibleTelemetry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/props":
			fmt.Fprint(w, `{"default_generation_settings":{"n_ctx":262144},"total_slots":1,"model_alias":"Example-Model-IQ4_XS","model_path":"/models/Example-Model-IQ4_XS-00001-of-00002.gguf","model_ftype":"IQ4_XS - 4.25 bpw","build_info":"b0-unknown","endpoint_metrics":true}`)
		case "/slots":
			fmt.Fprint(w, `[{"id":0,"n_ctx":262144,"is_processing":true,"n_prompt_tokens":85503,"next_token":[{"n_decoded":37320}]}]`)
		case "/metrics":
			fmt.Fprint(w, "llamacpp:prompt_tokens_total 49887\nllamacpp:tokens_predicted_total 18828\nllamacpp:predicted_tokens_seconds 86.5\n")
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	p := pollerWith(serverOf(t, srv, "conflux", 42))
	p.now = func() time.Time { return time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC) }
	p.Poll(context.Background())
	o, slots := splitServerSlots(p.Latest())
	if o.Model != "Example-Model-IQ4_XS" {
		t.Fatalf("conflux-model-alias violated: %q", o.Model)
	}
	if !strings.Contains(o.Title, "Conflux") {
		t.Fatalf("conflux-title-names-engine violated: %q", o.Title)
	}
	if o.TokensUsed == nil || *o.TokensUsed != 85503+37320 {
		t.Fatalf("conflux-occupancy violated: %v", o.TokensUsed)
	}
	if o.ContextWindow == nil || *o.ContextWindow != 262144 {
		t.Fatalf("conflux-window violated: %v", o.ContextWindow)
	}
	if o.Status != "busy" || o.SubagentLive != 1 || o.SubagentDeclared != 1 {
		t.Fatalf("conflux-status violated: status=%q live=%d declared=%d", o.Status, o.SubagentLive, o.SubagentDeclared)
	}
	if !o.Usage.Known || o.Usage.Input != 49887 || o.Usage.Output != 18828 {
		t.Fatalf("conflux-lifetime violated: %+v", o.Usage)
	}
	if o.TokPerSec == nil || *o.TokPerSec != 86.5 {
		t.Fatalf("conflux-throughput-gauge violated: %v", o.TokPerSec)
	}
	if len(slots) != 1 || slots[0].Status != "busy" {
		t.Fatalf("conflux-slot violated: %+v", slots)
	}
}

func TestOllamaLoadedModelsAndVRAM(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/ps" {
			w.WriteHeader(404)
			return
		}
		fmt.Fprint(w, `{"models":[{"name":"qwen3:32b","model":"qwen3:32b","size":20000000000,"size_vram":18000000000,"context_length":32768,"details":{"parameter_size":"32B","quantization_level":"Q4_K_M"}}]}`)
	}))
	defer srv.Close()
	p := pollerWith(serverOf(t, srv, "ollama", 4474))
	p.Poll(context.Background())
	ovs := p.Latest()
	if len(ovs) != 1 {
		t.Fatalf("ollama-one-server-overlay violated: %+v", ovs)
	}
	o := ovs[0]
	if o.Model != "qwen3:32b" || o.ContextWindow == nil || *o.ContextWindow != 32768 {
		t.Fatalf("ollama-model-context violated: model=%q window=%v", o.Model, o.ContextWindow)
	}
	if o.SubagentDeclared != 1 {
		t.Fatalf("ollama-loaded-model-count violated: %d", o.SubagentDeclared)
	}
	if !strings.Contains(o.Title, "Ollama") || !strings.Contains(o.Title, "GiB VRAM") {
		t.Fatalf("ollama-vram-title violated: %q", o.Title)
	}
	if o.Usage.Known || o.TokensUsed != nil {
		t.Fatal("ollama-no-token-counters-invented violated")
	}
}

func TestOllamaNoLoadedModelsIsIdle(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"models":[]}`)
	}))
	defer srv.Close()
	p := pollerWith(serverOf(t, srv, "ollama", 4474))
	p.Poll(context.Background())
	ovs := p.Latest()
	if len(ovs) != 1 || ovs[0].Status != "idle" || ovs[0].Model != "" {
		t.Fatalf("ollama-empty-ps violated: %+v", ovs)
	}
	if !strings.Contains(ovs[0].Title, "no models loaded") {
		t.Fatalf("ollama-empty-title violated: %q", ovs[0].Title)
	}
}

func TestSGLangMetricsAndMetadata(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprint(w, `{"data":[{"id":"Qwen/Qwen3-32B","max_model_len":40960}]}`)
		case "/metrics":
			fmt.Fprint(w, `sglang:num_running_reqs 2
sglang:num_queue_reqs 1
sglang:token_usage 0.42
sglang:num_used_tokens 1234
sglang:gen_throughput 88.5
sglang:prompt_tokens_total 5000
sglang:generation_tokens_total 700
`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	p := pollerWith(serverOf(t, srv, "sglang", 50))
	p.Poll(context.Background())
	ovs := p.Latest()
	if len(ovs) != 1 {
		t.Fatalf("sglang-one-overlay violated: %+v", ovs)
	}
	o := ovs[0]
	if o.Model != "Qwen/Qwen3-32B" || o.ContextWindow == nil || *o.ContextWindow != 40960 {
		t.Fatalf("sglang-model-window violated: model=%q window=%v", o.Model, o.ContextWindow)
	}
	if o.ContextFill == nil || *o.ContextFill != 0.42 || o.TokensUsed == nil || *o.TokensUsed != 1234 {
		t.Fatalf("sglang-cache-occupancy violated: fill=%v used=%v", o.ContextFill, o.TokensUsed)
	}
	if o.Status != "busy" || o.SubagentLive != 2 {
		t.Fatalf("sglang-running violated: status=%q live=%d", o.Status, o.SubagentLive)
	}
	if !o.Usage.Known || o.Usage.Input != 5000 || o.Usage.Output != 700 {
		t.Fatalf("sglang-lifetime violated: %+v", o.Usage)
	}
	if o.TokPerSec == nil || *o.TokPerSec != 88.5 {
		t.Fatalf("sglang-throughput violated: %v", o.TokPerSec)
	}
}

func TestTGIMetricsAndInfo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/info":
			fmt.Fprint(w, `{"model_id":"HuggingFaceH4/zephyr-7b-beta","max_input_length":2048,"max_total_tokens":4096}`)
		case "/metrics":
			fmt.Fprint(w, `tgi_batch_current_size 2
tgi_queue_size 1
tgi_request_input_length_sum 5000
tgi_request_generated_tokens_sum 600
`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	p := pollerWith(serverOf(t, srv, "tgi", 60))
	p.Poll(context.Background())
	ovs := p.Latest()
	if len(ovs) != 1 {
		t.Fatalf("tgi-one-overlay violated: %+v", ovs)
	}
	o := ovs[0]
	if o.Model != "HuggingFaceH4/zephyr-7b-beta" || o.ContextWindow == nil || *o.ContextWindow != 4096 {
		t.Fatalf("tgi-model-window violated: model=%q window=%v", o.Model, o.ContextWindow)
	}
	if o.Status != "busy" || o.SubagentLive != 2 {
		t.Fatalf("tgi-running violated: status=%q live=%d", o.Status, o.SubagentLive)
	}
	if !o.Usage.Known || o.Usage.Input != 5000 || o.Usage.Output != 600 {
		t.Fatalf("tgi-lifetime violated: %+v", o.Usage)
	}
}

func TestGenericOpenAIModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(404)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"local-model","max_model_len":65536}]}`)
	}))
	defer srv.Close()
	p := pollerWith(serverOf(t, srv, "localai", 70))
	p.Poll(context.Background())
	ovs := p.Latest()
	if len(ovs) != 1 {
		t.Fatalf("openai-one-overlay violated: %+v", ovs)
	}
	o := ovs[0]
	if o.Model != "local-model" || o.ContextWindow == nil || *o.ContextWindow != 65536 {
		t.Fatalf("openai-model-window violated: model=%q window=%v", o.Model, o.ContextWindow)
	}
	if !strings.Contains(o.Title, "LocalAI") {
		t.Fatalf("openai-label violated: %q", o.Title)
	}
}

func TestAdditionalServerKindsAndEndpoints(t *testing.T) {
	cases := []struct {
		name string
		argv []string
		kind string
		host string
		port int
	}{
		{"conflux child", []string{"/opt/conflux/bin/conflux-router", "--model", "/m/example.gguf", "--port", "18081"}, "conflux", "127.0.0.1", 18081},
		{"conflux router parent", []string{"/opt/conflux/bin/conflux-router", "--models-preset", "/tmp/presets.ini", "--port", "18080"}, "", "127.0.0.1", 8080},
		{"local-brain", []string{"/usr/bin/local-brain", "-m", "x.gguf"}, "llama", "127.0.0.1", 8080},
		{"ollama", []string{"/usr/local/bin/ollama", "serve"}, "ollama", "127.0.0.1", 11434},
		{"ollama runner", []string{"/usr/local/bin/ollama", "runner", "--port", "4444"}, "", "127.0.0.1", 8080},
		{"sglang module", []string{"/opt/venv/bin/python", "-m", "sglang.launch_server", "--model-path", "Qwen/Qwen3-32B"}, "sglang", "127.0.0.1", 30000},
		{"tgi", []string{"/usr/bin/text-generation-launcher", "--model-id", "HuggingFaceH4/zephyr-7b-beta"}, "tgi", "127.0.0.1", 3000},
		{"localai", []string{"/usr/bin/local-ai", "run", "--address", "0.0.0.0:9090"}, "localai", "127.0.0.1", 9090},
		{"llamafile", []string{"/usr/bin/llamafile", "--port", "8081"}, "openai", "127.0.0.1", 8081},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := KindOf(tc.argv); got != tc.kind {
				t.Fatalf("kind violated: got %q want %q", got, tc.kind)
			}
			if tc.kind == "" {
				return
			}
			h, p := HostPort(tc.argv, tc.kind)
			if h != tc.host || p != tc.port {
				t.Fatalf("endpoint violated: got %s:%d want %s:%d", h, p, tc.host, tc.port)
			}
		})
	}
}

func TestOllamaHostEnvironmentParsing(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		host string
		port int
	}{
		{"127.0.0.1:12000", "127.0.0.1", 12000},
		{"http://0.0.0.0:12001", "127.0.0.1", 12001},
		{":12002", "127.0.0.1", 12002},
	} {
		h, p := parseEndpoint(tc.raw, "127.0.0.1", 11434)
		if h != tc.host || p != tc.port {
			t.Fatalf("parseEndpoint(%q) = %s:%d, want %s:%d", tc.raw, h, p, tc.host, tc.port)
		}
	}
}

func TestOllamaDiscoveryUsesReadableHostEnvironment(t *testing.T) {
	for _, custom := range []bool{false, true} {
		t.Run(fmt.Sprintf("custom=%t", custom), func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "42")
			if err := os.Mkdir(dir, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte("ollama\x00serve\x00"), 0644); err != nil {
				t.Fatal(err)
			}
			port := 11434
			if custom {
				port = 12001
				if err := os.WriteFile(filepath.Join(dir, "environ"), []byte("OLLAMA_HOST=http://0.0.0.0:12001\x00"), 0644); err != nil {
					t.Fatal(err)
				}
			}
			got := Discover(root)
			if len(got) != 1 || got[0].PID != 42 || got[0].Kind != "ollama" || got[0].Host != "127.0.0.1" || got[0].Port != port {
				t.Fatalf("Ollama discovery must use readable OLLAMA_HOST and otherwise its default: %+v", got)
			}
		})
	}
}

func TestNativeDiscoveryRecognizesAdditionalBackends(t *testing.T) {
	got := discoverProcesses([]types.Process{
		{PID: 42, StartTime: 99, Cmdline: []string{"ollama", "serve"}},
		{PID: 43, StartTime: 100, Cmdline: []string{"python", "-m", "sglang.launch_server", "--port=30001"}},
		{PID: 44, Cmdline: []string{"ollama", "runner", "--port=4444"}},
	})
	if len(got) != 2 || got[0].PID != 42 || got[0].StartTime != 99 || got[0].Kind != "ollama" || got[0].Port != 11434 || got[1].PID != 43 || got[1].StartTime != 100 || got[1].Kind != "sglang" || got[1].Port != 30001 {
		t.Fatalf("native discovery must retain process identity and recognize server argv: %+v", got)
	}
}

func TestDiscoveryIgnoresBackendNamesInArguments(t *testing.T) {
	for _, argv := range [][]string{
		{"codex", "exec", "please inspect sglang.launch_server"},
		{"vim", "/usr/bin/llama-server"},
		{"vim", "/usr/bin/text-generation-launcher"},
		{"python3", "inspect.py", "vllm.entrypoints.openai.api_server"},
	} {
		t.Run(strings.Join(argv, " "), func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "42")
			if err := os.Mkdir(dir, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(strings.Join(argv, "\x00")+"\x00"), 0644); err != nil {
				t.Fatal(err)
			}
			if got := Discover(root); len(got) != 0 {
				t.Fatalf("procfs discovery must not probe a program that only mentions a backend: %+v", got)
			}
			if got := discoverProcesses([]types.Process{{PID: 42, Cmdline: argv}}); len(got) != 0 {
				t.Fatalf("native discovery must not probe a program that only mentions a backend: %+v", got)
			}
		})
	}
}

func TestGenericOpenAIDoesNotInventOptionalTelemetry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"local-model"}]}`)
	}))
	defer srv.Close()
	p := pollerWith(serverOf(t, srv, "openai", 71))
	p.Poll(context.Background())
	ovs := p.Latest()
	if len(ovs) != 1 || ovs[0].Model != "local-model" {
		t.Fatalf("generic OpenAI adapter must report the returned model ID: %+v", ovs)
	}
	o := ovs[0]
	if o.ContextWindow != nil || o.ContextFill != nil || o.TokensUsed != nil || o.TokPerSec != nil || o.Usage.Known || o.Status != "" {
		t.Fatalf("generic OpenAI adapter must leave unavailable telemetry unknown: %+v", o)
	}
}

func TestTGILauncherEndpoints(t *testing.T) {
	for _, tc := range []struct {
		name, argv, env, host string
		api, metrics          int
	}{
		{"defaults", "", "", "127.0.0.1", 3000, 9000},
		{"environment", "", "HOSTNAME=127.0.0.2\x00PORT=3080\x00PROMETHEUS_PORT=9090", "127.0.0.2", 3080, 9090},
		{"flags override environment", "--hostname=::1\x00-p\x003090\x00--prometheus-port\x009091", "HOSTNAME=127.0.0.2\x00PORT=3080\x00PROMETHEUS_PORT=9090", "::1", 3090, 9091},
		{"container hostname", "--port=80", "HOSTNAME=container-name", "127.0.0.1", 80, 9000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "20")
			if err := os.Mkdir(dir, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte("text-generation-launcher\x00"+tc.argv), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "environ"), []byte(tc.env), 0600); err != nil {
				t.Fatal(err)
			}
			found := Discover(root)
			if len(found) != 1 || found[0].Host != tc.host || found[0].Port != tc.api || found[0].MetricsPort != tc.metrics {
				t.Fatalf("TGI discovery must follow launcher flags, then environment, then defaults: %+v", found)
			}
		})
	}
}

func TestTGIMetricsOnDedicatedPort(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/info" {
			fmt.Fprint(w, `{"model_id":"fixture-model"}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer api.Close()
	metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			fmt.Fprintln(w, "tgi_batch_current_size 3")
			return
		}
		http.NotFound(w, r)
	}))
	defer metrics.Close()
	s := serverOf(t, api, "tgi", 60)
	s.MetricsPort = serverOf(t, metrics, "tgi", 60).Port
	p := pollerWith(s)
	p.Poll(context.Background())
	got := p.Latest()
	if len(got) != 1 || got[0].Model != "fixture-model" || got[0].SubagentLive != 3 {
		t.Fatalf("TGI /info and dedicated Prometheus metrics must combine on the server row: %+v", got)
	}
}
