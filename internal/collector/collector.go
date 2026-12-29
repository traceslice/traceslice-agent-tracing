package collector

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/config"
	"github.com/traceslice/traceslice-agent-tracing/internal/ir"
	"github.com/traceslice/traceslice-agent-tracing/internal/otlp"
	"github.com/traceslice/traceslice-agent-tracing/internal/state"
)

// hookFlushRetryDelays controls bounded retries in RunHook when the host agent
// invokes a Stop hook slightly before flushing the trailing assistant message to disk.
var hookFlushRetryDelays = []time.Duration{
	150 * time.Millisecond,
	300 * time.Millisecond,
	500 * time.Millisecond,
}

// SyncSummary summarizes one transcript sync/hook execution.
type SyncSummary struct {
	TranscriptPath     string
	TotalTurns         int
	DedupedTurns       int
	NewTurns           int
	Exported           int
	SkippedWindow      int
	SkippedUnfinalized int
	ParseWarnings      int
}

// RunHook processes a hook invocation from stdin for the given transcript adapter.
// Callers in hook mode should treat errors as fail-open (log locally, exit 0).
func RunHook(ctx context.Context, ad agent.TranscriptAdapter, stdin io.Reader, logger *slog.Logger) (SyncSummary, error) {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	data, err := io.ReadAll(io.LimitReader(stdin, 16<<20))
	if err != nil {
		return SyncSummary{}, fmt.Errorf("read hook stdin: %w", err)
	}
	unlock, err := acquireAdapterLock(ctx, ad, logger)
	if err != nil {
		return SyncSummary{}, err
	}
	defer unlock()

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
	store, err := state.Open()
	if err != nil {
		return SyncSummary{}, err
	}
	return runHookSyncWithRetry(ctx, ad, cfg, store, transcriptPath, agent.ParseOptions{
		StoppedTurnID:      ev.TurnID,
		IncludeUnfinalized: false,
		Logger:             logger,
	}, logger)
}

func runHookSyncWithRetry(
	ctx context.Context,
	ad agent.TranscriptAdapter,
	cfg config.Config,
	store *state.Store,
	transcriptPath string,
	parseOpts agent.ParseOptions,
	logger *slog.Logger,
) (SyncSummary, error) {
	summary, err := syncFileWithStore(ctx, ad, cfg, store, transcriptPath, false, parseOpts, logger)
	if err != nil || summary.Exported > 0 || summary.SkippedUnfinalized == 0 {
		return summary, err
	}
	for _, delay := range hookFlushRetryDelays {
		select {
		case <-ctx.Done():
			return summary, ctx.Err()
		case <-time.After(delay):
		}
		summary, err = syncFileWithStore(ctx, ad, cfg, store, transcriptPath, false, parseOpts, logger)
		if err != nil || summary.Exported > 0 || summary.SkippedUnfinalized == 0 {
			return summary, err
		}
	}
	return summary, nil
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
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	unlock, err := acquireAdapterLock(ctx, ad, logger)
	if err != nil {
		return SyncSummary{TranscriptPath: transcriptPath}, err
	}
	defer unlock()

	store, err := state.Open()
	if err != nil {
		return SyncSummary{TranscriptPath: transcriptPath}, err
	}
	return syncFileWithStore(ctx, ad, cfg, store, transcriptPath, force, agent.ParseOptions{
		IncludeUnfinalized: true,
		Logger:             logger,
	}, logger)
}

func syncFileWithStore(
	ctx context.Context,
	ad agent.TranscriptAdapter,
	cfg config.Config,
	store *state.Store,
	transcriptPath string,
	force bool,
	parseOpts agent.ParseOptions,
	logger *slog.Logger,
) (SyncSummary, error) {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	summary := SyncSummary{TranscriptPath: transcriptPath}

	var turns []ir.Turn
	if ctxAd, ok := ad.(agent.ContextualTranscriptAdapter); ok {
		res, err := ctxAd.ParseTranscriptWithOptions(transcriptPath, parseOpts)
		if err != nil {
			return summary, err
		}
		turns = res.Turns
		summary.SkippedUnfinalized = res.SkippedUnfinalized
		summary.ParseWarnings = res.Warnings
	} else {
		var err error
		turns, err = ad.ParseTranscript(transcriptPath)
		if err != nil {
			return summary, err
		}
	}

	summary.TotalTurns = len(turns)
	if len(turns) == 0 {
		logger.Info("hook/sync completed with no exportable turns",
			"agent", ad.Name(),
			"file", filepath.Base(transcriptPath),
			"total_turns", summary.TotalTurns,
			"skipped_unfinalized", summary.SkippedUnfinalized,
			"parse_warnings", summary.ParseWarnings,
		)
		return summary, nil
	}

	st, err := store.Load(ad.Name())
	if err != nil {
		return summary, err
	}

	var pending []ir.Turn
	for _, t := range turns {
		if !force && st.IsExported(transcriptPath, t.TurnID) {
			summary.DedupedTurns++
			continue
		}
		pending = append(pending, t)
	}
	summary.NewTurns = len(pending)
	if len(pending) == 0 {
		logger.Info("all turns already exported",
			"agent", ad.Name(),
			"file", filepath.Base(transcriptPath),
			"total_turns", summary.TotalTurns,
			"deduped_turns", summary.DedupedTurns,
			"skipped_unfinalized", summary.SkippedUnfinalized,
			"parse_warnings", summary.ParseWarnings,
		)
		return summary, nil
	}

	exp, err := otlp.NewExporter(cfg)
	if err != nil {
		st.LastError = err.Error()
		_ = store.Save(ad.Name(), st)
		return summary, err
	}

	// Export turn-by-turn so partial progress is persisted on transient failure.
	for _, turn := range pending {
		exportCtx, cancel := context.WithTimeout(ctx, cfg.Timeout())
		res, err := exp.Export(exportCtx, []ir.Turn{turn})
		cancel()
		if err != nil {
			st.LastError = err.Error()
			_ = store.Save(ad.Name(), st)
			logger.Warn("failed to export turn; remaining turns stay retryable",
				"agent", ad.Name(),
				"file", filepath.Base(transcriptPath),
				"turn_id", turn.TurnID,
				"exported_so_far", summary.Exported,
				"err", err,
			)
			return summary, err
		}

		st.MarkExported(transcriptPath, turn.TurnID, turn.LastSourceLine)
		st.LastError = ""
		st.TotalExport += res.Exported
		if err := store.Save(ad.Name(), st); err != nil {
			logger.Warn("failed to persist state cursor", "agent", ad.Name(), "err", err)
		}

		summary.Exported += res.Exported
		summary.SkippedWindow += res.Skipped
	}

	logger.Info("exported agent turns",
		"agent", ad.Name(),
		"file", filepath.Base(transcriptPath),
		"total_turns", summary.TotalTurns,
		"new_turns", summary.NewTurns,
		"deduped_turns", summary.DedupedTurns,
		"exported", summary.Exported,
		"skipped_window", summary.SkippedWindow,
		"skipped_unfinalized", summary.SkippedUnfinalized,
		"parse_warnings", summary.ParseWarnings,
	)
	return summary, nil
}

func acquireAdapterLock(ctx context.Context, ad agent.Adapter, logger *slog.Logger) (func(), error) {
	lp, ok := ad.(agent.ProcessLockProvider)
	if !ok {
		return func() {}, nil
	}
	lockName := strings.TrimSpace(lp.ProcessLockName())
	if lockName == "" {
		return func() {}, nil
	}
	stateDir, err := config.StateDir()
	if err != nil {
		return nil, fmt.Errorf("resolve process lock dir: %w", err)
	}
	lockPath := filepath.Join(stateDir, lockName)
	unlock, err := state.LockFile(ctx, lockPath)
	if err != nil {
		logger.Warn("failed to acquire process lock", "agent", ad.Name(), "lock", lockPath, "err", err)
		return nil, err
	}
	return unlock, nil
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
