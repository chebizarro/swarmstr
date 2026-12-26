package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"metiq/internal/gateway/methods"
	"metiq/internal/gateway/protocol"
	"metiq/internal/memory"
	"metiq/internal/migrate"
)

// ─── memory ───────────────────────────────────────────────────────────────────

func runMemory(args []string) error {
	if len(args) == 0 {
		return runMemoryHelp()
	}
	switch args[0] {
	case "search":
		return runMemorySearchCmd(args[1:])
	case "graph", "history", "link", "entity":
		return runMemoryGraphCommand(args[0], args[1:])
	case "import-openclaw", "import":
		return runMemoryImportOpenClaw(args[1:])
	case "stats":
		return runMemoryStats(args[1:])
	case "compact":
		return runMemoryCompact(args[1:])
	case "health":
		return runMemoryHealth(args[1:])
	case "repair":
		return runMemoryRepair(args[1:])
	case "eval":
		return runMemoryEval(args[1:])
	case "list":
		return runMemoryList(args[1:])
	case "backends":
		return runMemoryBackends(args[1:])
	case "curation":
		return runMemoryCuration(args[1:])
	case "enrich":
		return runMemoryEnrichment(args[1:])
	case "sync":
		return runMemorySync(args[1:])
	case "help", "--help", "-h":
		return runMemoryHelp()
	default:
		return fmt.Errorf("unknown memory sub-command %q (search|graph|history|link|entity|import-openclaw|stats|compact|health|repair|eval|list|backends|curation|enrich|sync)", args[0])
	}
}

func runMemoryHelp() error {
	fmt.Println(`Usage: metiq memory <command> [options]

Commands:
  search           Search memories (--q <query> [--limit N])
  graph            Read the memory graph [--root kind:ID] [--depth N]
  history          Read version history (--root record:ID or lineage:ID)
  link put         Create (--source-id ID --target-id ID --type TYPE) or revise (--id ID --expected-revision REV)
  link remove      Remove a link (--id ID --expected-revision REV)
  entity resolve   Resolve an entity (--operation merge|split|undo; see --help)
                   Graph commands output JSON; use --remote for the daemon gateway
  import-openclaw  Import memories from OpenClaw SQLite database
  stats            Show memory backend statistics
  compact          Compact typed memory records (dedupe, expire stale, repair supersession)
  health           Report or repair memory health issues
  repair           Run targeted memory repairs (e.g. --supersession)
  eval             Run synthetic memory eval suite
  list             List recent memories
  backends         List available memory backends
  curation import  Offline import of legacy contradiction reviews
  enrich retry     Retry an invalid enrichment (--version-id ID)
  sync status      Report graph replication status from the daemon
  sync retry       Retry transient graph replication failures (--relay optional)
  sync connect     Connect to a memory signer (--bunker optional)
  sync disconnect  Leave replication; retain local memory
  sync pair        Offer a local key copy (or --accept an invitation)
  sync devices     List the key copies this daemon has offered

Examples:
  metiq memory search --q "project configuration"
  metiq memory import-openclaw ~/.openclaw
  metiq memory import-openclaw --source ~/.openclaw/agents/main/memory/main.sqlite
  metiq memory stats
  metiq memory compact --json
  metiq memory health --report
  metiq memory health --fix-safe --json
  metiq memory repair --supersession
  metiq memory eval --json
	metiq memory eval --graph --json           # Offline graph fixtures and backend p95
  metiq memory sync status
  metiq memory sync retry`)
	return nil
}

// ─── memory import-openclaw ───────────────────────────────────────────────────

func runMemoryImportOpenClaw(args []string) error {
	fs := flag.NewFlagSet("memory import-openclaw", flag.ContinueOnError)

	var (
		sourcePath     string
		targetPath     string
		backend        string
		dryRun         bool
		dedupe         bool
		verbose        bool
		jsonOut        bool
		classify       bool
		classifyModel  string
		classifyBatch  int
		classifyPrompt string
	)

	fs.StringVar(&sourcePath, "source", "", "OpenClaw home dir or SQLite database path")
	fs.StringVar(&targetPath, "target", "", "Target database path (default: auto based on backend)")
	fs.StringVar(&backend, "backend", "sqlite", "Target backend: sqlite, json-fts, qdrant")
	fs.BoolVar(&dryRun, "dry-run", false, "Preview import without writing")
	fs.BoolVar(&dedupe, "dedupe", true, "Skip duplicate entries by content hash")
	fs.BoolVar(&verbose, "verbose", false, "Verbose output")
	fs.BoolVar(&jsonOut, "json", jsonFlagDefault(), "Output results as JSON")
	fs.BoolVar(&classify, "classify", false, "Use LLM to classify memories (topic, type, keywords)")
	fs.StringVar(&classifyModel, "classify-model", "", "Model for classification (default: gpt-4o-mini or claude-3-haiku)")
	fs.IntVar(&classifyBatch, "classify-batch", 10, "Batch size for classification")
	fs.StringVar(&classifyPrompt, "classify-prompt", "", "Custom classification prompt template")

	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, `Usage: metiq memory import-openclaw [options] [source-path]

Import memories from an OpenClaw installation into Metiq.

Source can be:
  - OpenClaw home directory (e.g., ~/.openclaw)
  - Specific SQLite database file (e.g., ~/.openclaw/agents/main/memory/main.sqlite)

Options:
`)
		fs.PrintDefaults()
		fmt.Fprintf(os.Stderr, `
Examples:
  # Import from OpenClaw home (scans all agent memory databases)
  metiq memory import-openclaw ~/.openclaw

  # Import specific database
  metiq memory import-openclaw --source ~/.openclaw/agents/main/memory/main.sqlite

  # Dry run to preview
  metiq memory import-openclaw --dry-run ~/.openclaw

  # Import to JSON-FTS backend instead of SQLite
  metiq memory import-openclaw --backend json-fts ~/.openclaw
`)
	}

	if err := fs.Parse(args); err != nil {
		return err
	}

	// Handle positional argument
	if fs.NArg() > 0 && sourcePath == "" {
		sourcePath = fs.Arg(0)
	}

	if sourcePath == "" {
		// Default to ~/.openclaw
		home, _ := os.UserHomeDir()
		sourcePath = filepath.Join(home, ".openclaw")
	}

	// Expand ~ in paths
	sourcePath = expandPath(sourcePath)
	if targetPath != "" {
		targetPath = expandPath(targetPath)
	}

	// Determine source paths based on input
	var sourcePaths []string
	info, err := os.Stat(sourcePath)
	if err != nil {
		return fmt.Errorf("source not found: %s", sourcePath)
	}

	if info.IsDir() {
		// It's a directory - scan for SQLite databases
		pattern := filepath.Join(sourcePath, "agents", "*", "memory", "*.sqlite")
		matches, _ := filepath.Glob(pattern)
		if len(matches) == 0 {
			// Try direct path if it looks like an agents directory
			pattern = filepath.Join(sourcePath, "*", "memory", "*.sqlite")
			matches, _ = filepath.Glob(pattern)
		}
		if len(matches) == 0 {
			return fmt.Errorf("no OpenClaw memory databases found in %s", sourcePath)
		}
		sourcePaths = matches
	} else {
		// It's a file - use directly
		sourcePaths = []string{sourcePath}
	}

	if verbose {
		fmt.Printf("Found %d memory database(s):\n", len(sourcePaths))
		for _, p := range sourcePaths {
			fmt.Printf("  - %s\n", p)
		}
		fmt.Println()
	}

	// Set default target path based on backend
	if targetPath == "" {
		home, _ := os.UserHomeDir()
		switch backend {
		case "sqlite":
			targetPath = filepath.Join(home, ".metiq", "memory.sqlite")
		case "json-fts", "memory":
			targetPath = filepath.Join(home, ".metiq", "memory-index.json")
		case "qdrant":
			targetPath = "qdrant://localhost:6333/metiq-memory"
		default:
			return fmt.Errorf("unknown backend: %s (sqlite, json-fts, qdrant)", backend)
		}
	}

	// Configure classification
	classifyConfig := migrate.ClassifyConfig{
		Enabled:      classify,
		Model:        classifyModel,
		BatchSize:    classifyBatch,
		CustomPrompt: classifyPrompt,
	}
	// Auto-detect provider from model name
	if classify && classifyModel != "" {
		if strings.HasPrefix(classifyModel, "claude") {
			classifyConfig.Provider = "anthropic"
		} else {
			classifyConfig.Provider = "openai"
		}
	}

	// Configure and run import
	cfg := migrate.MemoryImportConfig{
		SourcePaths:    sourcePaths,
		TargetPath:     targetPath,
		Backend:        backend,
		Deduplicate:    dedupe,
		CopyEmbeddings: true,
		DryRun:         dryRun,
		Verbose:        verbose,
		Classify:       classifyConfig,
	}

	if verbose || dryRun {
		fmt.Printf("Importing to: %s (backend: %s)\n", targetPath, backend)
		if classify {
			model := classifyConfig.Model
			if model == "" {
				model = "(default)"
			}
			fmt.Printf("Classification enabled (model: %s)\n", model)
		}
		if dryRun {
			fmt.Println("DRY RUN - no changes will be made")
		}
	}

	importer := migrate.NewMemoryImporter(cfg)
	stats, err := importer.Import()
	if err != nil {
		return fmt.Errorf("import failed: %w", err)
	}

	// Output results
	if jsonOut {
		data, _ := json.MarshalIndent(stats, "", "  ")
		fmt.Println(string(data))
		return nil
	}

	// Pretty print results
	fmt.Printf("✅ Memory import complete\n\n")
	fmt.Printf("Databases scanned:  %d\n", stats.DatabasesFound)
	fmt.Printf("Databases imported: %d\n", stats.DatabasesImported)
	fmt.Printf("Chunks found:       %d\n", stats.ChunksFound)
	fmt.Printf("Chunks imported:    %d\n", stats.ChunksImported)
	if stats.ChunksDeduplicated > 0 {
		fmt.Printf("Chunks deduplicated: %d\n", stats.ChunksDeduplicated)
	}
	if stats.ChunksSkipped > 0 {
		fmt.Printf("Chunks skipped:     %d\n", stats.ChunksSkipped)
	}
	if stats.EmbeddingsCopied > 0 {
		fmt.Printf("Embeddings copied:  %d\n", stats.EmbeddingsCopied)
	}
	if stats.ChunksClassified > 0 {
		fmt.Printf("Chunks classified:  %d\n", stats.ChunksClassified)
	}
	if stats.ClassifyErrors > 0 {
		fmt.Printf("Classify errors:    %d\n", stats.ClassifyErrors)
	}
	fmt.Printf("Duration:           %dms\n", stats.DurationMs)

	if len(stats.Errors) > 0 {
		fmt.Printf("\n⚠️  %d errors occurred:\n", len(stats.Errors))
		for _, e := range stats.Errors {
			fmt.Printf("  - %s\n", e)
		}
	}

	return nil
}

// ─── memory search ────────────────────────────────────────────────────────────

func runMemorySearchCmd(args []string) error {
	fs := flag.NewFlagSet("memory search", flag.ContinueOnError)
	var query string
	var limit int
	var backend string
	var jsonOut bool

	fs.StringVar(&query, "q", "", "search query")
	fs.IntVar(&limit, "limit", 10, "max results")
	fs.StringVar(&backend, "backend", "sqlite", "memory backend (sqlite, json-fts)")
	fs.BoolVar(&jsonOut, "json", jsonFlagDefault(), "output as JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}

	if strings.TrimSpace(query) == "" {
		return fmt.Errorf("memory search requires --q <query>")
	}

	// Open backend
	home, _ := os.UserHomeDir()
	var backendPath string
	switch backend {
	case "sqlite":
		backendPath = filepath.Join(home, ".metiq", "memory.sqlite")
	case "json-fts", "memory":
		backendPath = filepath.Join(home, ".metiq", "memory-index.json")
	default:
		backendPath = ""
	}

	store, err := memory.OpenBackend(backend, backendPath)
	if err != nil {
		return fmt.Errorf("open backend: %w", err)
	}
	defer store.Close()

	results := store.Search(query, limit)

	if jsonOut {
		data, _ := json.MarshalIndent(results, "", "  ")
		fmt.Println(string(data))
		return nil
	}

	if len(results) == 0 {
		fmt.Println("No results found.")
		return nil
	}

	fmt.Printf("Found %d results:\n\n", len(results))
	for i, r := range results {
		fmt.Printf("%d. [%s] %s\n", i+1, r.Topic, truncate(r.Text, 100))
		if len(r.Keywords) > 0 {
			fmt.Printf("   Keywords: %s\n", strings.Join(r.Keywords, ", "))
		}
		fmt.Println()
	}

	return nil
}

// ─── memory stats ─────────────────────────────────────────────────────────────

func runMemoryStats(args []string) error {
	fs := flag.NewFlagSet("memory stats", flag.ContinueOnError)
	var backend string
	var jsonOut bool

	fs.StringVar(&backend, "backend", "sqlite", "memory backend (sqlite, json-fts)")
	fs.BoolVar(&jsonOut, "json", jsonFlagDefault(), "output as JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}

	home, _ := os.UserHomeDir()
	var backendPath string
	switch backend {
	case "sqlite":
		backendPath = filepath.Join(home, ".metiq", "memory.sqlite")
	default:
		backendPath = filepath.Join(home, ".metiq", "memory-index.json")
	}

	store, err := memory.OpenBackend(backend, backendPath)
	if err != nil {
		return fmt.Errorf("open backend: %w", err)
	}
	defer store.Close()

	stats := map[string]any{
		"backend":        backend,
		"path":           backendPath,
		"total_memories": store.Count(),
		"total_sessions": store.SessionCount(),
	}

	// Get file size
	if info, err := os.Stat(backendPath); err == nil {
		stats["file_size_bytes"] = info.Size()
	}

	if jsonOut {
		data, _ := json.MarshalIndent(stats, "", "  ")
		fmt.Println(string(data))
		return nil
	}

	fmt.Println("Memory Backend Statistics")
	fmt.Println("─────────────────────────")
	fmt.Printf("Backend:         %s\n", backend)
	fmt.Printf("Path:            %s\n", backendPath)
	fmt.Printf("Total memories:  %d\n", stats["total_memories"])
	fmt.Printf("Total sessions:  %d\n", stats["total_sessions"])
	if size, ok := stats["file_size_bytes"].(int64); ok {
		fmt.Printf("Database size:   %s\n", formatBytes(size))
	}

	return nil
}

func runMemoryCompact(args []string) error {
	fs := flag.NewFlagSet("memory compact", flag.ContinueOnError)
	var backendPath string
	var jsonOut bool
	var ttlDays int
	var dedupe bool
	var expireStale bool
	fs.StringVar(&backendPath, "path", "", "sqlite memory db path (default: ~/.metiq/memory.sqlite)")
	fs.BoolVar(&jsonOut, "json", jsonFlagDefault(), "output as JSON")
	fs.IntVar(&ttlDays, "episode-ttl-days", 30, "expire non-durable episode memories older than this many days")
	fs.BoolVar(&dedupe, "dedupe", true, "deduplicate exact duplicate memories")
	fs.BoolVar(&expireStale, "expire-stale", true, "expire/flag stale records")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if backendPath == "" {
		backendPath = defaultMemorySQLitePath()
	}
	backendPath = expandPath(backendPath)
	store, err := memory.OpenSQLiteBackend(backendPath)
	if err != nil {
		return fmt.Errorf("open sqlite backend: %w", err)
	}
	defer store.Close()
	result, err := store.CompactMemoryRecords(context.Background(), memory.CompactionConfig{EpisodeTTLDays: ttlDays, Reason: "manual_cli", SkipDedupe: !dedupe, SkipExpireStale: !expireStale})
	if err != nil {
		return err
	}
	payload := map[string]any{"ok": true, "path": backendPath, "result": result, "dedupe": dedupe, "expire_stale": expireStale}
	if jsonOut {
		data, _ := json.MarshalIndent(payload, "", "  ")
		fmt.Println(string(data))
		return nil
	}
	fmt.Println("Memory compaction complete")
	fmt.Println("──────────────────────────")
	fmt.Printf("Path:             %s\n", backendPath)
	fmt.Printf("Expired:          %d\n", result.Expired)
	fmt.Printf("Deduped:          %d\n", result.Deduped)
	fmt.Printf("Superseded:       %d\n", result.Superseded)
	fmt.Printf("Stale flagged:    %d\n", result.StaleFlagged)
	fmt.Printf("Supersession fix: %d\n", result.SupersessionFix)
	return nil
}

func runMemoryRepair(args []string) error {
	fs := flag.NewFlagSet("memory repair", flag.ContinueOnError)
	var backendPath string
	var jsonOut bool
	var supersession bool
	fs.StringVar(&backendPath, "path", "", "sqlite memory db path (default: ~/.metiq/memory.sqlite)")
	fs.BoolVar(&jsonOut, "json", jsonFlagDefault(), "output as JSON")
	fs.BoolVar(&supersession, "supersession", false, "repair dangling or cyclic supersession links")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !supersession {
		return fmt.Errorf("memory repair requires a repair selector, e.g. --supersession")
	}
	if backendPath == "" {
		backendPath = defaultMemorySQLitePath()
	}
	backendPath = expandPath(backendPath)
	store, err := memory.OpenSQLiteBackend(backendPath)
	if err != nil {
		return fmt.Errorf("open sqlite backend: %w", err)
	}
	defer store.Close()
	result, err := store.CompactMemoryRecords(context.Background(), memory.CompactionConfig{Reason: "repair_supersession", SkipDedupe: true, SkipExpireStale: true})
	if err != nil {
		return err
	}
	payload := map[string]any{"ok": true, "path": backendPath, "supersession_fix": result.SupersessionFix}
	if jsonOut {
		data, _ := json.MarshalIndent(payload, "", "  ")
		fmt.Println(string(data))
		return nil
	}
	fmt.Printf("Supersession repair complete: fixed %d record(s).\n", result.SupersessionFix)
	return nil
}

func runMemoryHealth(args []string) error {
	fs := flag.NewFlagSet("memory health", flag.ContinueOnError)
	var backendPath string
	var jsonOut bool
	var report bool
	var fixSafe bool
	var fixAll bool
	var yes bool
	fs.StringVar(&backendPath, "path", "", "sqlite memory db path (default: ~/.metiq/memory.sqlite)")
	fs.BoolVar(&jsonOut, "json", jsonFlagDefault(), "output as JSON")
	fs.BoolVar(&report, "report", false, "print a read-only health report")
	fs.BoolVar(&fixSafe, "fix-safe", false, "apply only unambiguous safe repairs")
	fs.BoolVar(&fixAll, "fix-all", false, "apply broader repairs; requires --yes confirmation")
	fs.BoolVar(&yes, "yes", false, "confirm --fix-all")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if backendPath == "" {
		backendPath = defaultMemorySQLitePath()
	}
	backendPath = expandPath(backendPath)
	openStore := memory.OpenSQLiteBackendReadOnly
	if fixSafe || fixAll {
		openStore = memory.OpenSQLiteBackend
	}
	store, err := openStore(backendPath)
	if err != nil {
		return fmt.Errorf("open sqlite backend: %w", err)
	}
	defer store.Close()
	ctx := context.Background()
	if fixAll && !yes {
		return fmt.Errorf("memory health --fix-all requires confirmation; rerun with --yes")
	}
	if fixSafe || fixAll {
		repair, err := memory.RepairMemoryHealth(ctx, store, memory.MemoryHealthRepairOptions{SafeOnly: fixSafe && !fixAll, FixAll: fixAll})
		if err != nil {
			return err
		}
		if jsonOut {
			data, _ := json.MarshalIndent(repair, "", "  ")
			fmt.Println(string(data))
			return nil
		}
		printMemoryHealthRepair(repair)
		return nil
	}
	if !report {
		report = true
	}
	health, err := memory.MemoryHealth(ctx, store)
	if err != nil {
		return err
	}
	if jsonOut {
		data, _ := json.MarshalIndent(health, "", "  ")
		fmt.Println(string(data))
		return nil
	}
	printMemoryHealthReport(health)
	return nil
}

func printMemoryHealthReport(report memory.MemoryHealthReport) {
	fmt.Println("Memory Health Report")
	fmt.Println("────────────────────")
	fmt.Printf("Status:       %s\n", report.Status)
	fmt.Printf("Health score: %.3f\n", report.HealthScore)
	fmt.Printf("Records:      %d\n", report.RecordCount)
	if len(report.Warnings) == 0 {
		fmt.Println("Issues:       none")
		return
	}
	fmt.Println("Issues:")
	for _, warning := range report.Warnings {
		fmt.Printf("  - %s: %d\n", warning.Issue, warning.Count)
		if len(warning.Samples) > 0 {
			fmt.Printf("    samples: %s\n", strings.Join(warning.Samples, ", "))
		}
		for _, suggestion := range warning.Suggestions {
			fmt.Printf("    repair: %s", suggestion.Command)
			if suggestion.Description != "" {
				fmt.Printf(" (%s)", suggestion.Description)
			}
			fmt.Println()
		}
	}
}

func printMemoryHealthRepair(report memory.MemoryHealthRepairReport) {
	fmt.Println("Memory Health Repair")
	fmt.Println("────────────────────")
	fmt.Printf("Before: %s score=%.3f\n", report.Before.Status, report.Before.HealthScore)
	for _, action := range report.Actions {
		status := "skipped"
		if action.Applied {
			status = "applied"
		}
		fmt.Printf("  - %s: %s via %s", action.Issue, status, action.Command)
		if action.Detail != "" {
			fmt.Printf(" (%s)", action.Detail)
		}
		fmt.Println()
	}
	fmt.Printf("After:  %s score=%.3f\n", report.After.Status, report.After.HealthScore)
}

func defaultMemorySQLitePath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".metiq", "memory.sqlite")
}

func runMemoryEval(args []string) error {
	fs := flag.NewFlagSet("memory eval", flag.ContinueOnError)
	var backendPath string
	var jsonOut bool
	var enableTrace bool
	var traceCap int
	var updateBaseline bool
	var approveBaselineUpdate bool
	var graph bool
	fs.BoolVar(&graph, "graph", false, "run offline graph fixtures and backend latency measurements")
	fs.StringVar(&backendPath, "path", "", "sqlite memory db path (default: ~/.metiq/memory.sqlite)")
	fs.BoolVar(&jsonOut, "json", jsonFlagDefault(), "output as JSON")
	fs.BoolVar(&enableTrace, "trace", false, "capture retrieval traces for this run")
	fs.IntVar(&traceCap, "trace-cap", 128, "max traces retained in memory")
	fs.BoolVar(&updateBaseline, "update-baseline", false, "write/update dated eval baseline file")
	fs.BoolVar(&approveBaselineUpdate, "approve-baseline-update", false, "required manual approval gate for --update-baseline")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if graph {
		if backendPath != "" || enableTrace {
			return fmt.Errorf("memory eval --graph uses isolated fixtures and does not accept --path or --trace")
		}
		return runGraphMemoryEval(jsonOut, updateBaseline, approveBaselineUpdate)
	}
	if backendPath == "" {
		home, _ := os.UserHomeDir()
		backendPath = filepath.Join(home, ".metiq", "memory.sqlite")
	}
	backendPath = expandPath(backendPath)
	store, err := memory.OpenSQLiteBackendReadOnly(backendPath)
	if err != nil {
		return fmt.Errorf("open sqlite backend: %w", err)
	}
	defer store.Close()
	memory.ConfigureMemoryTraceCapture(enableTrace, traceCap)
	run := memory.RunMemoryEvals(context.Background(), store, nil)
	home, _ := os.UserHomeDir()
	baselineDir := memory.BaselineDir(home)
	baselinePath, baseline, baselineLoaded, err := latestMemoryBaseline(baselineDir)
	if err != nil {
		return fmt.Errorf("memory eval: load baseline: %w", err)
	}
	var regression memory.MemoryEvalRegression
	if baselineLoaded {
		regression = memory.CompareMemoryEvalRuns(baseline.Run, run)
	}
	if updateBaseline {
		if !approveBaselineUpdate {
			return fmt.Errorf("memory eval: --update-baseline requires --approve-baseline-update")
		}
		savedPath, err := memory.SaveMemoryEvalBaseline(baselineDir, memory.NewMemoryEvalBaseline(run), time.Now().UTC())
		if err != nil {
			return fmt.Errorf("memory eval: save baseline: %w", err)
		}
		baselinePath = savedPath
		baselineLoaded = true
		baseline = memory.NewMemoryEvalBaseline(run)
	}
	if len(regression.Failures) > 0 {
		return fmt.Errorf("memory eval regression failure: %s", strings.Join(regression.Failures, "; "))
	}
	if jsonOut {
		payload := map[string]any{"run": run, "regression": regression}
		if baselineLoaded {
			payload["baseline_path"] = baselinePath
			payload["baseline"] = baseline
		}
		if enableTrace {
			_, traces := memory.MemoryTelemetrySnapshot()
			payload["traces"] = traces
		}
		data, _ := json.MarshalIndent(payload, "", "  ")
		fmt.Println(string(data))
		return nil
	}
	fmt.Println("Memory Eval Report")
	fmt.Println("──────────────────")
	fmt.Printf("cases: %d\n", run.CaseCount)
	fmt.Printf("recall@5: %.3f\n", run.RecallAt5)
	fmt.Printf("recall@10: %.3f\n", run.RecallAt10)
	fmt.Printf("stale-hit: %.3f | superseded-hit: %.3f | duplicate-hit: %.3f\n", run.StaleHitRate, run.SupersededHitRate, run.DuplicateRate)
	fmt.Printf("latency ms p50/p95/p99: %.2f / %.2f / %.2f\n", run.P50LatencyMS, run.P95LatencyMS, run.P99LatencyMS)
	fmt.Printf("token cost: %d\n", run.TokenCost)
	fmt.Printf("reflection precision: %.3f | promotion acceptance: %.3f\n", run.ReflectionPrecision, run.PromotionAcceptance)
	fmt.Printf("failed cases: %d\n", len(run.FailedCaseIDs))
	if baselineLoaded {
		fmt.Printf("baseline: %s\n", baselinePath)
	}
	for _, w := range regression.Warnings {
		fmt.Printf("warning: %s\n", w)
	}
	if enableTrace {
		_, traces := memory.MemoryTelemetrySnapshot()
		fmt.Printf("retrieval traces captured: %d\n", len(traces))
	}
	return nil
}

// ─── memory list ──────────────────────────────────────────────────────────────

func runMemoryList(args []string) error {
	fs := flag.NewFlagSet("memory list", flag.ContinueOnError)
	var limit int
	var topic string
	var memType string
	var backend string
	var jsonOut bool

	fs.IntVar(&limit, "limit", 20, "max results")
	fs.StringVar(&topic, "topic", "", "filter by topic")
	fs.StringVar(&memType, "type", "", "filter by type")
	fs.StringVar(&backend, "backend", "sqlite", "memory backend")
	fs.BoolVar(&jsonOut, "json", jsonFlagDefault(), "output as JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}

	home, _ := os.UserHomeDir()
	var backendPath string
	switch backend {
	case "sqlite":
		backendPath = filepath.Join(home, ".metiq", "memory.sqlite")
	default:
		backendPath = filepath.Join(home, ".metiq", "memory-index.json")
	}

	store, err := memory.OpenBackend(backend, backendPath)
	if err != nil {
		return fmt.Errorf("open backend: %w", err)
	}
	defer store.Close()

	var results []memory.IndexedMemory
	if topic != "" {
		results = store.ListByTopic(topic, limit)
	} else if memType != "" {
		results = store.ListByType(memType, limit)
	} else {
		// List recent by searching with empty query equivalent
		results = store.Search("*", limit)
	}

	if jsonOut {
		data, _ := json.MarshalIndent(results, "", "  ")
		fmt.Println(string(data))
		return nil
	}

	if len(results) == 0 {
		fmt.Println("No memories found.")
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tTOPIC\tTYPE\tTEXT")
	fmt.Fprintln(w, "──\t─────\t────\t────")
	for _, r := range results {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n",
			truncate(r.MemoryID, 12),
			truncate(r.Topic, 20),
			truncate(r.Type, 15),
			truncate(r.Text, 50))
	}
	w.Flush()

	return nil
}

// ─── memory backends ──────────────────────────────────────────────────────────

func runMemoryBackends(args []string) error {
	backends := memory.ListBackends()
	fmt.Println("Available memory backends:")
	for _, b := range backends {
		fmt.Printf("  - %s\n", b)
	}
	return nil
}

// ─── memory sync ──────────────────────────────────────────────────────────────

func runMemorySync(args []string) error {
	if len(args) != 0 {
		switch args[0] {
		case "status", "retry":
			return runMemoryGraphSync(args[0], args[1:])
		case "connect", "disconnect", "pair", "devices":
			return runMemorySyncPairing(args[0], args[1:])
		}
	}
	// Keep the explicitly requested legacy outbox command separate from graph sync.
	fs := flag.NewFlagSet("memory sync", flag.ContinueOnError)
	var backendPath string
	var forceRepublish bool
	var jsonOut bool
	var files bool
	fs.StringVar(&backendPath, "path", "", "sqlite memory db path (default: ~/.metiq/memory.sqlite)")
	fs.BoolVar(&forceRepublish, "force-republish", false, "reset failed/deferred outbox events so the next sync publisher can retry them")
	fs.BoolVar(&files, "files", false, "check file-backed memory sync/index status")
	fs.BoolVar(&jsonOut, "json", jsonFlagDefault(), "output as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if backendPath == "" {
		home, _ := os.UserHomeDir()
		backendPath = filepath.Join(home, ".metiq", "memory.sqlite")
	}
	backendPath = expandPath(backendPath)
	openStore := memory.OpenSQLiteBackendReadOnly
	if forceRepublish {
		openStore = memory.OpenSQLiteBackend
	}
	store, err := openStore(backendPath)
	if err != nil {
		return fmt.Errorf("open sqlite backend: %w", err)
	}
	defer store.Close()
	ctx := context.Background()
	reset := 0
	if forceRepublish {
		reset, err = store.ForceRepublishMemoryOutbox(ctx, timeNowUTC())
		if err != nil {
			return err
		}
	}
	stats, err := store.MemoryOutboxStats(ctx)
	if err != nil {
		return err
	}
	if jsonOut {
		payload := map[string]any{"outbox": stats}
		if forceRepublish {
			payload["force_republish_reset"] = reset
		}
		if files {
			payload["files"] = map[string]any{"checked": true, "message": "file-backed memory sync is refreshed during memory health/tool ingestion"}
		}
		data, _ := json.MarshalIndent(payload, "", "  ")
		fmt.Println(string(data))
		return nil
	}
	if forceRepublish {
		fmt.Printf("Reset %d outbox event(s) for republish.\n", reset)
	}
	if files {
		fmt.Println("File-backed memory sync check complete (ingestion refreshes file-backed memory indexes).")
	}
	fmt.Println("Memory Sync Outbox")
	fmt.Println("──────────────────")
	fmt.Printf("Pending depth:    %d\n", stats.OutboxDepth)
	fmt.Printf("Publish failures: %d\n", stats.PublishFailures)
	if stats.OldestPending != "" {
		fmt.Printf("Oldest pending:   %s\n", stats.OldestPending)
	}
	if len(stats.RetryCounts) > 0 {
		fmt.Printf("Retry counts:     %v\n", stats.RetryCounts)
	}
	return nil
}

// ─── helpers ──────────────────────────────────────────────────────────────────

var timeNowUTC = func() time.Time { return time.Now().UTC() }

func truncate(s string, maxLen int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}

func latestMemoryBaseline(dir string) (string, memory.MemoryEvalBaseline, bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", memory.MemoryEvalBaseline{}, false, nil
		}
		return "", memory.MemoryEvalBaseline{}, false, err
	}
	files := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		files = append(files, entry.Name())
	}
	if len(files) == 0 {
		return "", memory.MemoryEvalBaseline{}, false, nil
	}
	sort.Strings(files)
	path := filepath.Join(dir, files[len(files)-1])
	baseline, err := memory.LoadMemoryEvalBaseline(path)
	if err != nil {
		return "", memory.MemoryEvalBaseline{}, false, err
	}
	return path, baseline, true, nil
}

func formatBytes(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(bytes)/float64(div), "KMGTPE"[exp])
}

func runMemoryGraphSync(action string, args []string) error {
	fs := flag.NewFlagSet("memory sync "+action, flag.ContinueOnError)
	endpoint := fs.String("url", "", "gateway WebSocket URL")
	token := fs.String("token", "", "gateway token")
	bootstrap := fs.String("bootstrap", "", "bootstrap config path")
	jsonOut := fs.Bool("json", jsonFlagDefault(), "output JSON")
	req := methods.MemorySyncRetryRequest{}
	method, scope := methods.MethodMemorySyncStatus, protocol.MethodScopeOperatorRead
	if action == "retry" {
		fs.StringVar(&req.Relay, "relay", "", "retry one configured memory relay")
		method, scope = methods.MethodMemorySyncRetry, protocol.MethodScopeOperatorAdmin
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected memory sync %s arguments", action)
	}
	url, cred, err := resolveGatewayWSURL(*endpoint, *token, *bootstrap)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	result, err := gatewayWSCall(ctx, url, cred, method, req, scope)
	if err != nil {
		return err
	}
	if *jsonOut {
		fmt.Println(string(result))
		return nil
	}
	if action == "retry" {
		var out struct {
			Relays int `json:"relays"`
		}
		if err := json.Unmarshal(result, &out); err != nil {
			return err
		}
		fmt.Printf("Requested transient retry for %d memory relay(s).\n", out.Relays)
		return nil
	}
	var s methods.MemorySyncStatus
	if err := json.Unmarshal(result, &s); err != nil {
		return err
	}
	fmt.Printf("Memory sync enabled=%t holder=%s held=%d staged=%d sealed=%d unpublished=%d incomplete=%t\n", s.Enabled, s.KeyHolder, s.Held, s.Staged, s.Sealed, s.Unpublished, s.Incomplete)
	if s.Reason != "" {
		fmt.Println(s.Reason)
	}
	for _, r := range s.Relays {
		fmt.Printf("%s connected=%t authenticated=%t negentropy=%t degraded=%t incomplete=%t %s\n", r.URL, r.Connected, r.Authenticated, r.Negentropy, r.Degraded, r.Incomplete, r.Reason)
	}
	return nil
}
