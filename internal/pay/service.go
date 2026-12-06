package pay

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"
	"time"
)

const MockWay = "MOCK_PAY"

type Service struct {
	store         *Store
	notifyEnabled bool
	now           func() time.Time
}

func NewService(store *Store, notifyEnabled bool) *Service {
	return &Service{store: store, notifyEnabled: notifyEnabled, now: time.Now}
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
	err := s.store.update(func(data *snapshot) (bool, error) {
		if _, exists := data.Merchants[id]; exists {
			return false, ErrConflict
		}
		data.Merchants[id] = merchant
		return true, nil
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
	err = s.store.update(func(data *snapshot) (bool, error) {
		if _, exists := data.Merchants[merchantID]; !exists {
			return false, ErrNotFound
		}
		if _, exists := data.Apps[id]; exists {
			return false, ErrConflict
		}
		data.Apps[id] = app
		return true, nil
	})
	return app, err
}

func (s *Service) App(id string) (App, bool) {
	var app App
	var exists bool
	s.store.read(func(data snapshot) { app, exists = data.Apps[id] })
	return app, exists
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
	err := s.store.update(func(data *snapshot) (bool, error) {
		key := orderKey(app.ID, in.MerchantOrderNo)
		if id, exists := data.OrderIndex[key]; exists {
			result = data.Orders[id]
			if result.Amount != in.Amount || result.Currency != in.Currency ||
				result.Subject != in.Subject || result.WayCode != in.WayCode {
				return false, ErrConflict
			}
			return false, nil
		}
		id, err := randomID("P", 16)
		if err != nil {
			return false, err
		}
		now := s.now().UTC()
		result = Order{
			ID: id, MerchantID: app.MerchantID, AppID: app.ID, MerchantOrderNo: in.MerchantOrderNo,
			Amount: in.Amount, Currency: in.Currency, Subject: in.Subject, WayCode: in.WayCode,
			ChannelOrderID: "mock-" + id, Status: Pending, CreatedAt: now, UpdatedAt: now,
		}
		data.Orders[id] = result
		data.OrderIndex[key] = id
		return true, nil
	})
	return result, err
}

func (s *Service) QueryOrder(appID, id, merchantNo string) (Order, error) {
	if (id == "") == (merchantNo == "") || (id != "" && !ValidID(id)) ||
		(merchantNo != "" && !ValidID(merchantNo)) {
		return Order{}, ErrInvalid
	}
	var result Order
	var exists bool
	s.store.read(func(data snapshot) {
		if merchantNo != "" {
			id = data.OrderIndex[orderKey(appID, merchantNo)]
		}
		result, exists = data.Orders[id]
	})
	if !exists || result.AppID != appID {
		return Order{}, ErrNotFound
	}
	return result, nil
}

func (s *Service) CloseOrder(appID, id string) (Order, error) {
	if !ValidID(id) {
		return Order{}, ErrInvalid
	}
	var result Order
	err := s.store.update(func(data *snapshot) (bool, error) {
		order, exists := data.Orders[id]
		if !exists || order.AppID != appID {
			return false, ErrNotFound
		}
		result = order
		if result.Status == Closed {
			return false, nil
		}
		if result.Status != Pending {
			return false, ErrState
		}
		result.Status, result.UpdatedAt = Closed, s.now().UTC()
		data.Orders[id] = result
		return true, nil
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
	err := s.store.update(func(data *snapshot) (bool, error) {
		order, exists := data.Orders[in.OrderID]
		if !exists {
			return false, ErrNotFound
		}
		result = order
		if order.WayCode != MockWay || order.ChannelOrderID != in.ChannelOrderID ||
			order.Amount != in.Amount || order.Currency != in.Currency {
			return false, ErrConflict
		}
		switch order.Status {
		case Paid, Refunded:
			return false, nil
		case Pending:
			result.Status, result.UpdatedAt = Paid, s.now().UTC()
			data.Orders[order.ID] = result
			return enqueue(data, "PAYMENT_SUCCEEDED", result, nil)
		default:
			return false, ErrState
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
	err := s.store.update(func(data *snapshot) (bool, error) {
		key := orderKey(appID, in.MerchantRefundNo)
		if id, exists := data.RefundIndex[key]; exists {
			result = data.Refunds[id]
			if result.OrderID != in.OrderID || result.Amount != in.Amount || result.Reason != in.Reason {
				return false, ErrConflict
			}
			return false, nil
		}
		order, exists := data.Orders[in.OrderID]
		if !exists || order.AppID != appID {
			return false, ErrNotFound
		}
		if order.Status != Paid {
			return false, ErrState
		}
		available := order.Amount - order.RefundedAmount
		for _, refund := range data.Refunds {
			if refund.OrderID == order.ID && refund.Status == Pending {
				available -= refund.Amount
			}
		}
		if in.Amount > available {
			return false, fmt.Errorf("%w: amount exceeds refundable balance", ErrConflict)
		}
		id, err := randomID("R", 16)
		if err != nil {
			return false, err
		}
		now := s.now().UTC()
		result = Refund{
			ID: id, OrderID: order.ID, AppID: appID, MerchantRefundNo: in.MerchantRefundNo,
			Amount: in.Amount, Reason: in.Reason, Status: Pending, CreatedAt: now, UpdatedAt: now,
		}
		data.Refunds[id] = result
		data.RefundIndex[key] = id
		return true, nil
	})
	return result, err
}

func (s *Service) QueryRefund(appID, id, merchantNo string) (Refund, error) {
	if (id == "") == (merchantNo == "") || (id != "" && !ValidID(id)) ||
		(merchantNo != "" && !ValidID(merchantNo)) {
		return Refund{}, ErrInvalid
	}
	var result Refund
	var exists bool
	s.store.read(func(data snapshot) {
		if merchantNo != "" {
			id = data.RefundIndex[orderKey(appID, merchantNo)]
		}
		result, exists = data.Refunds[id]
	})
	if !exists || result.AppID != appID {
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
	err := s.store.update(func(data *snapshot) (bool, error) {
		refund, exists := data.Refunds[in.RefundID]
		if !exists {
			return false, ErrNotFound
		}
		result = refund
		if refund.Amount != in.Amount {
			return false, ErrConflict
		}
		if refund.Status == target {
			return false, nil
		}
		if refund.Status != Pending {
			return false, ErrState
		}
		result.Status, result.UpdatedAt = target, s.now().UTC()
		data.Refunds[refund.ID] = result
		order := data.Orders[refund.OrderID]
		if in.Succeeded {
			order.RefundedAmount += refund.Amount
			order.UpdatedAt = result.UpdatedAt
			if order.RefundedAmount == order.Amount {
				order.Status = Refunded
			}
			data.Orders[order.ID] = order
		}
		return enqueue(data, eventType, order, &result)
	})
	return result, err
}

func enqueue(data *snapshot, eventType string, order Order, refund *Refund) (bool, error) {
	if !data.Apps[order.AppID].Notify {
		return true, nil
	}
	id, createdAt := order.ID, order.UpdatedAt
	if refund != nil {
		id, createdAt = refund.ID, refund.UpdatedAt
		refundSnapshot := *refund
		refund = &refundSnapshot
	}
	event := Event{ID: id + "-" + eventType, Type: eventType, AppID: order.AppID,
		Order: &order, Refund: refund, CreatedAt: createdAt}
	data.Deliveries[event.ID] = Delivery{Event: event, NextAttempt: event.CreatedAt}
	return true, nil
}

func (s *Service) DueDeliveries(limit int) []Delivery {
	ready := make([]Delivery, 0)
	now := s.now()
	s.store.read(func(data snapshot) {
		for _, delivery := range data.Deliveries {
			if !delivery.Delivered && !delivery.Exhausted && !delivery.NextAttempt.After(now) {
				ready = append(ready, delivery)
			}
		}
	})
	sort.Slice(ready, func(i, j int) bool {
		if ready[i].NextAttempt.Equal(ready[j].NextAttempt) {
			return ready[i].Event.ID < ready[j].Event.ID
		}
		return ready[i].NextAttempt.Before(ready[j].NextAttempt)
	})
	if len(ready) > limit {
		ready = ready[:limit]
	}
	return ready
}

func (s *Service) RecordDelivery(eventID string, sent bool) error {
	return s.store.update(func(data *snapshot) (bool, error) {
		delivery, exists := data.Deliveries[eventID]
		if !exists {
			return false, ErrNotFound
		}
		if delivery.Delivered || delivery.Exhausted {
			return false, nil
		}
		delivery.Attempts++
		delivery.Delivered = sent
		delivery.Exhausted = !sent && delivery.Attempts >= 6
		if !sent && !delivery.Exhausted {
			delay := time.Duration(1<<delivery.Attempts) * time.Second
			delivery.NextAttempt = s.now().UTC().Add(delay)
		}
		data.Deliveries[eventID] = delivery
		return true, nil
	})
}
