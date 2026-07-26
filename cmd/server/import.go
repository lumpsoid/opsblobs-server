package main

import (
	"context"
	"errors"
	"flag"
	"fmt"

	"github.com/lumpsoid/obsidian-sync-server/internal/config"
	"github.com/lumpsoid/obsidian-sync-server/internal/store"
)

// runImport extracts an export archive (see runExport) into this instance's
// configured DataDir (store.Import — spec P13). It targets a fresh instance
// only: by default it refuses to touch an already-populated DataDir, and
// -force is required to override that. It does not merge data from two
// instances — see the README's "Export/import" section.
func runImport(args []string) error {
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	in := fs.String("in", "", "input path of the export archive (required)")
	force := fs.Bool("force", false, "overwrite an already-populated data directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *in == "" {
		return errors.New("import requires -in")
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	summary, err := store.Import(context.Background(), *in, cfg.DBPath, cfg.BlobDir, *force)
	if err != nil {
		return fmt.Errorf("import: %w", err)
	}

	fmt.Printf("imported archive exported at %s by server version %q (manifest blob_count=%d)\n",
		summary.Manifest.ExportedAt, summary.Manifest.ServerVersion, summary.Manifest.BlobCount)
	fmt.Printf("now present: %d vault(s), %d op(s), %d blob row(s), %d blob file(s)\n",
		summary.VaultCount, summary.OpCount, summary.BlobRowCount, summary.BlobCount)
	return nil
}
