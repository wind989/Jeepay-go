package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"jeepay-go/internal/httpapi"
	"jeepay-go/internal/notify"
	"jeepay-go/internal/pay"
	"jeepay-go/internal/ratelimit"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := execute(os.Args[1:], logger); err != nil {
		logger.Error("gateway stopped", "error", err)
		os.Exit(1)
	}
}

func execute(args []string, logger *slog.Logger) error {
	if len(args) == 0 || len(args) == 1 && args[0] == "serve" {
		return run(logger)
	}
	switch args[0] {
	case "migrate":
		if len(args) > 2 || os.Getenv("MYSQL_DSN") == "" {
			return fmt.Errorf("migrate [snapshot.json] requires MYSQL_DSN")
		}
		store, err := pay.OpenMySQL(os.Getenv("MYSQL_DSN"))
		if err != nil {
			return err
		}
		defer store.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := store.Migrate(ctx); err != nil {
			return err
		}
		if len(args) == 2 {
			return store.ImportSnapshot(ctx, args[1])
		}
		return nil
	case "healthcheck":
		if len(args) != 1 {
			return fmt.Errorf("healthcheck takes no arguments")
		}
		client := &http.Client{Timeout: 2 * time.Second}
		response, err := client.Get(env("HEALTHCHECK_URL", "http://127.0.0.1:9216/readyz"))
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return fmt.Errorf("readiness probe returned HTTP %d", response.StatusCode)
		}
		return nil
	default:
		return fmt.Errorf("usage: ipay [serve|migrate [snapshot.json]|healthcheck]")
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

	var sqlStore *pay.MySQL
	var service *pay.Service
	if dsn := os.Getenv("MYSQL_DSN"); dsn != "" {
		var err error
		sqlStore, err = pay.OpenMySQL(dsn)
		if err != nil {
			return err
		}
		defer sqlStore.Close()
		service = pay.NewService(sqlStore, notifyURL != "")
	} else {
		store, err := pay.Open(env("PAY_DATA_FILE", "data/payments.json"))
		if err != nil {
			return err
		}
		service = pay.NewService(store, notifyURL != "")
	}
	mq := notify.RocketMQ{
		Endpoint: os.Getenv("ROCKETMQ_ENDPOINT"), Topic: env("ROCKETMQ_TOPIC", "ipay_notifications"),
		Group: env("ROCKETMQ_GROUP", "ipay_webhooks"), AccessKey: os.Getenv("ROCKETMQ_ACCESS_KEY"),
		SecretKey: os.Getenv("ROCKETMQ_SECRET_KEY"),
	}
	if mq.Endpoint != "" && sqlStore == nil {
		return fmt.Errorf("ROCKETMQ_ENDPOINT requires MYSQL_DSN for the durable outbox")
	}
	var limiter *ratelimit.Redis
	options := httpapi.Options{}
	if url := os.Getenv("REDIS_URL"); url != "" {
		limit, err := strconv.ParseInt(env("APP_REQUESTS_PER_MINUTE", "600"), 10, 64)
		if err != nil || limit <= 0 {
			return fmt.Errorf("APP_REQUESTS_PER_MINUTE must be a positive integer")
		}
		limiter, err = ratelimit.Open(url, limit)
		if err != nil {
			return err
		}
		defer limiter.Close()
		options.Limiter = limiter
	}
	options.Ready = func(ctx context.Context) error {
		if sqlStore != nil {
			if err := sqlStore.Ping(ctx); err != nil {
				return err
			}
		}
		if limiter != nil {
			return limiter.Ping(ctx)
		}
		return nil
	}
	connLimit, err := strconv.Atoi(env("NOTIFY_MAX_CONNECTIONS", "4"))
	if err != nil || connLimit < 1 || connLimit > 28 {
		return fmt.Errorf("NOTIFY_MAX_CONNECTIONS must be between 1 and 28")
	}
	worker := notify.NewWithConnections(service, notifyURL, logger, connLimit)
	if notifyURL != "" && mq.Endpoint != "" {
		options.Metrics = outboxMetrics(sqlStore, worker)
	}
	server := &http.Server{
		Addr:              env("HTTP_ADDR", "127.0.0.1:9216"),
		Handler:           httpapi.NewGateway(service, admin, channel, logger, options),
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
		if notifyURL == "" {
			return
		}
		if mq.Endpoint != "" {
			worker.RunRocketMQ(ctx, sqlStore, mq)
		} else {
			worker.Run(ctx)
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
