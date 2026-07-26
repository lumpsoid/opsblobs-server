package main

import (
	"context"
	"errors"
	"flag"
	"fmt"

	"github.com/lumpsoid/obsidian-sync-server/internal/config"
	"github.com/lumpsoid/obsidian-sync-server/internal/store"
)

// runBackup writes a consistent hot-backup snapshot of the server's SQLite
// database to -out (store.Store.Backup, VACUUM INTO — spec P11). It opens the
// same store the server uses (config.Load), so a backup run and a server run
// share one data dir, and can be run while the server keeps serving requests.
//
// This only backs up the database. The blob directory (cfg.BlobDir) is
// immutable-once-written and content-addressed, so operators back it up
// separately with a plain file copy/rsync/tar — see the README's
// "Backup & restore" section.
func runBackup(args []string) error {
	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	out := fs.String("out", "", "output path for the database snapshot (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return errors.New("backup requires -out")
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

	if err := st.Backup(context.Background(), *out); err != nil {
		return fmt.Errorf("backup: %w", err)
	}
	fmt.Printf("backup written to %s\n", *out)
	return nil
}
