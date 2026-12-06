package pay

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

type MySQL struct {
	db   *gorm.DB
	pool *sql.DB
}

type outboxEvent struct {
	ID            string    `gorm:"size:96;primaryKey"`
	Event         Event     `gorm:"serializer:json;type:json;not null"`
	Attempts      int       `gorm:"not null"`
	Delivered     bool      `gorm:"not null;index:idx_outbox_due,priority:1"`
	Exhausted     bool      `gorm:"not null;index:idx_outbox_due,priority:2"`
	NextAttempt   time.Time `gorm:"not null;index:idx_outbox_due,priority:3"`
	DispatchAfter time.Time `gorm:"not null"`
	ClaimToken    string    `gorm:"size:32;not null"`
	ClaimUntil    *time.Time
}

func (row outboxEvent) delivery() Delivery {
	return Delivery{Event: row.Event, Attempts: row.Attempts, NextAttempt: row.NextAttempt,
		Delivered: row.Delivered, Exhausted: row.Exhausted}
}

func newOutboxEvent(delivery Delivery) outboxEvent {
	return outboxEvent{ID: delivery.Event.ID, Event: delivery.Event, Attempts: delivery.Attempts,
		NextAttempt: delivery.NextAttempt, DispatchAfter: delivery.NextAttempt,
		Delivered: delivery.Delivered, Exhausted: delivery.Exhausted}
}

func OpenMySQL(dsn string) (*MySQL, error) {
	config, err := driver.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("invalid MySQL DSN")
	}
	config.ParseTime, config.Loc = true, time.UTC
	config.Timeout, config.ReadTimeout, config.WriteTimeout = 4*time.Second, 5*time.Second, 5*time.Second
	db, err := gorm.Open(mysql.Open(config.FormatDSN()), &gorm.Config{
		SkipDefaultTransaction: true,
		Logger:                 logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return nil, fmt.Errorf("connect to MySQL: %w", err)
	}
	pool, err := db.DB()
	if err != nil {
		return nil, err
	}
	pool.SetMaxOpenConns(25)
	pool.SetMaxIdleConns(10)
	pool.SetConnMaxLifetime(4 * time.Minute)
	return &MySQL{db: db, pool: pool}, nil
}

func (store *MySQL) Ping(ctx context.Context) error { return store.pool.PingContext(ctx) }
func (store *MySQL) Close() error                   { return store.pool.Close() }

func (store *MySQL) Migrate(ctx context.Context) error {
	return store.db.WithContext(ctx).
		Set("gorm:table_options", "ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin").
		AutoMigrate(&Merchant{}, &App{}, &Order{}, &Refund{}, &outboxEvent{})
}

// ImportSnapshot moves a stopped standalone instance's version-one data in one transaction.
// A collision aborts the whole import, so an accidental repeat never overwrites MySQL data.
func (store *MySQL) ImportSnapshot(ctx context.Context, path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	data, err := decodeSnapshot(raw)
	if err != nil {
		return err
	}
	var deliveries []outboxEvent
	for _, delivery := range data.Deliveries {
		deliveries = append(deliveries, newOutboxEvent(delivery))
	}
	return store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := insertBatch(tx, slices.Collect(maps.Values(data.Merchants))); err != nil {
			return err
		}
		if err := insertBatch(tx, slices.Collect(maps.Values(data.Apps))); err != nil {
			return err
		}
		if err := insertBatch(tx, slices.Collect(maps.Values(data.Orders))); err != nil {
			return err
		}
		if err := insertBatch(tx, slices.Collect(maps.Values(data.Refunds))); err != nil {
			return err
		}
		return insertBatch(tx, deliveries)
	})
}

func insertBatch[T any](tx *gorm.DB, items []T) error {
	if len(items) == 0 {
		return nil
	}
	return tx.CreateInBatches(items, 100).Error
}

type sqlRecords struct {
	db    *gorm.DB
	write bool
}

func (store *MySQL) view(ctx context.Context, inspect func(records) error) error {
	return inspect(sqlRecords{db: store.db.WithContext(ctx)})
}

func (store *MySQL) mutate(ctx context.Context, change func(records) error) error {
	for attempt := 0; ; attempt++ {
		err := store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			return change(sqlRecords{db: tx, write: true})
		}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if attempt == 3 || !retryableWrite(err) {
			return err
		}
		wait := time.NewTimer(time.Duration(10<<attempt) * time.Millisecond)
		select {
		case <-ctx.Done():
			wait.Stop()
			return ctx.Err()
		case <-wait.C:
		}
	}
}

func retryableWrite(err error) bool {
	var sqlErr *driver.MySQLError
	return errors.Is(err, errRetryWrite) || errors.As(err, &sqlErr) &&
		(sqlErr.Number == 1205 || sqlErr.Number == 1213)
}

func findOne[T any](db *gorm.DB, condition string, args ...any) (T, error) {
	var item T
	err := db.Where(condition, args...).Take(&item).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return item, ErrNotFound
	}
	return item, err
}

func create[T any](db *gorm.DB, value T, collision error) error {
	err := db.Create(&value).Error
	var sqlErr *driver.MySQLError
	if errors.As(err, &sqlErr) && sqlErr.Number == 1062 {
		return collision
	}
	return err
}

func (r sqlRecords) lock() *gorm.DB {
	if r.write {
		return r.db.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	return r.db
}

func (r sqlRecords) merchant(id string) (Merchant, error) {
	return findOne[Merchant](r.db, "id = ?", id)
}
func (r sqlRecords) app(id string) (App, error)       { return findOne[App](r.db, "id = ?", id) }
func (r sqlRecords) order(id string) (Order, error)   { return findOne[Order](r.lock(), "id = ?", id) }
func (r sqlRecords) refund(id string) (Refund, error) { return findOne[Refund](r.lock(), "id = ?", id) }
func (r sqlRecords) orderByNumber(appID, number string) (Order, error) {
	return findOne[Order](r.db, "app_id = ? AND merchant_order_no = ?", appID, number)
}
func (r sqlRecords) refundByNumber(appID, number string) (Refund, error) {
	return findOne[Refund](r.db, "app_id = ? AND merchant_refund_no = ?", appID, number)
}

func (r sqlRecords) reservedAmount(orderID string) (int64, error) {
	var amount int64
	err := r.db.Model(&Refund{}).Where("order_id = ? AND status = ?", orderID, Pending).
		Select("COALESCE(SUM(amount), 0)").Scan(&amount).Error
	return amount, err
}

func (r sqlRecords) delivery(id string) (Delivery, error) {
	row, err := findOne[outboxEvent](r.lock(), "id = ?", id)
	return row.delivery(), err
}

func dueEvents(db *gorm.DB, now time.Time, limit int) *gorm.DB {
	return db.Where("delivered = ? AND exhausted = ? AND next_attempt <= ?", false, false, now).
		Order("next_attempt, id").Limit(limit)
}

func (r sqlRecords) dueDeliveries(now time.Time, limit int) ([]Delivery, error) {
	var rows []outboxEvent
	if err := dueEvents(r.db, now, limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	result := make([]Delivery, 0, len(rows))
	for _, row := range rows {
		result = append(result, row.delivery())
	}
	return result, nil
}

func (r sqlRecords) insertMerchant(item Merchant) error { return create(r.db, item, ErrConflict) }
func (r sqlRecords) insertApp(item App) error           { return create(r.db, item, ErrConflict) }
func (r sqlRecords) insertOrder(item Order) error       { return create(r.db, item, errRetryWrite) }
func (r sqlRecords) insertRefund(item Refund) error     { return create(r.db, item, errRetryWrite) }
func (r sqlRecords) insertDelivery(item Delivery) error {
	return create(r.db, newOutboxEvent(item), ErrConflict)
}

func (r sqlRecords) saveOrder(item Order) error {
	return r.db.Model(&Order{}).Where("id = ?", item.ID).UpdateColumns(map[string]any{
		"status": item.Status, "refunded_amount": item.RefundedAmount, "updated_at": item.UpdatedAt,
	}).Error
}

func (r sqlRecords) saveRefund(item Refund) error {
	return r.db.Model(&Refund{}).Where("id = ?", item.ID).UpdateColumns(map[string]any{
		"status": item.Status, "updated_at": item.UpdatedAt,
	}).Error
}

func (r sqlRecords) saveDelivery(item Delivery) error {
	return r.db.Model(&outboxEvent{}).Where("id = ?", item.Event.ID).Updates(map[string]any{
		"attempts": item.Attempts, "next_attempt": item.NextAttempt, "delivered": item.Delivered,
		"exhausted": item.Exhausted, "dispatch_after": item.NextAttempt, "claim_token": "", "claim_until": nil,
	}).Error
}
