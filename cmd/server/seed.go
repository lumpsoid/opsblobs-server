package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/lumpsoid/obsidian-sync-server/internal/config"
	"github.com/lumpsoid/obsidian-sync-server/internal/domain"
	"github.com/lumpsoid/obsidian-sync-server/internal/store"
)

// runSeed creates (or reuses) a user account and mints one API token against
// the same store the server uses, printing the token plaintext to stdout. It is
// the scriptable bootstrap that integration tests use to obtain a Bearer token
// without driving the web UI. Re-running with the same user is idempotent: an
// existing account is authenticated (not recreated) and a fresh token minted.
//
// The database/blob locations come from the same SYNC_* environment as the
// server (config.Load), so a seed run and a server run share one data dir.
func runSeed(args []string) error {
	fs := flag.NewFlagSet("seed", flag.ContinueOnError)
	username := fs.String("user", "", "username to create or reuse (required)")
	password := fs.String("password", "", "account password (required)")
	tokenName := fs.String("token-name", "seed", "label for the minted API token")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *username == "" || *password == "" {
		return errors.New("seed requires -user and -password")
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

	ctx := context.Background()
	user, err := createOrFindUser(ctx, st, *username, *password)
	if err != nil {
		return err
	}

	token, err := st.CreateAPIToken(ctx, user.ID, domain.NewTokenName(*tokenName))
	if err != nil {
		return fmt.Errorf("create token: %w", err)
	}
	// The token is the only thing on stdout so callers can capture it directly.
	fmt.Fprintln(os.Stdout, token)
	return nil
}

func createOrFindUser(ctx context.Context, st *store.Store, username, password string) (*domain.User, error) {
	un, err := domain.NewUsername(username)
	if err != nil {
		return nil, fmt.Errorf("username: %w", err)
	}
	pw, err := domain.NewPassword(password)
	if err != nil {
		return nil, fmt.Errorf("password: %w", err)
	}
	user, err := st.CreateUser(ctx, un, pw)
	if err == nil {
		return user, nil
	}
	if !errors.Is(err, domain.ErrUserExists) {
		return nil, fmt.Errorf("create user: %w", err)
	}
	// Already registered — authenticate to recover the account for token minting.
	user, err = st.Authenticate(ctx, username, password)
	if err != nil {
		return nil, fmt.Errorf("user exists but password does not match: %w", err)
	}
	return user, nil
}
