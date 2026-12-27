package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"metiq/internal/memory"
)

func runMemoryCuration(args []string) error {
	const usage = "metiq memory curation import --reviews DIR (--sqlite FILE | --json-authority FILE)"
	if len(args) == 0 || args[0] != "import" {
		return fmt.Errorf("usage: %s", usage)
	}
	fs := flag.NewFlagSet(usage, flag.ContinueOnError)
	reviews := fs.String("reviews", "", "legacy reviews directory")
	sqlite := fs.String("sqlite", "", "existing SQLite authority file")
	portable := fs.String("json-authority", "", "existing portable JSON authority file")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *reviews == "" || (*sqlite == "") == (*portable == "") || fs.NArg() != 0 {
		return fmt.Errorf("usage: %s", usage)
	}
	path := *sqlite
	if path == "" {
		path = *portable
	}
	if info, err := os.Stat(path); err != nil {
		return err
	} else if !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("expected an existing nonempty authority file")
	}
	ctx := context.Background()
	var store memory.GraphStore
	if *sqlite != "" {
		b, err := memory.OpenSQLiteBackend(path)
		if err != nil {
			return err
		}
		defer b.Close()
		store = b
	} else {
		g, err := memory.OpenJSONGraph(ctx, path, memory.JSONGraphLegacySources{})
		if err != nil {
			return err
		}
		defer g.Close()
		store = g
	}
	status, err := store.GraphStatus(ctx)
	if err != nil {
		return err
	}
	if !status.Ready {
		return fmt.Errorf("memory graph authority unavailable: %s", status.Reason)
	}
	added, skipped, err := memory.ImportCurationReviews(ctx, store, *reviews)
	fmt.Printf("curation reviews: %d proposals created, %d artifacts skipped\n", added, skipped)
	return err
}
