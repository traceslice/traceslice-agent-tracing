package grokbuild

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
)

var safeConversationIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

type vscdbTurn struct {
	StartTime         time.Time
	EndTime           time.Time
	Model             string
	ReasoningEffort   string
	ContextTokensUsed int64
	LLMEndTimes       []time.Time
	LLMUsages         []ir.TokenUsage
	Tools             []ir.ToolCall
}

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
		return filepath.Join(home, "Library", "Application Support", "Cursor", "User", "globalStorage", "state.vscdb")
	case "windows":
		return filepath.Join(home, "AppData", "Roaming", "Cursor", "User", "globalStorage", "state.vscdb")
	default:
		return filepath.Join(home, ".config", "Cursor", "User", "globalStorage", "state.vscdb")
	}
}

// readVSCDBTurns reads conversation metadata (model, timestamps, tool outputs, token counts)
// from Cursor / Grok Build's local state.vscdb in read-only mode via the sqlite3 CLI.
// It fails open (returns nil) if the DB or sqlite3 CLI is unavailable.
func (a *Adapter) readVSCDBTurns(conversationID string) []vscdbTurn {
	if !safeConversationIDRe.MatchString(conversationID) {
		return nil
	}
	dbPath := a.stateDBPath()
	if dbPath == "" {
		return nil
	}
	if _, err := os.Stat(dbPath); err != nil {
		return nil
	}
	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	query := "SELECT key, value FROM cursorDiskKV WHERE key = 'composerData:" + conversationID +
		"' OR key LIKE 'bubbleId:" + conversationID + ":%';"
	cmd := exec.CommandContext(ctx, sqliteBin, "-readonly", "-json", dbPath, query)
	out, err := cmd.Output()
	if err != nil || len(out) == 0 {
		return nil
	}

	var rows []struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal(out, &rows); err != nil || len(rows) == 0 {
		return nil
	}

	composerKey := "composerData:" + conversationID
	bubblePrefix := "bubbleId:" + conversationID + ":"

	var composer vscdbComposerData
	hasComposer := false
	bubblesByID := make(map[string]vscdbBubble, len(rows))
	for _, r := range rows {
		if r.Key == composerKey {
			if json.Unmarshal([]byte(r.Value), &composer) == nil {
				hasComposer = true
			}
			continue
		}
		if strings.HasPrefix(r.Key, bubblePrefix) {
			bid := strings.TrimPrefix(r.Key, bubblePrefix)
			var b vscdbBubble
			if json.Unmarshal([]byte(r.Value), &b) == nil {
				bubblesByID[bid] = b
			}
		}
	}
	if !hasComposer || len(composer.FullConversationHeadersOnly) == 0 {
		return nil
	}

	defaultModel := strings.TrimSpace(composer.ModelConfig.ModelName)
	effort := ""
	for _, sm := range composer.ModelConfig.SelectedModels {
		if defaultModel == "" && sm.ModelID != "" {
			defaultModel = strings.TrimSpace(sm.ModelID)
		}
		for _, p := range sm.Parameters {
			if p.ID == "effort" && p.Value != "" {
				effort = p.Value
			}
		}
	}

	type orderedBubble struct {
		header vscdbBubbleHeader
		body   vscdbBubble
		has    bool
		ts     time.Time
	}
	ordered := make([]orderedBubble, 0, len(composer.FullConversationHeadersOnly))
	for _, h := range composer.FullConversationHeadersOnly {
		b, ok := bubblesByID[h.BubbleID]
		ts := parseTimestamp(b.CreatedAt)
		if ts.IsZero() {
			ts = parseTimestamp(h.CreatedAt)
		}
		ordered = append(ordered, orderedBubble{header: h, body: b, has: ok, ts: ts})
	}

	var turns []vscdbTurn
	var cur *vscdbTurn
	flush := func() {
		if cur != nil {
			turns = append(turns, *cur)
			cur = nil
		}
	}

	for idx, ob := range ordered {
		bType := ob.header.Type
		if ob.has && ob.body.Type != 0 {
			bType = ob.body.Type
		}
		if bType == 1 {
			flush()
			model := defaultModel
			if ob.has && ob.body.ModelInfo != nil && strings.TrimSpace(ob.body.ModelInfo.ModelName) != "" {
				model = strings.TrimSpace(ob.body.ModelInfo.ModelName)
			}
			cur = &vscdbTurn{
				StartTime:         ob.ts,
				EndTime:           ob.ts,
				Model:             model,
				ReasoningEffort:   effort,
				ContextTokensUsed: composer.ContextTokensUsed,
			}
			continue
		}
		if cur == nil {
			cur = &vscdbTurn{
				StartTime:         ob.ts,
				EndTime:           ob.ts,
				Model:             defaultModel,
				ReasoningEffort:   effort,
				ContextTokensUsed: composer.ContextTokensUsed,
			}
		}
		if !ob.ts.IsZero() && ob.ts.After(cur.EndTime) {
			cur.EndTime = ob.ts
		}
		if !ob.has {
			continue
		}
		if ob.body.ModelInfo != nil && strings.TrimSpace(ob.body.ModelInfo.ModelName) != "" {
			cur.Model = strings.TrimSpace(ob.body.ModelInfo.ModelName)
		}

		if ob.body.ToolFormerData != nil && strings.TrimSpace(ob.body.ToolFormerData.Name) != "" {
			tfd := ob.body.ToolFormerData
			st := ob.ts
			en := st
			if idx+1 < len(ordered) {
				next := ordered[idx+1]
				if !next.ts.IsZero() && !st.IsZero() && next.ts.After(st) {
					nextIsTool := next.has && next.body.ToolFormerData != nil && next.body.ToolFormerData.Name != ""
					if nextIsTool {
						en = next.ts
					} else if next.header.Grouping != nil && next.header.Grouping.ThinkingDurationMs > 0 {
						cand := next.ts.Add(-time.Duration(next.header.Grouping.ThinkingDurationMs) * time.Millisecond)
						if cand.After(st) {
							en = cand
						}
					} else if next.ts.Sub(st) <= 2*time.Second {
						en = next.ts
					}
				}
			}
			args := tfd.RawArgs
			if strings.TrimSpace(args) == "" {
				args = flattenRawJSON(tfd.Params)
			}
			res := flattenRawJSON(tfd.Result)
			status := strings.ToLower(strings.TrimSpace(tfd.Status))
			isErr := status == "error" || status == "failed"
			errMsg := ""
			if isErr {
				errMsg = res
				if errMsg == "" {
					errMsg = "tool status: " + status
				}
			}
			cur.Tools = append(cur.Tools, ir.ToolCall{
				CallID:       firstLineID(tfd.ToolCallID),
				Name:         strings.TrimSpace(tfd.Name),
				Arguments:    args,
				Result:       res,
				IsError:      isErr,
				ErrorMessage: errMsg,
				StartTime:    st,
				EndTime:      en,
			})
			continue
		}

		// Assistant text/thinking bubble: record step end timestamp and any non-zero token counts.
		if !ob.ts.IsZero() {
			cur.LLMEndTimes = append(cur.LLMEndTimes, ob.ts)
		}
		if ob.body.TokenCount != nil && (ob.body.TokenCount.InputTokens > 0 || ob.body.TokenCount.OutputTokens > 0) {
			cur.LLMUsages = append(cur.LLMUsages, ir.TokenUsage{
				Input:  ob.body.TokenCount.InputTokens,
				Output: ob.body.TokenCount.OutputTokens,
				Total:  ob.body.TokenCount.InputTokens + ob.body.TokenCount.OutputTokens,
			})
		}
	}
	flush()
	return turns
}

func firstLineID(s string) string {
	s = strings.TrimSpace(s)
	if nl := strings.IndexByte(s, '\n'); nl >= 0 {
		return strings.TrimSpace(s[:nl])
	}
	return s
}

type vscdbComposerData struct {
	ContextTokensUsed int64 `json:"contextTokensUsed"`
	ModelConfig       struct {
		ModelName      string `json:"modelName"`
		SelectedModels []struct {
			ModelID    string `json:"modelId"`
			Parameters []struct {
				ID    string `json:"id"`
				Value string `json:"value"`
			} `json:"parameters"`
		} `json:"selectedModels"`
	} `json:"modelConfig"`
	FullConversationHeadersOnly []vscdbBubbleHeader `json:"fullConversationHeadersOnly"`
}

type vscdbBubbleHeader struct {
	BubbleID  string `json:"bubbleId"`
	Type      int    `json:"type"`
	CreatedAt string `json:"createdAt"`
	Grouping  *struct {
		ThinkingDurationMs int64 `json:"thinkingDurationMs"`
	} `json:"grouping"`
}

type vscdbBubble struct {
	Type      int    `json:"type"`
	CreatedAt string `json:"createdAt"`
	Text      string `json:"text"`
	ModelInfo *struct {
		ModelName string `json:"modelName"`
	} `json:"modelInfo"`
	TokenCount *struct {
		InputTokens  int64 `json:"inputTokens"`
		OutputTokens int64 `json:"outputTokens"`
	} `json:"tokenCount"`
	ToolFormerData *struct {
		ToolCallID string          `json:"toolCallId"`
		Name       string          `json:"name"`
		Status     string          `json:"status"`
		RawArgs    string          `json:"rawArgs"`
		Params     json.RawMessage `json:"params"`
		Result     json.RawMessage `json:"result"`
	} `json:"toolFormerData"`
}
