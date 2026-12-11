// Package local decorates local inference backends with systemd unit
// descriptions, read off-tick and cached per unit.
package local

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/Tuklus-Labs/aitop/internal/types"
)

// Python backends receive the description of their systemd unit.
var localComms = map[string]bool{"llama-server": true, "local-brain": true, "llamafile": true, "llama-swap": true, "koboldcpp": true, "local-ai": true, "ollama": true, "vllm": true, "sglang": true, "python": true, "python3": true, "trtllm-serve": true, "tritonserver": true, "ovms": true}

func isLocalComm(comm string) bool {
	if localComms[comm] {
		return true
	}
	for _, prefix := range []string{"conflux", "vllm", "text-generation-"} {
		if strings.HasPrefix(comm, prefix) {
			return true
		}
	}
	return false
}

var (
	mu    sync.Mutex
	descs = map[string]string{} // unit -> description ("" = looked up, none)
)

// UnitDirs returns where unit files live, user first.
func UnitDirs() []string {
	var dirs []string
	if base := os.Getenv("XDG_CONFIG_HOME"); base != "" {
		dirs = append(dirs, filepath.Join(base, "systemd", "user"))
	} else if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".config", "systemd", "user"))
	}
	return append(dirs, "/etc/systemd/system", "/usr/lib/systemd/system", "/lib/systemd/system")
}

// Collect scans procRoot for local backend comms and emits one overlay per
// pid whose unit has a Description. It also walks unitDirs for supported
// backend unit files with no pid (the dark roster). unitDirs nil means UnitDirs().
func Collect(procRoot string, unitDirs []string) []types.Overlay {
	if procRoot == "" {
		procRoot = "/proc"
	}
	if unitDirs == nil {
		unitDirs = UnitDirs()
	}
	// Local overlays are systemd unit descriptions. macOS has neither
	// systemd cgroups nor a compatible unit roster, so there is no truthful
	// local overlay to publish here.
	if runtime.GOOS == "darwin" && procRoot == "/proc" {
		return nil
	}
	var out []types.Overlay
	ents, err := os.ReadDir(procRoot)
	if err == nil {
		for _, e := range ents {
			if !e.IsDir() {
				continue
			}
			pid, ok := parsePID(e.Name())
			if !ok {
				continue
			}
			comm, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "comm"))
			if err != nil || !isLocalComm(strings.TrimSpace(string(comm))) {
				continue
			}
			cg, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "cgroup"))
			if err != nil {
				continue
			}
			unit := unitOf(string(cg))
			if unit == "" {
				continue
			}
			desc := Description(unit, unitDirs)
			if desc == "" {
				continue
			}
			out = append(out, types.Overlay{PID: pid, Runtime: types.RuntimeLocal, Title: desc, SessionName: unit})
		}
	}
	out = append(out, darkFromUnits(unitDirs)...)
	return out
}

func darkFromUnits(unitDirs []string) []types.Overlay {
	seen := map[string]struct{}{}
	var out []types.Overlay
	for _, dir := range unitDirs {
		ents, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range ents {
			name := e.Name()
			if !strings.HasSuffix(name, ".service") {
				continue
			}
			unit := strings.TrimSuffix(name, ".service")
			if unit == "" {
				continue
			}
			if _, ok := seen[unit]; ok {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				continue
			}
			desc, exec := parseUnitMeta(raw)
			if !localExec(exec) {
				continue
			}
			seen[unit] = struct{}{}
			title := desc
			if title == "" {
				title = unit
			}
			out = append(out, types.Overlay{
				Runtime:     types.RuntimeLocal,
				SessionName: unit,
				Status:      "off",
				Dark:        true,
				Title:       title,
			})
		}
	}
	return out
}

func parseUnitMeta(raw []byte) (desc, exec string) {
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		switch key {
		case "Description":
			if desc == "" {
				desc = val
			}
		case "ExecStart":
			if exec == "" {
				exec = val
			}
		}
		if desc != "" && exec != "" {
			break
		}
	}
	return desc, exec
}

func localExec(exec string) bool {
	for _, needle := range []string{
		"llama-server", "local-brain", "llamafile", "llama-swap", "koboldcpp",
		"vllm", "sglang", "conflux", "ollama", "local-ai", "text-generation-",
		"trtllm-serve", "tritonserver", "ovms", "tabbyapi",
	} {
		if strings.Contains(exec, needle) {
			return true
		}
	}
	return false
}

// Description reads Description= from the first unit file found for unit.
func Description(unit string, unitDirs []string) string {
	mu.Lock()
	if d, ok := descs[unit]; ok {
		mu.Unlock()
		return d
	}
	mu.Unlock()
	var desc string
	for _, dir := range unitDirs {
		raw, err := os.ReadFile(filepath.Join(dir, unit+".service"))
		if err != nil {
			// Template instances (parlor-sidecar@x) live in the template file.
			if at := strings.IndexByte(unit, '@'); at >= 0 {
				raw, err = os.ReadFile(filepath.Join(dir, unit[:at+1]+".service"))
			}
			if err != nil {
				continue
			}
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), "Description="); ok {
				desc = strings.TrimSpace(v)
				break
			}
		}
		if desc != "" {
			break
		}
	}
	mu.Lock()
	descs[unit] = desc
	mu.Unlock()
	return desc
}

// unitOf returns "foo" when the cgroup's final path component is
// foo.service. The user manager (user@1000.service) and session scopes sit
// higher up the path and are not a process's own unit.
func unitOf(cgroup string) string {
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

func parsePID(name string) (int32, bool) {
	n := 0
	for i := 0; i < len(name); i++ {
		if name[i] < '0' || name[i] > '9' {
			return 0, false
		}
		n = n*10 + int(name[i]-'0')
	}
	return int32(n), n > 0
}
