package pay

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func setup(t *testing.T, notify bool) (*Service, string, App) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "payments.json")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	service := NewService(store, notify)
	_, err = service.CreateMerchant("M1", "Merchant One")
	if err != nil {
		t.Fatal(err)
	}
	app, err := service.CreateApp("M1", "A1", "App One", notify)
	if err != nil {
		t.Fatal(err)
	}
	return service, path, app
}

func makeOrder(t *testing.T, service *Service, app App) (Order, ChannelPayment) {
	t.Helper()
	order, err := service.CreateOrder(app, CreateOrder{MerchantOrderNo: "O1", Subject: "Coffee", Amount: 1000})
	if err != nil {
		t.Fatal(err)
	}
	callback := ChannelPayment{OrderID: order.ID, ChannelOrderID: order.ChannelOrderID, Amount: order.Amount, Currency: order.Currency}
	return order, callback
}

func TestOrderAndRefundSurviveRestart(t *testing.T) {
	service, path, app := setup(t, true)
	order, callback := makeOrder(t, service, app)

	bad := callback
	bad.Amount++
	if _, err := service.ConfirmPayment(bad); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched callback took effect: %v", err)
	}
	for i := 0; i < 2; i++ {
		paid, err := service.ConfirmPayment(callback)
		if err != nil || paid.Status != Paid {
			t.Fatalf("payment = %+v, %v", paid, err)
		}
	}
	if _, err := service.QueryOrder("other-app", order.ID, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("tenant isolation failed: %v", err)
	}

	in := CreateRefund{OrderID: order.ID, MerchantRefundNo: "R1", Amount: order.Amount}
	refund, err := service.CreateRefund(app.ID, in)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		refunded, err := service.ConfirmRefund(ChannelRefund{RefundID: refund.ID, Amount: in.Amount, Succeeded: true})
		if err != nil || refunded.Status != RefundSucceeded {
			t.Fatalf("refund = %+v, %v", refunded, err)
		}
	}
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	service = NewService(store, true)
	after, err := service.QueryOrder(app.ID, "", order.MerchantOrderNo)
	if err != nil || after.Status != Refunded || after.RefundedAmount != order.Amount {
		t.Fatalf("reopened order = %+v, %v", after, err)
	}
	if got := len(service.DueDeliveries(10)); got != 2 {
		t.Fatalf("expected exactly one event per transition, got %d", got)
	}
	original, err := service.CreateRefund(app.ID, in)
	if err != nil || original.ID != refund.ID {
		t.Fatalf("idempotent refund = %+v, %v", original, err)
	}
}

func TestConcurrentOrderRetryAndRefundLimit(t *testing.T) {
	service, _, app := setup(t, false)
	in := CreateOrder{MerchantOrderNo: "O1", Subject: "Coffee", Amount: 1000}
	results := make(chan Order, 16)
	var retries sync.WaitGroup
	for i := 0; i < cap(results); i++ {
		retries.Add(1)
		go func() {
			defer retries.Done()
			order, err := service.CreateOrder(app, in)
			if err != nil {
				t.Error(err)
				return
			}
			results <- order
		}()
	}
	retries.Wait()
	close(results)
	order, callback := makeOrder(t, service, app)
	for retry := range results {
		if retry.ID != order.ID {
			t.Fatalf("retry created order %q, expected %q", retry.ID, order.ID)
		}
	}
	changed := in
	changed.Amount++
	if _, err := service.CreateOrder(app, changed); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed request = %v", err)
	}
	if _, err := service.ConfirmPayment(callback); err != nil {
		t.Fatal(err)
	}
	accepted := make(chan Refund, 2)
	for _, number := range []string{"R1", "R2"} {
		retries.Add(1)
		go func() {
			defer retries.Done()
			refund, err := service.CreateRefund(app.ID, CreateRefund{OrderID: order.ID, MerchantRefundNo: number, Amount: 600})
			if err == nil {
				accepted <- refund
			} else if !errors.Is(err, ErrConflict) {
				t.Error(err)
			}
		}()
	}
	retries.Wait()
	if len(accepted) != 1 {
		t.Fatalf("accepted %d concurrent refunds of 600 out of balance 1000", len(accepted))
	}
	rejected := <-accepted
	if _, err := service.ConfirmRefund(ChannelRefund{RefundID: rejected.ID, Amount: 600}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CreateRefund(app.ID, CreateRefund{OrderID: order.ID, MerchantRefundNo: "R3", Amount: 1000}); err != nil {
		t.Fatalf("failed refund should release reserved balance: %v", err)
	}
}

func TestCloseAndNotificationBackoff(t *testing.T) {
	service, _, app := setup(t, true)
	clock := time.Now()
	service.now = func() time.Time { return clock }
	order, callback := makeOrder(t, service, app)
	for i := 0; i < 2; i++ {
		closed, err := service.CloseOrder(app.ID, order.ID)
		if err != nil || closed.Status != Closed {
			t.Fatalf("closed = %+v, %v", closed, err)
		}
	}
	if _, err := service.ConfirmPayment(callback); !errors.Is(err, ErrState) {
		t.Fatalf("closed order callback = %v", err)
	}
	next, err := service.CreateOrder(app, CreateOrder{MerchantOrderNo: "O2", Subject: "Coffee", Amount: 1000})
	if err != nil {
		t.Fatal(err)
	}
	callback.OrderID, callback.ChannelOrderID = next.ID, next.ChannelOrderID
	if _, err := service.ConfirmPayment(callback); err != nil {
		t.Fatal(err)
	}
	for attempts := 0; attempts < 6; attempts++ {
		due := service.DueDeliveries(10)
		if len(due) != 1 || due[0].Attempts != attempts {
			t.Fatalf("due on attempt %d = %+v", attempts, due)
		}
		if err := service.RecordDelivery(due[0].Event.ID, false); err != nil {
			t.Fatal(err)
		}
		if current := service.DueDeliveries(10); len(current) != 0 {
			t.Fatalf("delivery retried immediately: %+v", current)
		}
		clock = clock.Add(time.Hour)
	}
	if len(service.DueDeliveries(10)) > 0 {
		t.Fatal("exhausted delivery became eligible")
	}
}
