package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"jeepay-go/internal/httpapi"
	"jeepay-go/internal/notify"
	"jeepay-go/internal/pay"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(logger); err != nil {
		logger.Error("gateway stopped", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	admin := os.Getenv("ADMIN_TOKEN")
	channel := os.Getenv("MOCK_CHANNEL_TOKEN")
	if len(admin) < 32 || len(channel) < 32 || admin == channel ||
		strings.ContainsAny(admin+channel, " \t\r\n") {
		return fmt.Errorf("ADMIN_TOKEN and MOCK_CHANNEL_TOKEN must be different, each at least 32 characters and without whitespace")
	}
	notifyURL := os.Getenv("NOTIFY_URL")
	if notifyURL != "" {
		if err := notify.ValidateTarget(notifyURL); err != nil {
			return err
		}
	}

	store, err := pay.Open(env("PAY_DATA_FILE", "data/payments.json"))
	if err != nil {
		return err
	}
	service := pay.NewService(store, notifyURL != "")
	server := &http.Server{
		Addr:              env("HTTP_ADDR", "127.0.0.1:9216"),
		Handler:           httpapi.New(service, admin, channel, logger),
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       8 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	serveErr := make(chan error, 1)
	go func() {
		logger.Info("gateway starting", "addr", server.Addr, "mock_channel", pay.MockWay)
		serveErr <- server.ListenAndServe()
	}()

	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		if notifyURL != "" {
			notify.New(service, notifyURL, logger).Run(ctx)
		}
	}()
	select {
	case err := <-serveErr:
		cancel()
		<-workerDone
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdown, done := context.WithTimeout(context.Background(), 8*time.Second)
		defer done()
		err := server.Shutdown(shutdown)
		<-workerDone
		return err
	}
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
