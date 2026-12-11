package local

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDarkRosterRecognizesAdditionalBackends(t *testing.T) {
	units := t.TempDir()
	write := func(name, exec string) {
		body := "[Unit]\nDescription=" + name + "\n[Service]\nExecStart=" + exec + "\n"
		if err := os.WriteFile(filepath.Join(units, name+".service"), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("conflux", "/opt/conflux/bin/conflux-router --model /models/example.gguf --port 18081")
	write("sglang", "/opt/venv/bin/python -m sglang.launch_server --model-path Qwen/Qwen3-32B")
	write("ollama", "/usr/local/bin/ollama serve")
	write("tgi", "/usr/bin/text-generation-launcher --model-id HuggingFaceH4/zephyr-7b-beta")
	write("not-a-backend", "/usr/bin/sleep infinity")
	ovs := Collect(t.TempDir(), []string{units})
	seen := map[string]bool{}
	for _, o := range ovs {
		seen[o.SessionName] = true
	}
	for _, name := range []string{"conflux", "sglang", "ollama", "tgi"} {
		if !seen[name] {
			t.Fatalf("dark-roster-missing-%s violated: %+v", name, seen)
		}
	}
	if seen["not-a-backend"] {
		t.Fatal("dark-roster-admitted-non-backend violated")
	}
}
