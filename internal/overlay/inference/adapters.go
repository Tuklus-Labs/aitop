package inference

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Tuklus-Labs/aitop/internal/types"
)

func kindLabel(kind string) string {
	switch kind {
	case "llama":
		return "llama.cpp"
	case "conflux":
		return "Conflux"
	case "vllm":
		return "vLLM"
	case "sglang":
		return "SGLang"
	case "ollama":
		return "Ollama"
	case "tgi":
		return "TGI"
	case "localai":
		return "LocalAI"
	default:
		return "OpenAI-compatible"
	}
}

func modelWindow(vm vllmModels) int64 {
	if len(vm.Data) == 0 {
		return 0
	}
	m := vm.Data[0]
	for _, n := range []int64{m.MaxModelLen, m.ContextLength, m.MaxContextLength} {
		if n > 0 {
			return n
		}
	}
	return 0
}

func firstPositive(values ...int64) int64 {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}

type ollamaPS struct {
	Models []struct {
		Name          string `json:"name"`
		Model         string `json:"model"`
		Size          int64  `json:"size"`
		SizeVRAM      int64  `json:"size_vram"`
		ContextLength int64  `json:"context_length"`
		Details       struct {
			ParameterSize     string `json:"parameter_size"`
			QuantizationLevel string `json:"quantization_level"`
		} `json:"details"`
	} `json:"models"`
}

func (p *Poller) probeOllama(ctx context.Context, base string, ov types.Overlay) ([]types.Overlay, bool) {
	var ps ollamaPS
	if !p.getJSON(ctx, base+"/api/ps", &ps) {
		return nil, false
	}
	ov.Title = "Ollama · no models loaded"
	if len(ps.Models) == 0 {
		ov.Status = "idle"
		return []types.Overlay{ov}, true
	}
	names := make([]string, 0, len(ps.Models))
	var vram int64
	for _, m := range ps.Models {
		name := m.Name
		if name == "" {
			name = m.Model
		}
		if name != "" {
			names = append(names, name)
		}
		vram += m.SizeVRAM
	}
	ov.Model = strings.Join(names, ", ")
	ov.SubagentDeclared = len(ps.Models)
	if len(ps.Models) == 1 {
		if ps.Models[0].ContextLength > 0 {
			w := ps.Models[0].ContextLength
			ov.ContextWindow = &w
		}
	}
	label := ov.Model
	if label == "" {
		label = fmt.Sprintf("%d models", len(ps.Models))
	}
	switch {
	case vram > 0:
		ov.Title = fmt.Sprintf("Ollama · %s · %.1f GiB VRAM", label, float64(vram)/(1<<30))
	case ps.Models[0].Size > 0:
		ov.Title = fmt.Sprintf("Ollama · %s · CPU", label)
	default:
		ov.Title = "Ollama · " + label
	}
	return []types.Overlay{ov}, true
}

type sglangModelInfo struct {
	ModelPath     string `json:"model_path"`
	ModelType     string `json:"model_type"`
	ContextLength int64  `json:"context_length"`
}

type sglangServerInfo struct {
	ModelPath         string `json:"model_path"`
	ContextLength     int64  `json:"context_length"`
	MaxTotalNumTokens int64  `json:"max_total_num_tokens"`
}

func (p *Poller) probeSGLang(ctx context.Context, base string, s Server, ov types.Overlay, now time.Time) ([]types.Overlay, bool) {
	st := p.staticFor(s)
	if st.checked.IsZero() {
		var vm vllmModels
		if p.getJSON(ctx, base+"/v1/models", &vm) && len(vm.Data) > 0 {
			st.model = vm.Data[0].ID
			st.window = modelWindow(vm)
		} else {
			var info sglangModelInfo
			if p.getJSON(ctx, base+"/get_model_info", &info) {
				st.model = info.ModelPath
				st.window = info.ContextLength
			}
		}
		var server sglangServerInfo
		if p.getJSON(ctx, base+"/get_server_info", &server) {
			if st.model == "" {
				st.model = server.ModelPath
			}
			st.window = firstPositive(st.window, server.ContextLength, server.MaxTotalNumTokens)
		}
		if st.model != "" || st.window > 0 {
			st.checked = time.Now()
			p.setStatic(s, st)
		}
	}
	m, metricsOK := p.metrics(ctx, base+"/metrics")
	if st.model == "" && !metricsOK {
		return nil, false
	}
	ov.Model = st.model
	ov.Title = "SGLang"
	if st.model != "" {
		ov.Title += " · " + st.model
	}
	window := st.window
	if metricsOK {
		window = firstPositive(window, int64(m["sglang:max_total_num_tokens"]))
	}
	if window > 0 {
		w := window
		ov.ContextWindow = &w
	}
	if !metricsOK {
		return []types.Overlay{ov}, true
	}
	if fill, has := m["sglang:token_usage"]; has {
		f := fill
		ov.ContextFill = &f
	}
	if used, has := m["sglang:num_used_tokens"]; has && used >= 0 {
		u := int64(used)
		ov.TokensUsed = &u
	}
	running := int(m["sglang:num_running_reqs"])
	ov.SubagentLive = running
	if running > 0 {
		ov.Status = "busy"
	} else {
		ov.Status = "idle"
	}
	in, hasIn := m["sglang:prompt_tokens_total"]
	out, hasOut := m["sglang:generation_tokens_total"]
	if hasIn || hasOut {
		ov.Usage = types.Usage{Input: int64(in), Output: int64(out), Known: true}
	}
	if rate, has := m["sglang:gen_throughput"]; has && rate > 0 {
		ov.TokPerSec = &rate
	}
	return []types.Overlay{ov}, true
}

type tgiInfo struct {
	ModelID        string `json:"model_id"`
	ModelSHA       string `json:"model_sha"`
	MaxInputLength int64  `json:"max_input_length"`
	MaxTotalTokens int64  `json:"max_total_tokens"`
}

func (p *Poller) probeTGI(ctx context.Context, base string, s Server, ov types.Overlay, now time.Time) ([]types.Overlay, bool) {
	st := p.staticFor(s)
	var info tgiInfo
	infoOK := p.getJSON(ctx, base+"/info", &info)
	if infoOK {
		st.model = firstNonEmpty(info.ModelID, st.model)
		st.window = firstPositive(info.MaxTotalTokens, info.MaxInputLength, st.window)
		st.checked = time.Now()
		p.setStatic(s, st)
	}
	m, metricsOK := p.tgiMetrics(ctx, base)
	if !metricsOK && s.MetricsPort != 0 && s.MetricsPort != s.Port {
		m, metricsOK = p.tgiMetrics(ctx, s.baseURL(s.MetricsPort))
	}
	if !infoOK && !metricsOK && st.model == "" {
		return nil, false
	}
	ov.Model = st.model
	ov.Title = "TGI"
	if st.model != "" {
		ov.Title += " · " + st.model
	}
	if st.window > 0 {
		w := st.window
		ov.ContextWindow = &w
	}
	if !metricsOK {
		return []types.Overlay{ov}, true
	}
	running := int(m["tgi_batch_current_size"])
	ov.SubagentLive = running
	if running > 0 {
		ov.Status = "busy"
	} else {
		ov.Status = "idle"
	}
	in, hasIn := m["tgi_request_input_length_sum"]
	out, hasOut := m["tgi_request_generated_tokens_sum"]
	if hasIn || hasOut {
		ov.Usage = types.Usage{Input: int64(in), Output: int64(out), Known: true}
		if hasOut && running > 0 {
			ov.TokPerSec = p.tokPerSec(s.PID, -1, int64(out), now)
		}
	}
	return []types.Overlay{ov}, true
}

// TGI serves metrics on the router or a dedicated Prometheus listener.
func (p *Poller) tgiMetrics(ctx context.Context, base string) (map[string]float64, bool) {
	values, _ := p.metrics(ctx, base+"/metrics")
	for key := range values {
		if strings.HasPrefix(key, "tgi_") {
			return values, true
		}
	}
	return nil, false
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func (p *Poller) probeOpenAI(ctx context.Context, base string, s Server, ov types.Overlay) ([]types.Overlay, bool) {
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
	if st.model == "" {
		return nil, false
	}
	ov.Model = st.model
	ov.Title = kindLabel(s.Kind) + " · " + st.model
	if st.window > 0 {
		w := st.window
		ov.ContextWindow = &w
	}
	return []types.Overlay{ov}, true
}
