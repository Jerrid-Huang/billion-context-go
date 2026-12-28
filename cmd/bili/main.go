// Command bili is a context-compression proxy for AI agents.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"billioncontext/internal/config"
	"billioncontext/internal/pipeline/ledger"
	pipelinestore "billioncontext/internal/pipeline/store"
	"billioncontext/internal/proxy"
	"billioncontext/internal/server"
	"billioncontext/internal/storage"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "bili: "+err.Error())
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: bili start --dsn DSN [--addr HOST:PORT] | bili version")
	}
	switch args[0] {
	case "start":
		return start(args[1:])
	case "version", "--version", "-v":
		fmt.Println(proxy.Version)
		return nil
	default:
		return fmt.Errorf("unknown command %q (expected start or version)", args[0])
	}
}

// startupPersistence is the storage surface startup needs to seed the server
// and to persist new-ledger blocks and stats.
type startupPersistence interface {
	server.StatsStore
	pipelinestore.DB
	LoadPipelineBlocks(ctx context.Context) ([]ledger.Block, error)
	LoadStats(ctx context.Context) (storage.Stats, error)
}

// loadStartupOptions loads the persisted pipeline ledger and stats and wires
// them into opts. It performs no network access of its own.
func loadStartupOptions(ctx context.Context, store startupPersistence, opts server.Options, logf func(format string, args ...any)) (server.Options, error) {
	pipelineBlocks, err := store.LoadPipelineBlocks(ctx)
	if err != nil {
		return opts, fmt.Errorf("load pipeline ledger: %w", err)
	}
	logf("[pipeline] loaded blocks=%d", len(pipelineBlocks))
	stats, err := store.LoadStats(ctx)
	if err != nil {
		return opts, fmt.Errorf("load stats: %w", err)
	}
	opts.Stats = stats
	opts.StatsStore = store
	opts.PipelineBlocks = pipelineBlocks
	opts.PipelineStore = store
	return opts, nil
}

func start(args []string) error {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	dsn := fs.String("dsn", "", "PostgreSQL DSN (required)")
	addr := fs.String("addr", "127.0.0.1:8787", "listen address (host:port)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	if *dsn == "" {
		return errors.New("--dsn is required")
	}
	listenHost, portText, err := net.SplitHostPort(*addr)
	if err != nil {
		return fmt.Errorf("invalid --addr %q: %w", *addr, err)
	}
	listenPort, err := strconv.Atoi(portText)
	if err != nil || listenPort < 1 || listenPort > 65535 {
		return fmt.Errorf("invalid --addr %q: port must be 1-65535", *addr)
	}
	path, err := config.Path("")
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The runtime keeps one global table of (hash sequence -> summary); the
	// ledger is content-addressed, so it is matched against every request.
	store, err := storage.Open(ctx, *dsn, storage.Options{})
	if err != nil {
		return fmt.Errorf("open storage: %w", err)
	}
	defer store.Close()
	if err := store.Migrate(ctx); err != nil {
		return fmt.Errorf("migrate storage: %w", err)
	}

	runtime, err := config.Resolve(path)
	if err != nil {
		return err
	}
	logs := server.NewLogBuffer(0)
	logf := func(format string, args ...any) {
		line := fmt.Sprintf(format, args...)
		fmt.Fprintln(os.Stderr, line)
		logs.Add(line)
	}
	// The console's settings file is the user's last word on the two knobs it
	// edits: it overrides the config file and the environment, and it lives in
	// the OS config root so a restart picks it up.
	settingsPath := config.SettingsPath()
	userSettings, err := config.LoadSettings(settingsPath)
	if err != nil {
		logf("[settings] %v", err)
	}
	retentionMS := runtime.AgentRetentionMS
	if userSettings.AgentRetentionMS > 0 {
		retentionMS = userSettings.AgentRetentionMS
	}
	opts, err := loadStartupOptions(ctx, store, server.Options{
		Logf:              logf,
		Logs:              logs,
		MessageTimestamps: &runtime.MessageTimestamps,
		AgentMode:         runtime.AgentMode,
		AgentRetention:    time.Duration(retentionMS) * time.Millisecond,
		SettingsPath:      settingsPath,
	}, logf)
	if err != nil {
		return err
	}
	messages, err := server.New(opts)
	if err != nil {
		return err
	}
	defer messages.Close()
	proxyServer := proxy.New(proxy.Options{
		Host:             listenHost,
		Port:             listenPort,
		Logf:             logf,
		Messages:         messages,
		Management:       messages,
		CompressionMatch: messages.Match,
	})
	return proxyServer.Run(ctx)
}
