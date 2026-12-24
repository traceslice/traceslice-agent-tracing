package traecn

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func (a *Adapter) stateDBPath() string {
	if a.StateDBPath != "" {
		return a.StateDBPath
	}
	home, err := a.homeDir()
	if err != nil || home == "" {
		return ""
	}
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "Trae CN", "User", "globalStorage", "state.vscdb")
	case "windows":
		return filepath.Join(home, "AppData", "Roaming", "Trae CN", "User", "globalStorage", "state.vscdb")
	default:
		return filepath.Join(home, ".config", "Trae CN", "User", "globalStorage", "state.vscdb")
	}
}

// lookupSessionModel reads the selected model for a Trae CN session from local globalStorage/state.vscdb
// in read-only mode via the sqlite3 CLI. It fails open (returns "") if the DB or sqlite3 CLI is unavailable.
func (a *Adapter) lookupSessionModel(sessionID, agentType string) string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ""
	}
	dbPath := a.stateDBPath()
	if dbPath == "" {
		return ""
	}
	if _, err := os.Stat(dbPath); err != nil {
		return ""
	}
	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		return ""
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	const query = "SELECT value FROM ItemTable WHERE key LIKE '%:AI.agent.model.session_selected_model';"
	cmd := exec.CommandContext(ctx, sqliteBin, "-readonly", "-json", dbPath, query)
	out, err := cmd.Output()
	if err != nil || len(out) == 0 {
		return ""
	}

	var rows []struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		return ""
	}
	for _, r := range rows {
		if model := parseSessionSelectedModel(r.Value, sessionID, agentType); model != "" {
			return model
		}
	}
	return ""
}

type sessionModelEntry struct {
	ModelID   string `json:"modelId"`
	ModelName string `json:"modelName"`
	Name      string `json:"name"`
}

func parseSessionSelectedModel(rawJSON, sessionID, agentType string) string {
	var sessions map[string]map[string]sessionModelEntry
	if err := json.Unmarshal([]byte(rawJSON), &sessions); err != nil {
		return ""
	}
	agents, ok := sessions[sessionID]
	if !ok || len(agents) == 0 {
		return ""
	}
	if agentType != "" {
		if entry, ok := agents[agentType]; ok {
			if m := normalizeModelID(firstNonEmpty(entry.ModelName, entry.Name, entry.ModelID)); m != "" {
				return m
			}
		}
	}
	for _, entry := range agents {
		if m := normalizeModelID(firstNonEmpty(entry.ModelName, entry.Name, entry.ModelID)); m != "" {
			return m
		}
	}
	return ""
}

// normalizeModelID strips Trae CN's internal "<agent>_<slot>__" prefix from model IDs
// such as "solo_agent_1__Doubao-Seed-Code" -> "Doubao-Seed-Code".
func normalizeModelID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if idx := strings.Index(raw, "__"); idx >= 0 && idx+2 < len(raw) {
		return strings.TrimSpace(raw[idx+2:])
	}
	return raw
}

func inferProvider(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case m == "":
		return ""
	case strings.Contains(m, "doubao") || strings.Contains(m, "seed"):
		return "bytedance"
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
	default:
		return "trae"
	}
}
