package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"jeepay-go/internal/pay"
	"jeepay-go/internal/sign"
)

type Worker struct {
	stats   deliveryStats
	service *pay.Service
	target  string
	client  *http.Client
	logger  *slog.Logger
}

func ValidateTarget(raw string) error {
	target, err := url.Parse(raw)
	if err != nil || target.Hostname() == "" || target.User != nil || target.Fragment != "" {
		return fmt.Errorf("NOTIFY_URL must be an absolute URL without credentials or fragment")
	}
	if target.Scheme == "https" {
		return nil
	}
	addr := net.ParseIP(target.Hostname())
	if target.Scheme == "http" && (target.Hostname() == "localhost" || (addr != nil && addr.IsLoopback())) {
		return nil
	}
	return fmt.Errorf("NOTIFY_URL requires HTTPS or loopback HTTP")
}

func New(service *pay.Service, target string, logger *slog.Logger) *Worker {
	return NewWithConnections(service, target, logger, 4)
}

// NewWithConnections limits physical connections to the notification target.
// Queueing for an HTTP/1 connection is included in the request timeout.
func NewWithConnections(service *pay.Service, target string, logger *slog.Logger, limit int) *Worker {
	if limit <= 0 {
		limit = 4
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.MaxIdleConnsPerHost = limit
	transport.MaxConnsPerHost = limit
	return &Worker{
		service: service, target: target, logger: logger,
		client: &http.Client{
			Timeout:       4 * time.Second,
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (worker *Worker) Run(ctx context.Context) {
	defer worker.client.CloseIdleConnections()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		worker.deliverDue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (worker *Worker) deliverDue(ctx context.Context) {
	service := worker.service.WithContext(ctx)
	deliveries, err := service.PendingDeliveries(32)
	if err != nil {
		if ctx.Err() == nil {
			worker.logger.Error("load pending notifications", "error", err)
		}
		return
	}
	for _, delivery := range deliveries {
		if ctx.Err() != nil {
			return
		}
		event := delivery.Event
		err := worker.deliver(ctx, event)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			worker.logger.Warn("merchant notification failed", "event_id", event.ID, "attempt", delivery.Attempts+1)
		}
		if err := service.RecordDelivery(event.ID, err == nil); err != nil {
			worker.logger.Error("record notification outcome failed", "event_id", event.ID, "error", err)
		}
	}
}

func (worker *Worker) deliver(ctx context.Context, event pay.Event) error {
	app, err := worker.service.WithContext(ctx).FindApp(event.AppID)
	if err != nil {
		return err
	}
	body, err := json.Marshal(event)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, worker.target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(sign.AppHeader, app.ID)
	request.Header.Set(sign.TimeHeader, timestamp)
	request.Header.Set(sign.EventHeader, event.ID)
	request.Header.Set(sign.SignatureHeader, sign.Webhook(app.Secret, app.ID, timestamp, event.ID, body))

	response, err := worker.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("notification returned HTTP %d", response.StatusCode)
	}
	return nil
}
