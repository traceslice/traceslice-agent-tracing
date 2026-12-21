package collector

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/config"
	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
	"github.com/traceslice/traceslice-agent-tracing/internal/otlp"
	"github.com/traceslice/traceslice-agent-tracing/internal/state"
)

// SyncSummary summarizes one transcript sync/hook execution.
type SyncSummary struct {
	TranscriptPath string
	TotalTurns     int
	NewTurns       int
	Exported       int
	SkippedWindow  int
}

// RunHook processes a hook invocation from stdin for the given transcript adapter.
// Callers in hook mode should treat errors as fail-open (log locally, exit 0).
func RunHook(ctx context.Context, ad agent.TranscriptAdapter, stdin io.Reader, logger *slog.Logger) (SyncSummary, error) {
	data, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
	if err != nil {
		return SyncSummary{}, fmt.Errorf("read hook stdin: %w", err)
	}
	ev, err := ad.ParseHookStdin(data)
	if err != nil {
		return SyncSummary{}, err
	}
	if filter, ok := ad.(interface{ ShouldExportHookEvent(agent.HookEvent) bool }); ok && !filter.ShouldExportHookEvent(ev) {
		logger.Info("buffered intermediate hook event", "agent", ad.Name(), "event", ev.EventName)
		return SyncSummary{}, nil
	}
	cwd := ev.CWD
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	cfg, err := config.Load(cwd)
	if err != nil {
		return SyncSummary{}, err
	}
	if !cfg.Enabled {
		logger.Info("tracing disabled by configuration", "agent", ad.Name())
		return SyncSummary{}, nil
	}

	transcriptPath, err := ad.ResolveTranscript(ev)
	if err != nil {
		return SyncSummary{}, err
	}
	return SyncFile(ctx, ad, cfg, transcriptPath, false, logger)
}

// SyncFile parses a transcript file, filters out already-exported turns (unless force=true),
// exports new turns via OTLP, and updates the local cursor state.
func SyncFile(
	ctx context.Context,
	ad agent.TranscriptAdapter,
	cfg config.Config,
	transcriptPath string,
	force bool,
	logger *slog.Logger,
) (SyncSummary, error) {
	var summary SyncSummary
	summary.TranscriptPath = transcriptPath

	store, err := state.Open()
	if err != nil {
		return summary, err
	}
	return syncFileWithStore(ctx, ad, cfg, store, transcriptPath, force, logger)
}

func syncFileWithStore(
	ctx context.Context,
	ad agent.TranscriptAdapter,
	cfg config.Config,
	store *state.Store,
	transcriptPath string,
	force bool,
	logger *slog.Logger,
) (SyncSummary, error) {
	summary := SyncSummary{TranscriptPath: transcriptPath}

	turns, err := ad.ParseTranscript(transcriptPath)
	if err != nil {
		return summary, err
	}
	summary.TotalTurns = len(turns)
	if len(turns) == 0 {
		return summary, nil
	}

	st, err := store.Load(ad.Name())
	if err != nil {
		return summary, err
	}

	var pending []ir.Turn
	for _, t := range turns {
		if !force && st.IsExported(transcriptPath, t.TurnID) {
			continue
		}
		pending = append(pending, t)
	}
	summary.NewTurns = len(pending)
	if len(pending) == 0 {
		return summary, nil
	}

	exp, err := otlp.NewExporter(cfg)
	if err != nil {
		st.LastError = err.Error()
		_ = store.Save(ad.Name(), st)
		return summary, err
	}

	exportCtx, cancel := context.WithTimeout(ctx, cfg.Timeout())
	defer cancel()

	res, err := exp.Export(exportCtx, pending)
	if err != nil {
		st.LastError = err.Error()
		_ = store.Save(ad.Name(), st)
		return summary, err
	}

	for _, t := range pending {
		st.MarkExported(transcriptPath, t.TurnID, t.LastSourceLine)
	}
	st.LastError = ""
	st.TotalExport += res.Exported
	if err := store.Save(ad.Name(), st); err != nil {
		logger.Warn("failed to persist state cursor", "agent", ad.Name(), "err", err)
	}

	summary.Exported = res.Exported
	summary.SkippedWindow = res.Skipped
	logger.Info("exported agent turns",
		"agent", ad.Name(),
		"file", filepath.Base(transcriptPath),
		"exported", res.Exported,
		"skipped_window", res.Skipped,
	)
	return summary, nil
}

// OpenFileLogger opens ~/.traceslice/logs/collector.log for append-only diagnostic logging.
func OpenFileLogger() (*slog.Logger, func(), error) {
	path, err := config.LogFilePath()
	if err != nil {
		return slog.New(slog.NewTextHandler(io.Discard, nil)), func() {}, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return slog.New(slog.NewTextHandler(io.Discard, nil)), func() {}, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return slog.New(slog.NewTextHandler(io.Discard, nil)), func() {}, err
	}
	logger := slog.New(slog.NewJSONHandler(f, &slog.HandlerOptions{
		Level: slog.LevelInfo,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				a.Value = slog.StringValue(time.Now().UTC().Format(time.RFC3339))
			}
			return a
		},
	}))
	return logger, func() { _ = f.Close() }, nil
}
