package classify

import (
	"path"
	"strings"

	"github.com/Tuklus-Labs/aitop/internal/proc"
	"github.com/Tuklus-Labs/aitop/internal/types"
)

type Result struct {
	Role           types.Role
	Runtime        types.Runtime
	CollapseKey    string
	AgentRoot      bool
	ProvenNameHint string
	ModelHint      string // local backends: the model file they serve
	Tag            string // "rc" for a session the Remote Control daemon spawned
}

func Classify(p types.Process) Result {
	return ClassifyCgroupParent(p, types.Process{}, "")
}

func ClassifyWithParent(p, parent types.Process) Result {
	return ClassifyCgroupParent(p, parent, "")
}

func ClassifyCgroup(p types.Process, cgroup string) Result {
	return ClassifyCgroupParent(p, types.Process{}, cgroup)
}

func ClassifyCgroupParent(p, parent types.Process, cgroup string) Result {
	argv := p.Cmdline
	joined := strings.Join(argv, " ")
	exe := p.Exe
	comm := p.Comm

	if comm == "chrome_crashpad" || comm == "browser_crashpa" || strings.Contains(joined, "crashpad_handler") {
		return Result{Role: types.RoleIgnore}
	}
	if rt := macDesktopRuntime(exe); rt != types.RuntimeUnknown {
		if hasChatGPTType(argv) {
			return Result{Role: types.RoleIgnore}
		}
		return Result{Role: types.RoleDesktop, Runtime: rt, AgentRoot: true, CollapseKey: strings.ToLower(path.Base(exe)) + ":" + itoa(p.PID)}
	}
	if comm == "ChatGPT" && hasChatGPTType(argv) {
		return Result{Role: types.RoleIgnore}
	}
	if strings.Contains(exe, "/usr/lib/obsidian/") || (comm == "electron" && strings.Contains(joined, "obsidian")) {
		return Result{Role: types.RoleIgnore}
	}
	if proc.ArgvContains(argv, "@playwright/mcp/cli.js") {
		return Result{Role: types.RoleIgnore}
	}
	if comm == "zsh" && (proc.ArgvContains(argv, "GROK_AGENT") || proc.ArgvContains(argv, ".claude/shell-snapshots/snapshot-zsh-")) {
		return Result{Role: types.RoleIgnore}
	}
	if comm == "systemd-inhibit" && proc.ArgvContains(argv, "--who=grok") {
		return Result{Role: types.RoleIgnore}
	}
	// Local inference backends: not agents, but they hold the GPU an agent
	// wants, so they get a row in the locals group.
	//
	// The generic entries below (ollama, llama-server, vllm) match anywhere.
	// The two named after specific programs are from the fleet this tool was
	// built to watch and simply never fire elsewhere; they are kept because a
	// recognizer that matches nothing costs nothing, and they double as the
	// worked example for adding your own. A local backend is anything holding
	// VRAM that you would rather see on the board than hunt for in btop.
	if proc.ArgvContains(argv, "hermes-agent/venv") && proc.ArgvContains(argv, "/Projects/talaria/") {
		return local("talaria", "", cgroup)
	}
	if proc.ArgvContains(argv, "aegis-model-proxy.py") {
		return local("model-proxy", "", cgroup)
	}
	if name := localBackendName(comm, argv); name != "" {
		return local(name, modelArg(argv), cgroup)
	}
	if comm == "forgejo" || comm == "forgejo-runner" || strings.Contains(exe, "/usr/bin/forgejo") {
		return Result{Role: types.RoleIgnore}
	}
	if comm == "parlor_relayd" || strings.HasSuffix(exe, "parlor_relayd") {
		return Result{Role: types.RoleIgnore}
	}

	if comm == "ChatGPT" && !hasChatGPTType(argv) && (strings.HasSuffix(exe, "/ChatGPT") || exe == "" || strings.Contains(exe, "chatgpt")) {
		return Result{
			Role:        types.RoleDesktop,
			Runtime:     types.RuntimeCodex,
			CollapseKey: "chatgpt:" + itoa(p.PID),
			AgentRoot:   true,
		}
	}
	if strings.Contains(exe, "/usr/lib/chatgpt/resources/codex") && proc.ArgvContains(argv, "app-server") {
		return Result{Role: types.RoleSidecar, Runtime: types.RuntimeCodex, CollapseKey: "chatgpt:parent"}
	}

	if proc.ArgvContains(argv, "parlor/dist/sidecar/parlor-sidecar-worker.mjs") || strings.Contains(cgroup, "parlor-sidecar@") {
		inst := parlorInstance(cgroup)
		key := "parlor-sidecar:" + inst
		return Result{Role: types.RoleSidecar, Runtime: types.RuntimeParlor, CollapseKey: key, AgentRoot: true, ProvenNameHint: inst}
	}
	if comm == "parlor-doorman" || (len(argv) > 0 && path.Base(argv[0]) == "parlor-doorman") {
		return Result{Role: types.RoleSidecar, Runtime: types.RuntimeParlor, CollapseKey: "parlor-doorman", AgentRoot: true}
	}
	if comm == "parlor-impulse" || (len(argv) > 0 && path.Base(argv[0]) == "parlor-impulse") {
		return Result{Role: types.RoleSidecar, Runtime: types.RuntimeParlor, CollapseKey: "parlor-impulse", AgentRoot: true}
	}
	if proc.ArgvContains(argv, "parlor-presence.sh") {
		return Result{Role: types.RoleMonitor, Runtime: types.RuntimeParlor, CollapseKey: "parlor-presence"}
	}
	if proc.ArgvContains(argv, "forge/native/sidecar/forge-sidecar.mjs") && !proc.ArgvContains(argv, "bugforge") {
		return Result{Role: types.RoleSidecar, Runtime: types.RuntimeForge, AgentRoot: true}
	}
	if comm == "charon" {
		return Result{Role: types.RoleMonitor, CollapseKey: "charon"}
	}

	if (comm == "sh" || comm == "bash") && len(argv) > 1 && strings.HasSuffix(argv[1], "/hermes_cli/process_supervisor.sh") {
		return Result{Role: types.RoleIgnore}
	}
	if isHermesAgent(argv, exe, comm) {
		return Result{Role: types.RolePrimary, Runtime: types.RuntimeHermes, AgentRoot: true}
	}

	if isClaudeFamily(comm, exe) {
		// The Remote Control daemon is plumbing, not a session.
		if isClaudeRC(argv) {
			return Result{Role: types.RoleMonitor, Runtime: types.RuntimeClaude, CollapseKey: "claude-rc", ProvenNameHint: "claude rc"}
		}
		// Every other claude process is its own session with its own sidecar.
		// Claude's subagents are in-process; a child claude PID (spawned by
		// the rc daemon, or `claude -p` from a session's shell) is a root row.
		r := Result{Role: types.RolePrimary, Runtime: types.RuntimeClaude, AgentRoot: true, ProvenNameHint: "claude"}
		if isClaudeFamily(parent.Comm, parent.Exe) && isClaudeRC(parent.Cmdline) {
			r.Tag = "rc"
		}
		return r
	}

	if comm == "grok" || strings.Contains(exe, "/.grok/downloads/grok-") || argv0IsGrok(argv) {
		if parent.Comm == "grok" {
			return Result{Role: types.RoleSubagent, Runtime: types.RuntimeGrok, CollapseKey: "grok-sub:" + itoa(parent.PID)}
		}
		return Result{Role: types.RolePrimary, Runtime: types.RuntimeGrok, AgentRoot: true, ProvenNameHint: "Grok"}
	}

	if comm == "codex" && (parent.Comm == "ChatGPT" || parent.Comm == "codex") && isCodexExecServer(argv) {
		return Result{Role: types.RoleIgnore}
	}
	if comm == "codex" {
		return Result{Role: types.RolePrimary, Runtime: types.RuntimeCodex, CollapseKey: "codex-cli:" + itoa(p.PID), AgentRoot: true}
	}
	if comm == "codex-code-mode" || strings.HasSuffix(exe, "codex-code-mode-host") {
		return Result{Role: types.RoleSidecar, Runtime: types.RuntimeCodex}
	}
	if strings.HasPrefix(comm, "node") && proc.ArgvContains(argv, "/.local/bin/codex") {
		return Result{Role: types.RoleIgnore}
	}

	return Result{Role: types.RoleDrop}
}

// local builds the row for a local inference backend. The name is the
// systemd unit instance when there is one (hermes-qwen38.service -> qwen38),
// else the comm; the model is whatever the argv says it loaded.
func local(name, model, cgroup string) Result {
	if u := unitName(cgroup); u != "" {
		name = strings.TrimPrefix(u, "hermes-")
	}
	return Result{
		Role:           types.RoleSidecar,
		Runtime:        types.RuntimeLocal,
		CollapseKey:    "local:" + name,
		AgentRoot:      true,
		ProvenNameHint: name,
		ModelHint:      model,
	}
}

// LocalBackend recognizes a backend executable, Python console script, or
// Python -m target. Ordinary arguments never identify the process itself.
func LocalBackend(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	name := path.Base(argv[0])
	if strings.HasPrefix(strings.ToLower(name), "python") {
		argv = argv[1:]
		for len(argv) > 0 {
			switch argv[0] {
			case "-m":
				if len(argv) < 2 {
					return ""
				}
				module := argv[1]
				switch {
				case strings.HasPrefix(module, "vllm.entrypoints."):
					return "vllm"
				case module == "sglang.launch_server" || strings.HasPrefix(module, "sglang.entrypoints."):
					return "sglang"
				case module == "tabbyapi" || strings.HasPrefix(module, "tabbyapi."):
					return "tabbyapi"
				}
				return ""
			case "-c":
				return ""
			case "-W", "-X":
				if len(argv) < 2 {
					return ""
				}
				argv = argv[2:]
			case "--":
				return localBackendCommand(argv[1:])
			default:
				if !strings.HasPrefix(argv[0], "-") {
					return localBackendCommand(argv)
				}
				argv = argv[1:]
			}
		}
		return ""
	}
	return localBackendCommand(argv)
}

func localBackendCommand(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	if path.Base(argv[0]) == "ollama" {
		if len(argv) > 1 && argv[1] == "serve" {
			return "ollama"
		}
		return ""
	}
	return localBackendExecutable(argv[0])
}

func localBackendExecutable(exe string) string {
	name := path.Base(exe)
	switch {
	case name == "llama-server" || name == "local-brain" || name == "llamafile" ||
		name == "llama-swap" || name == "koboldcpp" || name == "sglang" ||
		name == "trtllm-serve" || name == "tritonserver" || name == "ovms":
		return name
	case strings.HasPrefix(name, "conflux"):
		return "conflux"
	case strings.HasPrefix(name, "vllm"):
		return "vllm"
	case strings.HasPrefix(name, "text-generation-"):
		return "tgi"
	case name == "local-ai":
		return "localai"
	case name == "tabbyapi" || name == "tabbyapi.py" || strings.Contains(strings.ToLower(exe), "/tabbyapi/"):
		return "tabbyapi"
	}
	return ""
}

func localBackendName(comm string, argv []string) string {
	if name := LocalBackend(argv); name != "" {
		return name
	}
	return localBackendExecutable(comm)
}

// unitName returns "foo" when the cgroup's final path component is
// foo.service. The user manager (user@1000.service) and session scopes sit
// higher up the path and are not a process's own unit.
func unitName(cgroup string) string {
	for _, line := range strings.Split(cgroup, "\n") {
		line = strings.TrimSpace(line)
		if i := strings.LastIndexByte(line, '/'); i >= 0 {
			line = line[i+1:]
		}
		if !strings.HasSuffix(line, ".service") {
			continue
		}
		u := strings.TrimSuffix(line, ".service")
		if strings.HasPrefix(u, "user@") || u == "" {
			continue
		}
		return u
	}
	return ""
}

// modelArg returns the basename (no extension) of the model file named by
// -m / --model / --model-path, or "" when argv does not say.
func modelArg(argv []string) string {
	for i, a := range argv {
		if a == "serve" && i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "-") && i > 0 && path.Base(argv[i-1]) == "vllm" {
			return modelBase(argv[i+1])
		}
		switch {
		case a == "-m" && i+1 < len(argv) && !strings.HasPrefix(path.Base(argv[0]), "python"):
			return modelBase(argv[i+1]) // llama-server -m; python -m is a module, not a model
		case (a == "--model" || a == "--model-path" || a == "--model-id") && i+1 < len(argv):
			return modelBase(argv[i+1])
		case strings.HasPrefix(a, "--model="):
			return modelBase(strings.TrimPrefix(a, "--model="))
		}
	}
	return ""
}

func modelBase(p string) string {
	b := path.Base(p)
	for _, ext := range []string{".gguf", ".safetensors", ".bin"} {
		b = strings.TrimSuffix(b, ext)
	}
	return b
}

// Desktop launches exec-server directly, sometimes preceded by config overrides.
func isCodexExecServer(argv []string) bool {
	for i := 1; i < len(argv); i++ {
		switch argv[i] {
		case "-c", "--config":
			i++
		case "exec-server":
			return true
		default:
			if !strings.HasPrefix(argv[i], "--config=") {
				return false
			}
		}
	}
	return false
}

func hasChatGPTType(argv []string) bool {
	for _, k := range []string{"renderer", "gpu-process", "zygote", "utility", "broker"} {
		if proc.HasTypeFlag(argv, k) {
			return true
		}
	}
	return false
}

func macDesktopRuntime(exe string) types.Runtime {
	name := path.Base(exe)
	if !strings.HasSuffix(exe, "/"+name+".app/Contents/MacOS/"+name) {
		return types.RuntimeUnknown
	}
	switch name {
	case "Claude":
		return types.RuntimeClaude
	case "Hermes":
		return types.RuntimeHermes
	case "Codex", "ChatGPT":
		return types.RuntimeCodex
	default:
		return types.RuntimeUnknown
	}
}

func parlorInstance(cgroup string) string {
	const needle = "parlor-sidecar@"
	i := strings.Index(cgroup, needle)
	if i < 0 {
		return "unknown"
	}
	rest := cgroup[i+len(needle):]
	rest = strings.TrimSuffix(rest, ".service")
	if n := strings.IndexAny(rest, " \n/"); n >= 0 {
		rest = rest[:n]
	}
	return rest
}

func isHermesAgent(argv []string, exe, comm string) bool {
	if proc.ArgvContains(argv, "/Projects/talaria/") {
		return false
	}
	if strings.Contains(exe, "hermes-agent/venv/bin/hermes") {
		return true
	}
	if comm == "hermes" {
		return true
	}
	if proc.ArgvContains(argv, "hermes_cli") || proc.ArgvContains(argv, "hermes chat") || proc.ArgvContains(argv, "hermes --tui") {
		return true
	}
	return false
}

// isClaudeFamily: comm "claude", or any exe under the versioned install
// (the rc daemon execs the version binary directly, comm "2.1.239").
func isClaudeFamily(comm, exe string) bool {
	return comm == "claude" || strings.Contains(exe, "/.local/share/claude/versions/")
}

func isClaudeRC(argv []string) bool {
	return len(argv) >= 2 && argv[1] == "rc"
}

func hasPrintFlag(argv []string) bool {
	for _, a := range argv {
		if a == "-p" || a == "--print" || strings.HasPrefix(a, "--output-format") {
			return true
		}
	}
	return false
}

func argv0IsGrok(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	return strings.HasSuffix(argv[0], "/grok") || argv[0] == "grok"
}

func itoa(n int32) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
