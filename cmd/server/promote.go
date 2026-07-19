package main

import (
	"context"
	"errors"
	"flag"
	"fmt"

	"github.com/lumpsoid/obsidian-sync-server/internal/config"
	"github.com/lumpsoid/obsidian-sync-server/internal/domain"
	"github.com/lumpsoid/obsidian-sync-server/internal/store"
)

// runPromote grants admin to an existing account so it can reach the /admin
// panel. Admin is never granted through the web UI — this scriptable subcommand
// is the only path. It opens the same store the server uses (config.Load), so a
// promote run and a server run share one data dir.
func runPromote(args []string) error {
	fs := flag.NewFlagSet("promote", flag.ContinueOnError)
	username := fs.String("user", "", "username of an existing account to make admin (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *username == "" {
		return errors.New("promote requires -user")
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

	if err := st.PromoteToAdmin(context.Background(), *username); err != nil {
		if errors.Is(err, domain.ErrNoUser) {
			return fmt.Errorf("no such user: %s", *username)
		}
		return fmt.Errorf("promote: %w", err)
	}
	fmt.Printf("%s is now an admin\n", *username)
	return nil
}
