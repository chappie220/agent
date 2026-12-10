package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/local/new-agent/internal/api"
	"github.com/local/new-agent/internal/config"
	"github.com/local/new-agent/internal/runtime"
	"github.com/local/new-agent/internal/store"
	"github.com/local/new-agent/internal/telegram"
	"github.com/local/new-agent/internal/tools"
	webassets "github.com/local/new-agent/web"
)

func main() {
	cfg := config.Load()

	st, err := store.Open(cfg.DBPath, cfg.ArtifactsDir)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	defer st.Close()

	tr, err := tools.NewRunner(st, cfg.WorkspaceDir, cfg.MaxHeavyTools)
	if err != nil {
		log.Fatalf("init tool runner: %v", err)
	}

	rt := runtime.New(cfg, st, tr)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := rt.Start(ctx); err != nil {
		log.Fatalf("start runtime: %v", err)
	}
	defer rt.Stop()

	tgSvc := telegram.NewService(cfg, st, rt, telegram.Options{})
	tgStarted := false
	if tgSvc.Enabled() {
		if err := tgSvc.Start(ctx); err != nil {
			log.Printf("WARNING: telegram bot failed to start (%v) — continuing with Telegram disabled", err)
		} else {
			tgStarted = true
			defer tgSvc.Stop()
		}
	}

	distFS, err := webassets.DistFS()
	if err != nil {
		log.Fatalf("load embedded web assets: %v", err)
	}

	srv, err := api.NewServer(cfg, st, rt, distFS)
	if err != nil {
		log.Fatalf("init api server: %v", err)
	}

	httpServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	log.Printf("%s listening on http://%s (workspace=%s, db=%s)", cfg.AppName, cfg.ListenAddr, cfg.WorkspaceDir, cfg.DBPath)
	// Never log pairing codes, OTPs, or bearer tokens to normal startup logs.
	if strings.TrimSpace(cfg.PairingCode) != "" {
		log.Printf("web authentication enabled (pairing code configured via NEW_AGENT_PAIRING_CODE)")
	} else {
		codePath := filepath.Join(cfg.DataDir, "pairing.code")
		if err := os.MkdirAll(cfg.DataDir, 0o750); err == nil {
			_ = os.WriteFile(codePath, []byte(srv.PairingCode()+"\n"), 0o600)
			_ = os.Chmod(codePath, 0o600)
			log.Printf("web authentication enabled (auto-generated pairing code stored in %s with mode 0600)", codePath)
		} else {
			log.Printf("web authentication enabled (pairing code persisted in SQLite settings; not logged)")
		}
	}
	revStatus := rt.ToolReviewStatus()
	if revStatus.Bypass {
		log.Printf("WARNING: NEW_AGENT_TOOL_REVIEW_MODE=full_access enabled — exec_cmd and browser_interact bypass model review and approval prompts")
	} else if revStatus.Error != "" {
		log.Printf("WARNING: tool review mode invalid (%s) — exec_cmd and browser_interact will fail closed", revStatus.Error)
	} else {
		log.Printf("tool review mode=%s configured=%v model=%q endpoint=%s", revStatus.Mode, revStatus.Configured, revStatus.Model, revStatus.Endpoint)
	}
	if tgStarted {
		log.Printf("telegram long polling enabled (private chats only, allowed_chats=%d)", tgSvc.AllowedChatCount())
	} else if tgSvc.ConfigError() != "" {
		log.Printf("WARNING: telegram disabled due to invalid config (%s)", tgSvc.ConfigError())
	} else if !tgSvc.Enabled() {
		log.Printf("telegram disabled (set NEW_AGENT_TELEGRAM_BOT_TOKEN and NEW_AGENT_TELEGRAM_ALLOWED_CHAT_IDS to enable)")
	}

	errCh := make(chan error, 1)
	go func() {
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		log.Printf("shutting down %s...", cfg.AppName)
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutCtx)
	case err := <-errCh:
		if err != nil {
			log.Fatalf("http server error: %v", err)
		}
	}
}
