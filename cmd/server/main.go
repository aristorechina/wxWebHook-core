// wxwebhook-core is maintained by Aristore.
// https://www.aristore.top/
package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/aristorechina/wxwebhook-core/internal/app"
	"github.com/aristorechina/wxwebhook-core/internal/config"
	"github.com/aristorechina/wxwebhook-core/internal/httpapi"
	"github.com/aristorechina/wxwebhook-core/internal/store"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	log.Printf("wxwebhook-core data dir %s", cfg.DataDir)
	log.Printf("wxwebhook-core database %s", cfg.DatabasePath)

	st, err := store.Open(cfg.DatabasePath)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	defer st.Close()

	created, seededToken, err := st.SeedAdminToken(cfg.AdminToken)
	if err != nil {
		log.Fatalf("seed admin token: %v", err)
	}
	if created && strings.TrimSpace(cfg.AdminToken) == "" {
		log.Printf("initial admin token generated: %s", seededToken)
		log.Printf("IMPORTANT: change this token immediately after first login.")
	} else if !created && strings.TrimSpace(cfg.AdminToken) == "" {
		log.Printf("admin token already initialized in database; no new initial token was generated.")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	application := app.New(cfg, st)
	if err := application.Start(ctx); err != nil {
		log.Fatalf("start app: %v", err)
	}
	defer application.Shutdown()

	server := &http.Server{
		Addr:    cfg.ServerAddr,
		Handler: httpapi.New(application),
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	listener, err := net.Listen("tcp", cfg.ServerAddr)
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			log.Fatalf("listen %s: address already in use; stop the existing process or set WXWEBHOOK_SERVER_ADDR, e.g. :18731", cfg.ServerAddr)
		}
		log.Fatalf("listen %s: %v", cfg.ServerAddr, err)
	}

	log.Printf("wxwebhook-core listening on %s", cfg.ServerAddr)
	if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
		log.Fatalf("serve: %v", err)
	}
}
