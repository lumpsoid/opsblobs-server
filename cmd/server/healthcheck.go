package main

import (
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/lumpsoid/obsidian-sync-server/internal/config"
)

// runHealthcheck hits this host's own GET /healthz over loopback and exits
// non-zero on anything but 200. It exists so Docker/Compose HEALTHCHECK
// stanzas have something to exec: the runtime image is distroless (no shell,
// no curl/wget), so the healthcheck has to be a subcommand of the static
// binary itself rather than a shelled-out HTTP client.
func runHealthcheck() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	_, port, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		return fmt.Errorf("healthcheck: parse SYNC_ADDR %q: %w", cfg.Addr, err)
	}

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		return fmt.Errorf("healthcheck: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck: /healthz returned %d", resp.StatusCode)
	}
	return nil
}
