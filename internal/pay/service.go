package pay

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

const MockWay = "MOCK_PAY"

type Service struct {
	store         repository
	ctx           context.Context
	notifyEnabled bool
	now           func() time.Time
}

func NewService(store repository, notifyEnabled bool) *Service {
	return &Service{store: store, ctx: context.Background(), notifyEnabled: notifyEnabled, now: time.Now}
}

func (s *Service) WithContext(ctx context.Context) *Service {
	request := *s
	request.ctx = ctx
	return &request
}

func randomID(prefix string, size int) (string, error) {
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(data), nil
}

func (s *Service) CreateMerchant(id, name string) (Merchant, error) {
	if !ValidID(id) || !validName(name) {
		return Merchant{}, ErrInvalid
	}
	merchant := Merchant{ID: id, Name: name, CreatedAt: s.now().UTC()}
	err := s.store.mutate(s.ctx, func(tx records) error {
		return tx.insertMerchant(merchant)
	})
	return merchant, err
}

func (s *Service) CreateApp(merchantID, id, name string, notify bool) (App, error) {
	if !ValidID(merchantID) || !ValidID(id) || !validName(name) || (notify && !s.notifyEnabled) {
		return App{}, ErrInvalid
	}
	secret, err := randomID("", 32)
	if err != nil {
		return App{}, err
	}
	app := App{ID: id, MerchantID: merchantID, Name: name, Secret: secret, Notify: notify, CreatedAt: s.now().UTC()}
	err = s.store.mutate(s.ctx, func(tx records) error {
		if _, err := tx.merchant(merchantID); err != nil {
			return err
		}
		return tx.insertApp(app)
	})
	return app, err
}

func (s *Service) FindApp(id string) (App, error) {
	return readRecord(s, func(tx records) (App, error) { return tx.app(id) })
}

func (s *Service) FindMerchant(id string) (Merchant, error) {
	return readRecord(s, func(tx records) (Merchant, error) { return tx.merchant(id) })
}

func orderKey(appID, merchantNo string) string {
	return appID + "/" + merchantNo
}

func (s *Service) CreateOrder(app App, in CreateOrder) (Order, error) {
	if in.Currency == "" {
		in.Currency = "CNY"
	}
	if in.WayCode == "" {
		in.WayCode = MockWay
	}
	if !ValidID(in.MerchantOrderNo) || !validName(in.Subject) ||
		in.Currency != "CNY" || in.WayCode != MockWay {
		return Order{}, ErrInvalid
	}
	if err := ValidateAmount(in.Amount); err != nil {
		return Order{}, err
	}
	var result Order
	err := s.store.mutate(s.ctx, func(tx records) error {
		existing, err := tx.orderByNumber(app.ID, in.MerchantOrderNo)
		if err == nil {
			result = existing
			if result.Amount != in.Amount || result.Currency != in.Currency ||
				result.Subject != in.Subject || result.WayCode != in.WayCode {
				return ErrConflict
			}
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		id, err := randomID("P", 16)
		if err != nil {
			return err
		}
		now := s.now().UTC()
		result = Order{
			ID: id, MerchantID: app.MerchantID, AppID: app.ID, MerchantOrderNo: in.MerchantOrderNo,
			Amount: in.Amount, Currency: in.Currency, Subject: in.Subject, WayCode: in.WayCode,
			ChannelOrderID: "mock-" + id, Status: Pending, CreatedAt: now, UpdatedAt: now,
		}
		return tx.insertOrder(result)
	})
	return result, err
}

func (s *Service) QueryOrder(appID, id, merchantNo string) (Order, error) {
	if (id == "") == (merchantNo == "") || (id != "" && !ValidID(id)) ||
		(merchantNo != "" && !ValidID(merchantNo)) {
		return Order{}, ErrInvalid
	}
	result, err := readRecord(s, func(tx records) (Order, error) {
		if merchantNo != "" {
			return tx.orderByNumber(appID, merchantNo)
		}
		return tx.order(id)
	})
	if err != nil {
		return Order{}, err
	}
	if result.AppID != appID {
		return Order{}, ErrNotFound
	}
	return result, nil
}

func (s *Service) CloseOrder(appID, id string) (Order, error) {
	if !ValidID(id) {
		return Order{}, ErrInvalid
	}
	var result Order
	err := s.store.mutate(s.ctx, func(tx records) error {
		order, err := tx.order(id)
		if err != nil {
			return err
		}
		if order.AppID != appID {
			return ErrNotFound
		}
		result = order
		if result.Status == Closed {
			return nil
		}
		if result.Status != Pending {
			return ErrState
		}
		result.Status, result.UpdatedAt = Closed, s.now().UTC()
		return tx.saveOrder(result)
	})
	return result, err
}

func (s *Service) ConfirmPayment(in ChannelPayment) (Order, error) {
	if !ValidID(in.OrderID) || !ValidID(in.ChannelOrderID) || in.Currency != "CNY" {
		return Order{}, ErrInvalid
	}
	if err := ValidateAmount(in.Amount); err != nil {
		return Order{}, err
	}
	var result Order
	err := s.store.mutate(s.ctx, func(tx records) error {
		order, err := tx.order(in.OrderID)
		if err != nil {
			return err
		}
		result = order
		if order.WayCode != MockWay || order.ChannelOrderID != in.ChannelOrderID ||
			order.Amount != in.Amount || order.Currency != in.Currency {
			return ErrConflict
		}
		switch order.Status {
		case Paid, Refunded:
			return nil
		case Pending:
			result.Status, result.UpdatedAt = Paid, s.now().UTC()
			if err := tx.saveOrder(result); err != nil {
				return err
			}
			return s.enqueue(tx, "PAYMENT_SUCCEEDED", result, nil)
		default:
			return ErrState
		}
	})
	return result, err
}

func (s *Service) CreateRefund(appID string, in CreateRefund) (Refund, error) {
	if !ValidID(in.OrderID) || !ValidID(in.MerchantRefundNo) || len(in.Reason) > 180 {
		return Refund{}, ErrInvalid
	}
	if err := ValidateAmount(in.Amount); err != nil {
		return Refund{}, err
	}
	var result Refund
	err := s.store.mutate(s.ctx, func(tx records) error {
		existing, err := tx.refundByNumber(appID, in.MerchantRefundNo)
		if err == nil {
			result = existing
			if result.OrderID != in.OrderID || result.Amount != in.Amount || result.Reason != in.Reason {
				return ErrConflict
			}
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		order, err := tx.order(in.OrderID)
		if err != nil {
			return err
		}
		if order.AppID != appID {
			return ErrNotFound
		}
		// A retry can arrive while a competing request holds the order lock.
		// Check again before evaluating the now-changed state or refund balance.
		existing, err = tx.refundByNumber(appID, in.MerchantRefundNo)
		if err == nil {
			result = existing
			if result.OrderID != in.OrderID || result.Amount != in.Amount || result.Reason != in.Reason {
				return ErrConflict
			}
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		if order.Status != Paid {
			return ErrState
		}
		reserved, err := tx.reservedAmount(order.ID)
		if err != nil {
			return err
		}
		if in.Amount > order.Amount-order.RefundedAmount-reserved {
			return fmt.Errorf("%w: amount exceeds refundable balance", ErrConflict)
		}
		id, err := randomID("R", 16)
		if err != nil {
			return err
		}
		now := s.now().UTC()
		result = Refund{
			ID: id, OrderID: order.ID, AppID: appID, MerchantRefundNo: in.MerchantRefundNo,
			Amount: in.Amount, Reason: in.Reason, Status: Pending, CreatedAt: now, UpdatedAt: now,
		}
		return tx.insertRefund(result)
	})
	return result, err
}

func (s *Service) QueryRefund(appID, id, merchantNo string) (Refund, error) {
	if (id == "") == (merchantNo == "") || (id != "" && !ValidID(id)) ||
		(merchantNo != "" && !ValidID(merchantNo)) {
		return Refund{}, ErrInvalid
	}
	result, err := readRecord(s, func(tx records) (Refund, error) {
		if merchantNo != "" {
			return tx.refundByNumber(appID, merchantNo)
		}
		return tx.refund(id)
	})
	if err != nil {
		return Refund{}, err
	}
	if result.AppID != appID {
		return Refund{}, ErrNotFound
	}
	return result, nil
}

func (s *Service) ConfirmRefund(in ChannelRefund) (Refund, error) {
	if !ValidID(in.RefundID) {
		return Refund{}, ErrInvalid
	}
	if err := ValidateAmount(in.Amount); err != nil {
		return Refund{}, err
	}
	target, eventType := RefundFailed, "REFUND_FAILED"
	if in.Succeeded {
		target, eventType = RefundSucceeded, "REFUND_SUCCEEDED"
	}
	var result Refund
	err := s.store.mutate(s.ctx, func(tx records) error {
		refund, err := tx.refund(in.RefundID)
		if err != nil {
			return err
		}
		result = refund
		if refund.Amount != in.Amount {
			return ErrConflict
		}
		if refund.Status == target {
			return nil
		}
		if refund.Status != Pending {
			return ErrState
		}
		order, err := tx.order(refund.OrderID)
		if err != nil {
			return err
		}
		result.Status, result.UpdatedAt = target, s.now().UTC()
		if err := tx.saveRefund(result); err != nil {
			return err
		}
		if in.Succeeded {
			order.RefundedAmount += refund.Amount
			order.UpdatedAt = result.UpdatedAt
			if order.RefundedAmount == order.Amount {
				order.Status = Refunded
			}
			if err := tx.saveOrder(order); err != nil {
				return err
			}
		}
		return s.enqueue(tx, eventType, order, &result)
	})
	return result, err
}

func (s *Service) enqueue(tx records, eventType string, order Order, refund *Refund) error {
	app, err := tx.app(order.AppID)
	if err != nil {
		return err
	}
	if !app.Notify {
		return nil
	}
	id, createdAt := order.ID, order.UpdatedAt
	if refund != nil {
		id, createdAt = refund.ID, refund.UpdatedAt
		refundSnapshot := *refund
		refund = &refundSnapshot
	}
	event := Event{ID: id + "-" + eventType, Type: eventType, AppID: order.AppID,
		Order: &order, Refund: refund, CreatedAt: createdAt}
	return tx.insertDelivery(Delivery{Event: event, NextAttempt: event.CreatedAt})
}

func (s *Service) DueDeliveries(limit int) []Delivery {
	ready, _ := s.PendingDeliveries(limit)
	return ready
}

func (s *Service) PendingDeliveries(limit int) ([]Delivery, error) {
	if limit <= 0 {
		return nil, nil
	}
	return readRecord(s, func(tx records) ([]Delivery, error) {
		return tx.dueDeliveries(s.now().UTC(), limit)
	})
}

func (s *Service) RecordDelivery(eventID string, sent bool) error {
	return s.store.mutate(s.ctx, func(tx records) error {
		delivery, err := tx.delivery(eventID)
		if err != nil {
			return err
		}
		if delivery.Delivered || delivery.Exhausted {
			return nil
		}
		return tx.saveDelivery(deliveryResult(delivery, sent, s.now().UTC()))
	})
}

func deliveryResult(delivery Delivery, sent bool, now time.Time) Delivery {
	delivery.Attempts++
	delivery.Delivered = sent
	delivery.Exhausted = !sent && delivery.Attempts >= 6
	if !sent && !delivery.Exhausted {
		delivery.NextAttempt = now.Add(time.Duration(1<<delivery.Attempts) * time.Second)
	}
	return delivery
}
