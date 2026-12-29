package state

import "testing"

func TestStoreSaveLoadAndDedup(t *testing.T) {
	store := OpenDir(t.TempDir())

	st, err := store.Load("codex")
	if err != nil {
		t.Fatalf("Load empty: %v", err)
	}
	if st.IsExported("/tmp/a.jsonl", "turn-1") {
		t.Fatal("expected turn-1 not exported")
	}

	st.MarkExported("/tmp/a.jsonl", "turn-1", 42)
	st.TotalExport = 1
	if err := store.Save("codex", st); err != nil {
		t.Fatalf("Save: %v", err)
	}

	reloaded, err := store.Load("codex")
	if err != nil {
		t.Fatalf("Load reloaded: %v", err)
	}
	if !reloaded.IsExported("/tmp/a.jsonl", "turn-1") {
		t.Fatal("expected turn-1 exported after reload")
	}
	if reloaded.Files["/tmp/a.jsonl"].LastLine != 42 {
		t.Fatalf("expected last_line=42, got %d", reloaded.Files["/tmp/a.jsonl"].LastLine)
	}
}
