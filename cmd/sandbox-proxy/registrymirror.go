package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/registrymirror"
)

func registryMirror(ctx context.Context, log *slog.Logger) error {
	worker, err := registrymirror.New(ctx, os.Getenv("REGISTRY_HOST"), os.Getenv("REGISTRY_PORTAL_URL"), os.Getenv("REGISTRY_MIRROR_KEY"))
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: ":8080", Handler: worker, ReadTimeout: 5 * time.Second, WriteTimeout: 65 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 4096}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	log.Info("registry-mirror started")
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
