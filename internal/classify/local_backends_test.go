package classify

import (
	"testing"

	"github.com/Tuklus-Labs/aitop/internal/types"
)

func TestLocalBackendFamilies(t *testing.T) {
	cases := []struct {
		name      string
		comm      string
		argv      []string
		wantName  string
		wantModel string
	}{
		{"conflux child", "conflux-router", []string{"/opt/conflux/bin/conflux-router", "--model", "/models/Example-Model.gguf", "--port", "18081"}, "conflux", "Example-Model"},
		{"conflux parent", "conflux-router", []string{"/opt/conflux/bin/conflux-router", "--models-preset", "/tmp/presets.ini"}, "conflux", ""},
		{"local-brain", "local-brain", []string{"/usr/bin/local-brain", "-m", "/models/local.gguf"}, "local-brain", "local"},
		{"vllm", "python3", []string{"/opt/venv/bin/python", "-m", "vllm.entrypoints.openai.api_server", "--model", "Qwen/Qwen3-32B"}, "vllm", "Qwen3-32B"},
		{"sglang", "python3", []string{"/opt/venv/bin/python", "-m", "sglang.launch_server", "--model-path", "Qwen/Qwen3-32B"}, "sglang", "Qwen3-32B"},
		{"sglang console script", "python3", []string{"/opt/venv/bin/python", "/opt/venv/bin/sglang", "serve", "--model-path", "example/model"}, "sglang", "model"},
		{"sglang module with interpreter flags", "python3", []string{"python3", "-u", "-X", "dev", "-m", "sglang.launch_server", "--model-path", "example/model"}, "sglang", "model"},
		{"tgi", "text-generation-launcher", []string{"/usr/bin/text-generation-launcher", "--model-id", "HuggingFaceH4/zephyr-7b-beta"}, "tgi", "zephyr-7b-beta"},
		{"localai", "local-ai", []string{"/usr/bin/local-ai", "run"}, "localai", ""},
		{"llamafile", "llamafile", []string{"/usr/bin/llamafile", "--port", "8081"}, "llamafile", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := Classify(types.Process{PID: 42, Comm: tc.comm, Cmdline: tc.argv})
			if r.Role != types.RoleSidecar || r.Runtime != types.RuntimeLocal {
				t.Fatalf("local-role violated: %+v", r)
			}
			if r.ProvenNameHint != tc.wantName {
				t.Fatalf("local-name violated: got %q want %q", r.ProvenNameHint, tc.wantName)
			}
			if r.ModelHint != tc.wantModel {
				t.Fatalf("local-model-hint violated: got %q want %q", r.ModelHint, tc.wantModel)
			}
		})
	}
}

func TestOllamaServeIsLocalButRunnerIsNot(t *testing.T) {
	serve := Classify(types.Process{PID: 1, Comm: "ollama", Cmdline: []string{"/usr/local/bin/ollama", "serve"}})
	if serve.Role != types.RoleSidecar || serve.Runtime != types.RuntimeLocal {
		t.Fatalf("ollama-serve-local violated: %+v", serve)
	}
	runner := Classify(types.Process{PID: 2, Comm: "ollama", Cmdline: []string{"/usr/local/bin/ollama", "runner", "--port", "4444"}})
	if runner.Role == types.RoleSidecar {
		t.Fatalf("ollama-runner-is-not-server violated: %+v", runner)
	}
}

func TestBackendNamesInArgumentsDoNotReclassifyProcesses(t *testing.T) {
	for _, tc := range []struct {
		name string
		comm string
		argv []string
		want types.Runtime
	}{
		{"codex prompt", "codex", []string{"codex", "exec", "please inspect sglang.launch_server"}, types.RuntimeCodex},
		{"editor executable argument", "vim", []string{"vim", "/usr/bin/llama-server"}, types.RuntimeUnknown},
		{"editor launcher argument", "vim", []string{"vim", "/usr/bin/text-generation-launcher"}, types.RuntimeUnknown},
		{"python script argument", "python3", []string{"python3", "inspect.py", "vllm.entrypoints.openai.api_server"}, types.RuntimeUnknown},
		{"python command text", "python3", []string{"python3", "-c", "print('sglang.launch_server')"}, types.RuntimeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Classify(types.Process{PID: 42, Comm: tc.comm, Cmdline: tc.argv})
			if got.Runtime != tc.want {
				t.Fatalf("backend names in ordinary arguments must not determine the process runtime: got %+v want %q", got, tc.want)
			}
		})
	}
}
