package main

import (
	"context"
	"errors"
	"flag"
	"fmt"

	"github.com/lumpsoid/obsidian-sync-server/internal/config"
	"github.com/lumpsoid/obsidian-sync-server/internal/store"
)

// runExport writes a single portable archive containing a consistent database
// snapshot plus every blob file to -out (store.Store.Export — spec P13). Unlike
// runBackup (database only, for same-box disaster recovery), this bundles
// everything needed to stand up a whole new instance from one file — see the
// README's "Export/import" section.
func runExport(args []string) error {
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	out := fs.String("out", "", "output path for the export archive (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return errors.New("export requires -out")
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.DBPath, cfg.BlobDir)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	if err := st.Export(context.Background(), *out, version); err != nil {
		return fmt.Errorf("export: %w", err)
	}
	fmt.Printf("export written to %s\n", *out)
	return nil
}
