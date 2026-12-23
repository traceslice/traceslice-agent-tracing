package claudecompat

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/claudecode"
	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
)

// Spec parameterizes a Claude-Hooks-compatible agent (WorkBuddy, Qoder CN, ZCode, etc.).
type Spec struct {
	AgentName       string   // e.g. "workbuddy", "qoder-cn", "zcode"
	DirName         string   // e.g. ".workbuddy", ".qoder-cn", ".zcode"
	ConfigFileName  string   // e.g. "settings.json" or "config.json"
	SearchSubdirs   []string // subdirs under ~/<DirName> to search for fallback *.jsonl transcripts
	DefaultProvider string   // fallback provider when model name doesn't match a known vendor (empty omits provider)
	SetHooksEnable  bool     // true for agents like zcode that also require hooks.enabled = true
	ExtraNotes      []string // extra install hints (e.g. zcode hooks trust grant)
	HomeDir         string   // test override for os.UserHomeDir()
}

// Adapter implements agent.TranscriptAdapter for any Claude-Hooks-compatible agent.
type Adapter struct {
	spec Spec
}

// New creates a Claude-compatible adapter from Spec.
func New(spec Spec) *Adapter {
	return &Adapter{spec: spec}
}

func (a *Adapter) Name() string     { return a.spec.AgentName }
func (a *Adapter) Mode() agent.Mode { return agent.ModeHookTranscript }

func (a *Adapter) hookSubcommand() string {
	return "hook " + a.spec.AgentName
}

func (a *Adapter) homeDir() (string, error) {
	if a.spec.HomeDir != "" {
		return a.spec.HomeDir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home dir: %w", err)
	}
	return home, nil
}

func (a *Adapter) configPath(opts agent.InstallOptions) (string, error) {
	if opts.Scope == "project" && opts.ProjectDir != "" {
		return filepath.Join(opts.ProjectDir, a.spec.DirName, a.spec.ConfigFileName), nil
	}
	home, err := a.homeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, a.spec.DirName, a.spec.ConfigFileName), nil
}

// Install registers a Stop command hook in the agent's JSON settings/config file
// while preserving all existing settings and hooks.
func (a *Adapter) Install(opts agent.InstallOptions) (agent.InstallResult, error) {
	path, err := a.configPath(opts)
	if err != nil {
		return agent.InstallResult{}, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return agent.InstallResult{}, fmt.Errorf("create %s dir: %w", a.spec.AgentName, err)
	}

	root, err := readJSONMap(path)
	if err != nil {
		return agent.InstallResult{}, err
	}
	hooksMap, _ := root["hooks"].(map[string]any)
	if hooksMap == nil {
		hooksMap = map[string]any{}
	}
	if a.spec.SetHooksEnable {
		hooksMap["enabled"] = true
	}

	cmd := agent.FormatShellCommand(opts.BinaryPath, "hook", a.spec.AgentName)
	groups, _ := hooksMap["Stop"].([]any)
	updated := false
	newGroups := make([]any, 0, len(groups)+1)
	for _, rawGroup := range groups {
		groupMap, ok := rawGroup.(map[string]any)
		if !ok {
			newGroups = append(newGroups, rawGroup)
			continue
		}
		hooksSlice, ok := groupMap["hooks"].([]any)
		if !ok {
			newGroups = append(newGroups, groupMap)
			continue
		}
		newHooks := make([]any, 0, len(hooksSlice))
		matchedInGroup := false
		for _, rawHook := range hooksSlice {
			hookMap, ok := rawHook.(map[string]any)
			if !ok {
				newHooks = append(newHooks, rawHook)
				continue
			}
			existingCmd, _ := hookMap["command"].(string)
			if agent.MatchesHookCommand(existingCmd, a.hookSubcommand()) {
				matchedInGroup = true
				if !updated {
					hookMap["type"] = "command"
					hookMap["command"] = cmd
					newHooks = append(newHooks, hookMap)
					updated = true
				}
				continue
			}
			newHooks = append(newHooks, hookMap)
		}
		if matchedInGroup {
			if len(newHooks) > 0 {
				groupMap["hooks"] = newHooks
				newGroups = append(newGroups, groupMap)
			}
		} else {
			newGroups = append(newGroups, groupMap)
		}
	}
	if !updated {
		newGroups = append(newGroups, map[string]any{
			"hooks": []any{
				map[string]any{
					"type":    "command",
					"command": cmd,
				},
			},
		})
	}
	hooksMap["Stop"] = newGroups
	root["hooks"] = hooksMap

	if err := writeJSONMap(path, root); err != nil {
		return agent.InstallResult{}, err
	}

	notes := []string{"Registered Stop hook in " + path}
	notes = append(notes, a.spec.ExtraNotes...)
	return agent.InstallResult{
		ConfigPath: path,
		Notes:      notes,
	}, nil
}

// Uninstall removes our Stop hook entry without touching other hooks or settings.
func (a *Adapter) Uninstall(opts agent.InstallOptions) error {
	path, err := a.configPath(opts)
	if err != nil {
		return err
	}
	root, err := readJSONMap(path)
	if err != nil {
		return err
	}
	hooksMap, _ := root["hooks"].(map[string]any)
	if hooksMap == nil {
		return nil
	}
	rawStop, exists := hooksMap["Stop"]
	if !exists {
		return nil
	}
	groups, ok := rawStop.([]any)
	if !ok {
		return nil
	}
	kept := make([]any, 0, len(groups))
	removedAny := false
	for _, rawGroup := range groups {
		groupMap, ok := rawGroup.(map[string]any)
		if !ok {
			kept = append(kept, rawGroup)
			continue
		}
		hooksSlice, ok := groupMap["hooks"].([]any)
		if !ok {
			kept = append(kept, groupMap)
			continue
		}
		hkept := make([]any, 0, len(hooksSlice))
		removedInGroup := false
		for _, rawHook := range hooksSlice {
			hookMap, ok := rawHook.(map[string]any)
			if !ok {
				hkept = append(hkept, rawHook)
				continue
			}
			existingCmd, _ := hookMap["command"].(string)
			if agent.MatchesHookCommand(existingCmd, a.hookSubcommand()) {
				removedInGroup = true
				removedAny = true
				continue
			}
			hkept = append(hkept, hookMap)
		}
		if removedInGroup {
			if len(hkept) > 0 {
				groupMap["hooks"] = hkept
				kept = append(kept, groupMap)
			}
		} else {
			kept = append(kept, groupMap)
		}
	}
	if !removedAny {
		return nil
	}
	if len(kept) == 0 {
		delete(hooksMap, "Stop")
	} else {
		hooksMap["Stop"] = kept
	}
	if len(hooksMap) == 0 {
		delete(root, "hooks")
	} else {
		root["hooks"] = hooksMap
	}
	return writeJSONMap(path, root)
}

// Check verifies whether our Stop hook is present in the agent's config file.
func (a *Adapter) Check(opts agent.InstallOptions) agent.CheckResult {
	path, err := a.configPath(opts)
	if err != nil {
		return agent.CheckResult{Detail: err.Error()}
	}
	root, err := readJSONMap(path)
	if err != nil {
		return agent.CheckResult{ConfigPath: path, Detail: err.Error()}
	}
	hooksMap, _ := root["hooks"].(map[string]any)
	if hooksMap == nil {
		return agent.CheckResult{ConfigPath: path, Detail: "Stop hook not registered"}
	}
	groups, _ := hooksMap["Stop"].([]any)
	for _, rawGroup := range groups {
		groupMap, ok := rawGroup.(map[string]any)
		if !ok {
			continue
		}
		hooksSlice, _ := groupMap["hooks"].([]any)
		for _, rawHook := range hooksSlice {
			hookMap, ok := rawHook.(map[string]any)
			if !ok {
				continue
			}
			existingCmd, _ := hookMap["command"].(string)
			if agent.MatchesHookCommand(existingCmd, a.hookSubcommand()) {
				return agent.CheckResult{Installed: true, ConfigPath: path, Detail: "Stop hook registered"}
			}
		}
	}
	return agent.CheckResult{ConfigPath: path, Detail: "Stop hook not registered"}
}

// ParseHookStdin decodes Claude-compatible hook stdin JSON ({session_id, transcript_path, cwd, hook_event_name}).
func (a *Adapter) ParseHookStdin(data []byte) (agent.HookEvent, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return agent.HookEvent{}, nil
	}
	var raw struct {
		SessionID      string `json:"session_id"`
		TranscriptPath string `json:"transcript_path"`
		CWD            string `json:"cwd"`
		HookEventName  string `json:"hook_event_name"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return agent.HookEvent{}, fmt.Errorf("parse %s hook stdin: %w", a.spec.AgentName, err)
	}
	return agent.HookEvent{
		SessionID:      raw.SessionID,
		TranscriptPath: raw.TranscriptPath,
		CWD:            raw.CWD,
		EventName:      raw.HookEventName,
	}, nil
}

// ResolveTranscript uses transcript_path from hook stdin, or falls back to scanning local session JSONL files.
func (a *Adapter) ResolveTranscript(ev agent.HookEvent) (string, error) {
	if ev.TranscriptPath != "" {
		if _, err := os.Stat(ev.TranscriptPath); err == nil {
			return ev.TranscriptPath, nil
		}
	}
	home, err := a.homeDir()
	if err != nil {
		return "", err
	}

	subdirs := a.spec.SearchSubdirs
	if len(subdirs) == 0 {
		subdirs = []string{"projects", "sessions"}
	}
	var candidates []string
	for _, sub := range subdirs {
		root := filepath.Join(home, a.spec.DirName, sub)
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".jsonl") {
				return nil
			}
			if strings.Contains(p, string(filepath.Separator)+"subagents"+string(filepath.Separator)) {
				return nil
			}
			if ev.SessionID == "" || strings.Contains(filepath.Base(p), ev.SessionID) {
				candidates = append(candidates, p)
			}
			return nil
		})
	}
	if len(candidates) == 0 {
		return "", fmt.Errorf("no %s transcript jsonl found for session %q", a.spec.AgentName, ev.SessionID)
	}
	sort.Slice(candidates, func(i, j int) bool {
		ii, err1 := os.Stat(candidates[i])
		jj, err2 := os.Stat(candidates[j])
		if err1 != nil || err2 != nil {
			return candidates[i] > candidates[j]
		}
		return ii.ModTime().After(jj.ModTime())
	})
	return candidates[0], nil
}

// ParseTranscript parses a Claude-compatible session JSONL file and stamps AgentName/Name for this agent.
func (a *Adapter) ParseTranscript(path string) ([]ir.Turn, error) {
	res, err := a.ParseTranscriptWithOptions(path, agent.ParseOptions{IncludeUnfinalized: true})
	if err != nil {
		return nil, err
	}
	return res.Turns, nil
}

// ParseTranscriptWithOptions parses a Claude-compatible session JSONL file with diagnostic logging.
func (a *Adapter) ParseTranscriptWithOptions(path string, opts agent.ParseOptions) (agent.ParseResult, error) {
	res, err := claudecode.New().ParseTranscriptWithOptions(path, opts)
	if err != nil {
		return agent.ParseResult{}, err
	}
	for i := range res.Turns {
		turnNumber := i + 1
		res.Turns[i].AgentName = a.spec.AgentName
		res.Turns[i].Name = fmt.Sprintf("%s.turn #%d", a.spec.AgentName, turnNumber)
		if res.Turns[i].Metadata == nil {
			res.Turns[i].Metadata = map[string]string{}
		}
		delete(res.Turns[i].Metadata, claudecode.AgentName+".turn_number")
		res.Turns[i].Metadata[a.spec.AgentName+".turn_number"] = strconv.Itoa(turnNumber)
		for j := range res.Turns[i].LLMCalls {
			if p := inferProvider(res.Turns[i].LLMCalls[j].Model); p != "" {
				res.Turns[i].LLMCalls[j].Provider = p
			} else {
				res.Turns[i].LLMCalls[j].Provider = a.spec.DefaultProvider
			}
		}
	}
	return res, nil
}

func inferProvider(model string) string {
	m := strings.ToLower(model)
	switch {
	case strings.Contains(m, "claude"):
		return "anthropic"
	case strings.Contains(m, "gpt") || strings.HasPrefix(m, "o1") || strings.HasPrefix(m, "o3") || strings.HasPrefix(m, "o4"):
		return "openai"
	case strings.Contains(m, "glm"):
		return "zhipu"
	case strings.Contains(m, "qwen"):
		return "alibaba"
	case strings.Contains(m, "deepseek"):
		return "deepseek"
	case strings.Contains(m, "hunyuan"):
		return "tencent"
	case strings.Contains(m, "gemini"):
		return "google"
	case strings.Contains(m, "kimi") || strings.Contains(m, "moonshot"):
		return "moonshot"
	case strings.Contains(m, "minimax"):
		return "minimax"
	case strings.Contains(m, "doubao") || strings.Contains(m, "seed"):
		return "bytedance"
	default:
		return ""
	}
}

func readJSONMap(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]any{}, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

func writeJSONMap(path string, m map[string]any) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
