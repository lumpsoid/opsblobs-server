// Command server runs the Vault Sync HTTP server: the client↔server sync API
// (docs/server-api-spec.md) plus an account/token web UI. It stores only
// ciphertext and never decrypts or merges.
//
// Subcommands:
//
//	server              run the HTTP server (default)
//	server seed ...     create a user + API token and print the token (for
//	                    integration tests and initial bootstrap)
//	server promote ..   grant admin to an existing user (for the /admin panel)
//	server healthcheck  exit 0 if this host's own GET /healthz is 200, else
//	                    non-zero (for Docker/Compose HEALTHCHECK, since the
//	                    distroless runtime image has no shell/curl/wget)
//	server backup ..    write a consistent hot-backup snapshot of the database
//	                    to -out (VACUUM INTO); safe to run while the server
//	                    keeps serving requests
//	server export ..    write a single portable archive (database + all blobs)
//	                    to -out, for moving/migrating a whole instance
//	server import ..    extract an export archive from -in into this
//	                    instance's data dir (fresh instances only; -force to
//	                    overwrite an already-populated one)
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/lumpsoid/obsidian-sync-server/internal/app"
	"github.com/lumpsoid/obsidian-sync-server/internal/config"
)

// version is overridden via -ldflags at build time, e.g.
// -ldflags="-X main.version=$(git describe --tags --always --dirty)". A plain
// `go build`/`go run` with no ldflags leaves it as "dev".
var version = "dev"

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	// Subcommand dispatch. The default (no/unknown-as-flag args) runs the server.
	if len(os.Args) > 1 && os.Args[1] == "seed" {
		if err := runSeed(os.Args[2:]); err != nil {
			log.Error("seed", "err", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "promote" {
		if err := runPromote(os.Args[2:]); err != nil {
			log.Error("promote", "err", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		if err := runHealthcheck(); err != nil {
			log.Error("healthcheck", "err", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "backup" {
		if err := runBackup(os.Args[2:]); err != nil {
			log.Error("backup", "err", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "export" {
		if err := runExport(os.Args[2:]); err != nil {
			log.Error("export", "err", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "import" {
		if err := runImport(os.Args[2:]); err != nil {
			log.Error("import", "err", err)
			os.Exit(1)
		}
		return
	}

	if err := runServer(log); err != nil {
		log.Error("server", "err", err)
		os.Exit(1)
	}
}

func runServer(log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	handler, closer, err := app.New(cfg, log, version)
	if err != nil {
		return err
	}
	defer closer.Close()

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 15 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// Bind explicitly so the actual address is known even when cfg.Addr uses
	// port 0 (":0") — integration harnesses rely on the reported port.
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return err
	}

	// Graceful shutdown.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		log.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	log.Info("listening", "version", version, "addr", ln.Addr().String(), "data", cfg.DataDir, "registration", cfg.AllowRegistration)
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	log.Info("stopped")
	return nil
}
