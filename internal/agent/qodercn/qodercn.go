package qodercn

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/claudecompat"
	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
)

const AgentName = "qoder-cn"

// Adapter implements agent.ContextualTranscriptAdapter for Alibaba Qoder CN.
// Hook registration and transcript parsing reuse claudecompat, and per-tool
// StartTime/EndTime are enriched from ~/.qoder-cn/logs/sessions/.../segments/*.jsonl
// because Qoder CN's transcript writer flushes tool_result entries with a ~100ms cadence.
type Adapter struct {
	*claudecompat.Adapter
	homeDir string
}

// New returns an Alibaba Qoder CN adapter (Claude-Hooks-compatible).
func New() *Adapter {
	return NewWithHome("")
}

// NewWithHome creates a Qoder CN adapter with an explicit home directory (for tests).
func NewWithHome(homeDir string) *Adapter {
	return &Adapter{
		Adapter: claudecompat.New(claudecompat.Spec{
			AgentName:       AgentName,
			DirName:         ".qoder-cn",
			ConfigFileName:  "settings.json",
			SearchSubdirs:   []string{"projects", "sessions", "transcripts"},
			DefaultProvider: "qoder",
			HomeDir:         homeDir,
		}),
		homeDir: homeDir,
	}
}

// ParseTranscript parses a Qoder CN session JSONL file and enriches tool timings from session segment logs.
func (a *Adapter) ParseTranscript(path string) ([]ir.Turn, error) {
	res, err := a.ParseTranscriptWithOptions(path, agent.ParseOptions{IncludeUnfinalized: true})
	if err != nil {
		return nil, err
	}
	return res.Turns, nil
}

// ParseTranscriptWithOptions parses a Qoder CN session JSONL file with diagnostic logging
// and enriches per-tool StartTime/EndTime from session segment logs when available.
func (a *Adapter) ParseTranscriptWithOptions(path string, opts agent.ParseOptions) (agent.ParseResult, error) {
	res, err := a.Adapter.ParseTranscriptWithOptions(path, opts)
	if err != nil {
		return agent.ParseResult{}, err
	}
	a.enrichToolTimingsFromSegmentLogs(path, res.Turns)
	return res, nil
}

type segmentEvent struct {
	TS         string `json:"ts"`
	Type       string `json:"type"`
	ToolCallID string `json:"tool_call_id"`
}

type toolTiming struct {
	start time.Time
	end   time.Time
}

func (a *Adapter) enrichToolTimingsFromSegmentLogs(transcriptPath string, turns []ir.Turn) {
	hasTools := false
	var sessionID string
	for i := range turns {
		if sessionID == "" && turns[i].SessionID != "" {
			sessionID = turns[i].SessionID
		}
		if len(turns[i].ToolCalls) > 0 {
			hasTools = true
		}
	}
	if !hasTools {
		return
	}
	if sessionID == "" {
		base := filepath.Base(transcriptPath)
		sessionID = strings.TrimSuffix(base, filepath.Ext(base))
	}
	if sessionID == "" {
		return
	}

	segmentFiles := a.findSegmentLogFiles(transcriptPath, sessionID)
	if len(segmentFiles) == 0 {
		return
	}

	timings := map[string]*toolTiming{}
	for _, segPath := range segmentFiles {
		readSegmentTimings(segPath, timings)
	}
	if len(timings) == 0 {
		return
	}

	for i := range turns {
		for j := range turns[i].ToolCalls {
			tc := &turns[i].ToolCalls[j]
			if tc.CallID == "" {
				continue
			}
			tm, ok := timings[tc.CallID]
			if !ok || tm.start.IsZero() || tm.end.IsZero() || tm.end.Before(tm.start) {
				continue
			}
			tc.StartTime = tm.start
			tc.EndTime = tm.end
			if !turns[i].StartTime.IsZero() && tc.StartTime.Before(turns[i].StartTime) {
				turns[i].StartTime = tc.StartTime
			}
			if !turns[i].EndTime.IsZero() && tc.EndTime.After(turns[i].EndTime) {
				turns[i].EndTime = tc.EndTime
			}
		}
	}
}

func (a *Adapter) findSegmentLogFiles(transcriptPath, sessionID string) []string {
	var qoderRoots []string
	// If transcript lives under <root>/projects/<slug>/<session>.jsonl, check <root> first.
	projDir := filepath.Dir(transcriptPath)
	projectsParent := filepath.Dir(projDir)
	projectSlug := ""
	if filepath.Base(projectsParent) == "projects" {
		projectSlug = filepath.Base(projDir)
		qoderRoots = append(qoderRoots, filepath.Dir(projectsParent))
	}

	home := a.homeDir
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home != "" {
		defaultRoot := filepath.Join(home, ".qoder-cn")
		if len(qoderRoots) == 0 || qoderRoots[0] != defaultRoot {
			qoderRoots = append(qoderRoots, defaultRoot)
		}
	}

	for _, root := range qoderRoots {
		if projectSlug != "" {
			pattern := filepath.Join(root, "logs", "sessions", projectSlug, sessionID, "segments", "*.jsonl")
			if matches, err := filepath.Glob(pattern); err == nil && len(matches) > 0 {
				return matches
			}
		}
		fallback := filepath.Join(root, "logs", "sessions", "*", sessionID, "segments", "*.jsonl")
		if matches, err := filepath.Glob(fallback); err == nil && len(matches) > 0 {
			return matches
		}
	}
	return nil
}

func readSegmentTimings(path string, out map[string]*toolTiming) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		// Fast pre-check to skip unrelated log lines before JSON decoding.
		if !strings.Contains(line, `"tool.requested"`) && !strings.Contains(line, `"tool.execution.finished"`) {
			continue
		}
		var ev segmentEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		if ev.ToolCallID == "" || ev.TS == "" {
			continue
		}
		ts, err := time.Parse(time.RFC3339Nano, ev.TS)
		if err != nil {
			continue
		}
		tm := out[ev.ToolCallID]
		if tm == nil {
			tm = &toolTiming{}
			out[ev.ToolCallID] = tm
		}
		switch ev.Type {
		case "tool.requested":
			if tm.start.IsZero() || ts.Before(tm.start) {
				tm.start = ts
			}
		case "tool.execution.finished":
			if tm.end.IsZero() || ts.After(tm.end) {
				tm.end = ts
			}
		}
	}
}
