// cog-vaultd is the broker for one user vault: a self-hosted Vaultwarden or a
// hosted Bitwarden account, declared as a "bitwarden" provider in some user's
// (or node's, or the constellation's) namespace. It runs as the vault's own
// OS user, holds the unlocked bw session in memory, and answers the kernel's
// bitwarden plugin over a Unix socket. It never returns a secret value; see
// internal/plugins/bitwarden.
//
//	cog-vaultd -config /home/vault-alice/.cog/vaultd/config.yaml
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/myrgic/cogos/internal/plugins/bitwarden/broker"
)

func main() {
	cfgPath := flag.String("config", "", "broker config file")
	flag.Parse()
	if *cfgPath == "" {
		fmt.Fprintln(os.Stderr, "usage: cog-vaultd -config <file>")
		os.Exit(2)
	}
	if err := run(*cfgPath); err != nil {
		fmt.Fprintln(os.Stderr, "cog-vaultd:", err)
		os.Exit(1)
	}
}

func run(path string) error {
	cfg, err := broker.LoadConfig(path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.AppDataDir, 0o700); err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stderr)
	audit := func(ev map[string]any) {
		ev["ts"] = time.Now().UTC().Format(time.RFC3339)
		ev["vault"] = cfg.Vault
		_ = enc.Encode(ev)
	}
	b := broker.New(cfg, broker.NewCLI(cfg), audit)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				b.Tick(ctx)
			}
		}
	}()

	errc := make(chan error, 2)
	go func() { errc <- b.ServeSocket(ctx, cfg.Socket, cfg.SocketMode) }()

	var srv *http.Server
	if cfg.UnlockAddr != "" {
		srv = &http.Server{Addr: cfg.UnlockAddr, Handler: b.UnlockHandler(), ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout: 30 * time.Second, WriteTimeout: 90 * time.Second, IdleTimeout: 60 * time.Second}
		go func() {
			var err error
			if cfg.TLSCert != "" {
				err = srv.ListenAndServeTLS(cfg.TLSCert, cfg.TLSKey)
			} else {
				err = srv.ListenAndServe() // loopback only; Validate enforces it
			}
			if !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}()
	}
	audit(map[string]any{"event": "start", "server_kind": cfg.ServerKind()})

	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	// Leave locked.
	lctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = b.Lock(lctx)
	if srv != nil {
		_ = srv.Shutdown(lctx)
	}
	audit(map[string]any{"event": "stop"})
	return err
}
