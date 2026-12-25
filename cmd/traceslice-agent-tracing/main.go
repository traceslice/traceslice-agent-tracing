package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/traceslice/traceslice-agent-tracing/internal/agent"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/antigravity"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/claudecode"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/codex"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/dshdesktop"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/grokbuild"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/hermes"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/kimidesktop"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/opencode"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/pi"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/qodercn"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/traecn"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/workbuddy"
	"github.com/traceslice/traceslice-agent-tracing/internal/agent/zcode"
	"github.com/traceslice/traceslice-agent-tracing/internal/collector"
	"github.com/traceslice/traceslice-agent-tracing/internal/config"
	"github.com/traceslice/traceslice-agent-tracing/internal/otlp"
	"github.com/traceslice/traceslice-agent-tracing/internal/state"
	"github.com/traceslice/traceslice-agent-tracing/internal/version"
)

func main() {
	reg := agent.NewRegistry(
		antigravity.New(),
		claudecode.New(),
		codex.New(),
		dshdesktop.New(),
		grokbuild.New(),
		hermes.New(),
		kimidesktop.New(),
		opencode.New(),
		pi.New(),
		qodercn.New(),
		traecn.New(),
		workbuddy.New(),
		zcode.New(),
	)

	if len(os.Args) < 2 {
		printUsage(reg)
		os.Exit(1)
	}

	cmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch cmd {
	case "connect":
		err = runConnect(reg, args)
	case "disconnect":
		err = runDisconnect(reg, args)
	case "hook":
		// Hook mode is strictly fail-open: never return non-zero to the host agent.
		runHookFailOpen(reg, args)
		return
	case "sync":
		err = runSync(reg, args)
	case "status":
		err = runStatus(reg)
	case "doctor":
		err = runDoctor(reg)
	case "version", "-v", "--version":
		fmt.Println(version.Format())
		return
	case "help", "-h", "--help":
		printUsage(reg)
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		printUsage(reg)
		os.Exit(1)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage(reg *agent.Registry) {
	fmt.Printf(`traceslice-agent-tracing — lightweight OTLP trace collector for local AI agents

Usage:
  traceslice-agent-tracing <command> [flags]

Commands:
  connect <agent>      Configure credentials and register lifecycle hooks
  disconnect <agent>   Remove lifecycle hooks for an agent
  hook <agent>         Internal entrypoint invoked by host agent hooks (fail-open)
  sync <agent>         Manually export a local transcript file
  status               Show local configuration and export counters
  doctor               Verify config, registered hooks, and OTLP connectivity
  version              Print version info

Supported agents: %s
`, strings.Join(reg.Names(), ", "))
}

func runConnect(reg *agent.Registry, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return fmt.Errorf("usage: traceslice-agent-tracing connect <%s> [--endpoint <url>] --api-key <key>", strings.Join(reg.Names(), "|"))
	}
	ad, err := reg.Get(args[0])
	if err != nil {
		return err
	}

	fs := flag.NewFlagSet("connect", flag.ContinueOnError)
	endpoint := fs.String("endpoint", "", fmt.Sprintf("TraceSlice OTLP HTTP endpoint (default: %s)", config.DefaultEndpoint))
	apiKey := fs.String("api-key", "", "TraceSlice write-scope API key")
	environment := fs.String("environment", "", "Optional deployment environment label (e.g. dev, prod)")
	userID := fs.String("user-id", "", "Optional user ID attached to exported spans")
	tagsFlag := fs.String("tags", "", "Optional comma-separated tags (e.g. team:infra,local)")
	scope := fs.String("scope", "global", "Hook install scope: global or project")
	profile := fs.String("profile", "", "Agent profile(s) for profile-based runtimes like dsh-desktop (default: desktop)")
	captureContent := fs.Bool("capture-content", true, "Capture prompt/response content in native OTel plugins (e.g. dsh-desktop)")
	skipVerify := fs.Bool("skip-verify", false, "Skip live OTLP endpoint connectivity check")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	cwd, _ := os.Getwd()
	cfg, err := config.Load("")
	if err != nil {
		return err
	}
	if strings.TrimSpace(*endpoint) != "" {
		cfg.Endpoint = strings.TrimSpace(*endpoint)
	} else if strings.TrimSpace(cfg.Endpoint) == "" {
		cfg.Endpoint = config.DefaultEndpoint
	}
	if strings.TrimSpace(*apiKey) != "" {
		cfg.APIKey = strings.TrimSpace(*apiKey)
	}
	if strings.TrimSpace(*environment) != "" {
		cfg.Environment = strings.TrimSpace(*environment)
	}
	if strings.TrimSpace(*userID) != "" {
		cfg.UserID = strings.TrimSpace(*userID)
	}
	if strings.TrimSpace(*tagsFlag) != "" {
		var parsed []string
		for _, part := range strings.Split(*tagsFlag, ",") {
			if p := strings.TrimSpace(part); p != "" {
				parsed = append(parsed, p)
			}
		}
		cfg.Tags = parsed
	}

	ep, err := cfg.TraceEndpoint()
	if err != nil {
		return fmt.Errorf("%w (pass --endpoint)", err)
	}
	if strings.TrimSpace(cfg.APIKey) == "" {
		return fmt.Errorf("api key is required (pass --api-key)")
	}
	if *scope != "global" && *scope != "project" {
		return fmt.Errorf("invalid --scope %q (must be global or project)", *scope)
	}

	binPath, err := resolveBinaryPath()
	if err != nil {
		return err
	}

	res, err := ad.Install(agent.InstallOptions{
		BinaryPath:     binPath,
		Scope:          *scope,
		ProjectDir:     cwd,
		Endpoint:       ep,
		APIKey:         cfg.APIKey,
		Profile:        *profile,
		CaptureContent: *captureContent,
	})
	if err != nil {
		return fmt.Errorf("install %s hook: %w", ad.Name(), err)
	}

	cfg.Enabled = true
	cfg.Agents[ad.Name()] = config.AgentConfig{
		Enabled:     true,
		Scope:       *scope,
		ConfigPath:  res.ConfigPath,
		ConnectedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := config.Save(cfg); err != nil {
		return fmt.Errorf("save config: %w", err)
	}

	fmt.Printf("Configured %s -> %s\n", ad.Name(), ep)
	for _, note := range res.Notes {
		fmt.Printf("  • %s\n", note)
	}

	if !*skipVerify {
		exp, err := otlp.NewExporter(cfg)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), cfg.Timeout())
		defer cancel()
		if err := exp.Ping(ctx); err != nil {
			fmt.Printf("  ✗ OTLP verification failed: %v\n", err)
			fmt.Printf("    (Config and hook are saved; fix your API key/network and run `traceslice-agent-tracing doctor`, or pass `--skip-verify`.)\n")
			return fmt.Errorf("OTLP verification failed")
		}
		fmt.Printf("  ✓ Verified OTLP endpoint & API key\n")
	} else {
		fmt.Printf("  • Skipped OTLP connectivity verification (--skip-verify)\n")
	}
	fmt.Printf("✓ Connected %s successfully.\n", ad.Name())
	return nil
}

func runDisconnect(reg *agent.Registry, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return fmt.Errorf("usage: traceslice-agent-tracing disconnect <%s>", strings.Join(reg.Names(), "|"))
	}
	ad, err := reg.Get(args[0])
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("disconnect", flag.ContinueOnError)
	scope := fs.String("scope", "global", "Hook install scope: global or project")
	profile := fs.String("profile", "", "Agent profile(s) for profile-based runtimes like dsh-desktop (default: desktop)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	cwd, _ := os.Getwd()
	if err := ad.Uninstall(agent.InstallOptions{Scope: *scope, ProjectDir: cwd, Profile: *profile}); err != nil {
		return err
	}

	cfg, err := config.Load("")
	if err == nil {
		delete(cfg.Agents, ad.Name())
		_ = config.Save(cfg)
	}
	fmt.Printf("Disconnected %s (%s scope)\n", ad.Name(), *scope)
	return nil
}

func runHookFailOpen(reg *agent.Registry, args []string) {
	logger, closeLog, _ := collector.OpenFileLogger()
	defer closeLog()

	if len(args) == 0 {
		logger.Warn("hook invoked without agent name")
		return
	}
	ad, err := reg.Get(args[0])
	if err != nil {
		logger.Warn("hook invoked for unknown agent", "agent", args[0], "err", err)
		return
	}
	ta, ok := ad.(agent.TranscriptAdapter)
	if !ok {
		logger.Info("agent uses native OTel mode; hook invocation ignored", "agent", ad.Name())
		return
	}
	if _, err := collector.RunHook(context.Background(), ta, os.Stdin, logger); err != nil {
		logger.Warn("hook export failed (fail-open)", "agent", ad.Name(), "err", err)
	}
	if resp, ok := ad.(agent.HookResponder); ok {
		if out := resp.HookStdout(); out != "" {
			_, _ = io.WriteString(os.Stdout, out)
		}
	}
}

func runSync(reg *agent.Registry, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return fmt.Errorf("usage: traceslice-agent-tracing sync <%s> --file <transcript.jsonl> [--force]", strings.Join(reg.Names(), "|"))
	}
	ad, err := reg.Get(args[0])
	if err != nil {
		return err
	}
	ta, ok := ad.(agent.TranscriptAdapter)
	if !ok {
		return fmt.Errorf("agent %q uses %s mode and exports directly via runtime OTel plugin (manual transcript sync is not applicable)", ad.Name(), ad.Mode())
	}
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	filePath := fs.String("file", "", "Path to local transcript JSONL file (optional: auto-resolves latest if omitted)")
	force := fs.Bool("force", false, "Re-export turns even if already recorded in local state")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	cwd, _ := os.Getwd()
	cfg, err := config.Load(cwd)
	if err != nil {
		return err
	}

	target := strings.TrimSpace(*filePath)
	if target == "" {
		target, err = ta.ResolveTranscript(agent.HookEvent{CWD: cwd})
		if err != nil {
			return err
		}
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	summary, err := collector.SyncFile(context.Background(), ta, cfg, target, *force, logger)
	if err != nil {
		return err
	}
	fmt.Printf("Synced %s (%s): total=%d new=%d exported=%d skipped_outside_24h=%d warnings=%d\n",
		ad.Name(), summary.TranscriptPath, summary.TotalTurns, summary.NewTurns, summary.Exported, summary.SkippedWindow, summary.ParseWarnings)
	return nil
}

func runStatus(reg *agent.Registry) error {
	cfgPath, _ := config.FilePath()
	cfg, err := config.Load("")
	if err != nil {
		return err
	}
	ep, _ := cfg.TraceEndpoint()
	if ep == "" {
		ep = "(not configured)"
	}

	fmt.Printf("Config file : %s\n", cfgPath)
	fmt.Printf("Enabled     : %v\n", cfg.Enabled)
	fmt.Printf("Endpoint    : %s\n", ep)
	fmt.Printf("API Key     : %s\n", config.MaskAPIKey(cfg.APIKey))
	if cfg.Environment != "" {
		fmt.Printf("Environment : %s\n", cfg.Environment)
	}
	fmt.Println("\nAgents:")

	store, _ := state.Open()
	cwd, _ := os.Getwd()
	for _, name := range reg.Names() {
		ad, _ := reg.Get(name)
		chk := ad.Check(agent.InstallOptions{Scope: "global", ProjectDir: cwd})
		mark := "✗"
		if chk.Installed {
			mark = "✓"
		}
		extra := fmt.Sprintf(" [%s]", ad.Mode())
		if ad.Mode() == agent.ModeHookTranscript && store != nil {
			if st, err := store.Load(name); err == nil {
				extra += fmt.Sprintf(" | exported=%d", st.TotalExport)
				if st.LastError != "" {
					extra += fmt.Sprintf(" | last_err=%q", st.LastError)
				}
			}
		}
		fmt.Printf("  %s %-12s %s%s\n", mark, name, chk.Detail, extra)
	}
	return nil
}

func runDoctor(reg *agent.Registry) error {
	cfg, err := config.Load("")
	if err != nil {
		return err
	}

	okAll := true
	ep, err := cfg.TraceEndpoint()
	if err != nil {
		fmt.Printf("✗ Endpoint: %v\n", err)
		okAll = false
	} else {
		fmt.Printf("✓ Endpoint: %s\n", ep)
	}

	if strings.TrimSpace(cfg.APIKey) == "" {
		fmt.Printf("✗ API Key: not configured\n")
		okAll = false
	} else {
		fmt.Printf("✓ API Key: %s\n", config.MaskAPIKey(cfg.APIKey))
	}

	cwd, _ := os.Getwd()
	for _, name := range reg.Names() {
		ad, _ := reg.Get(name)
		chk := ad.Check(agent.InstallOptions{Scope: "global", ProjectDir: cwd})
		if chk.Installed {
			fmt.Printf("✓ Agent %-12s %s (%s)\n", name, chk.Detail, chk.ConfigPath)
		} else {
			fmt.Printf("- Agent %-12s %s\n", name, chk.Detail)
		}
	}

	if ep != "" && strings.TrimSpace(cfg.APIKey) != "" {
		exp, err := otlp.NewExporter(cfg)
		if err != nil {
			fmt.Printf("✗ OTLP client: %v\n", err)
			okAll = false
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), cfg.Timeout())
			defer cancel()
			if err := exp.Ping(ctx); err != nil {
				fmt.Printf("✗ OTLP connectivity: %v\n", err)
				okAll = false
			} else {
				fmt.Printf("✓ OTLP connectivity: reachable and authenticated\n")
			}
		}
	}

	if !okAll {
		return fmt.Errorf("doctor found issues")
	}
	return nil
}

func resolveBinaryPath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve executable path: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		return resolved, nil
	}
	return exe, nil
}
