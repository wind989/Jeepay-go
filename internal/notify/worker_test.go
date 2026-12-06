package notify

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"jeepay-go/internal/pay"
	"jeepay-go/internal/sign"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (send transportFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return send(r)
}

func TestSignedDeliveryRecorded(t *testing.T) {
	store, err := pay.Open(filepath.Join(t.TempDir(), "orders.json"))
	if err != nil {
		t.Fatal(err)
	}
	service := pay.NewService(store, true)
	if _, err := service.CreateMerchant("M1", "Merchant"); err != nil {
		t.Fatal(err)
	}
	app, err := service.CreateApp("M1", "A1", "Application", true)
	if err != nil {
		t.Fatal(err)
	}
	order, err := service.CreateOrder(app, pay.CreateOrder{MerchantOrderNo: "O1", Amount: 2000, Subject: "Coffee"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.ConfirmPayment(pay.ChannelPayment{
		OrderID: order.ID, ChannelOrderID: order.ChannelOrderID, Amount: order.Amount, Currency: order.Currency,
	}); err != nil {
		t.Fatal(err)
	}

	worker := New(service, "https://merchant.example/notify", slog.New(slog.NewTextHandler(io.Discard, nil)))
	received := 0
	worker.client.Transport = transportFunc(func(request *http.Request) (*http.Response, error) {
		received++
		defer request.Body.Close()
		raw, err := io.ReadAll(request.Body)
		if err != nil {
			t.Fatal(err)
		}
		var event pay.Event
		if err := json.Unmarshal(raw, &event); err != nil {
			t.Fatal(err)
		}
		stamp := request.Header.Get(sign.TimeHeader)
		if !sign.Fresh(stamp, time.Now()) || request.Header.Get(sign.AppHeader) != app.ID ||
			request.Header.Get(sign.EventHeader) != event.ID || !sign.Equal(
			sign.Webhook(app.Secret, app.ID, stamp, event.ID, raw), request.Header.Get(sign.SignatureHeader),
		) {
			t.Fatal("invalid webhook signature or metadata")
		}
		if event.Type != "PAYMENT_SUCCEEDED" || event.Order == nil || event.Order.ID != order.ID {
			t.Fatalf("unexpected event: %+v", event)
		}
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	})
	worker.deliverDue(context.Background())
	worker.deliverDue(context.Background())
	if received != 1 {
		t.Fatalf("got %d notifications, want 1", received)
	}
}
