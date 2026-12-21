package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/traceslice/traceslice-agent-tracing/internal/config"
)

// FileCursor tracks incremental export progress for a single transcript file.
type FileCursor struct {
	ExportedTurns map[string]bool `json:"exported_turns,omitempty"`
	LastLine      int             `json:"last_line,omitempty"`
	LastExportAt  string          `json:"last_export_at,omitempty"`
}

// AgentState persists cursors and last sync metadata for one agent.
type AgentState struct {
	Files       map[string]FileCursor `json:"files"`
	LastRunAt   string                `json:"last_run_at,omitempty"`
	LastError   string                `json:"last_error,omitempty"`
	TotalExport int                   `json:"total_export,omitempty"`
}

// Store manages per-agent cursor persistence on disk.
type Store struct {
	dir string
}

// Open opens a state store in ~/.traceslice/state (or TRACESLICE_CONFIG_DIR/state).
func Open() (*Store, error) {
	dir, err := config.StateDir()
	if err != nil {
		return nil, err
	}
	return OpenDir(dir), nil
}

// OpenDir opens a state store in the given directory.
func OpenDir(dir string) *Store {
	return &Store{dir: dir}
}

func (s *Store) filePath(agent string) string {
	return filepath.Join(s.dir, agent+".json")
}

// Load returns the persisted state for an agent (empty state if not found).
func (s *Store) Load(agent string) (AgentState, error) {
	st := AgentState{Files: map[string]FileCursor{}}
	data, err := os.ReadFile(s.filePath(agent))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return st, nil
		}
		return st, fmt.Errorf("read state %s: %w", agent, err)
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return AgentState{Files: map[string]FileCursor{}}, fmt.Errorf("parse state %s: %w", agent, err)
	}
	if st.Files == nil {
		st.Files = map[string]FileCursor{}
	}
	return st, nil
}

// Save writes the agent state atomically.
func (s *Store) Save(agent string, st AgentState) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	st.LastRunAt = time.Now().UTC().Format(time.RFC3339)
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	data = append(data, '\n')

	path := s.filePath(agent)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write temp state: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("commit state: %w", err)
	}
	return nil
}

// IsExported checks whether a turn key for a given transcript file has already been exported.
func (st *AgentState) IsExported(filePath, turnKey string) bool {
	fc, ok := st.Files[filePath]
	if !ok || fc.ExportedTurns == nil {
		return false
	}
	return fc.ExportedTurns[turnKey]
}

// MarkExported records a turn key as exported for a transcript file.
func (st *AgentState) MarkExported(filePath, turnKey string, lastLine int) {
	if st.Files == nil {
		st.Files = map[string]FileCursor{}
	}
	fc := st.Files[filePath]
	if fc.ExportedTurns == nil {
		fc.ExportedTurns = map[string]bool{}
	}
	fc.ExportedTurns[turnKey] = true
	if lastLine > fc.LastLine {
		fc.LastLine = lastLine
	}
	fc.LastExportAt = time.Now().UTC().Format(time.RFC3339)
	st.Files[filePath] = fc
}
