package pay

import (
	"context"
	"errors"
	"time"
)

// A write transaction locks existing rows returned by order, refund and delivery.
// Lookups by merchant business number leave missing keys unlocked. A collision
// on insert retries the transaction so the caller can return the winning record.
type records interface {
	merchant(id string) (Merchant, error)
	app(id string) (App, error)
	order(id string) (Order, error)
	orderByNumber(appID, number string) (Order, error)
	refund(id string) (Refund, error)
	refundByNumber(appID, number string) (Refund, error)
	reservedAmount(orderID string) (int64, error)
	delivery(id string) (Delivery, error)
	dueDeliveries(now time.Time, limit int) ([]Delivery, error)
	listMerchants(ConsoleFilter) (Page[Merchant], error)
	listApps(ConsoleFilter) (Page[PublicApp], error)
	listOrders(ConsoleFilter) (Page[Order], error)
	listRefunds(ConsoleFilter) (Page[Refund], error)
	listDeliveries(ConsoleFilter) (Page[Delivery], error)
	insertMerchant(Merchant) error
	insertApp(App) error
	insertOrder(Order) error
	insertRefund(Refund) error
	insertDelivery(Delivery) error
	saveOrder(Order) error
	saveRefund(Refund) error
	saveDelivery(Delivery) error
}

type repository interface {
	view(context.Context, func(records) error) error
	mutate(context.Context, func(records) error) error
}

var errRetryWrite = errors.New("concurrent payment write")

func readRecord[T any](service *Service, read func(records) (T, error)) (T, error) {
	var record T
	err := service.store.view(service.ctx, func(tx records) error {
		var err error
		record, err = read(tx)
		return err
	})
	return record, err
}
