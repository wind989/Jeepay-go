package pay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

type snapshot struct {
	Version     int                 `json:"version"`
	Merchants   map[string]Merchant `json:"merchants"`
	Apps        map[string]App      `json:"apps"`
	Orders      map[string]Order    `json:"orders"`
	OrderIndex  map[string]string   `json:"orderIndex"`
	Refunds     map[string]Refund   `json:"refunds"`
	RefundIndex map[string]string   `json:"refundIndex"`
	Deliveries  map[string]Delivery `json:"deliveries"`
}

// Store serializes mutations in one process. Each successful mutation
// replaces one snapshot, including any notification created by that mutation.
type Store struct {
	mu   sync.RWMutex
	path string
	data snapshot
}

func Open(path string) (*Store, error) {
	store := &Store{path: path, data: snapshot{
		Version:     1,
		Merchants:   make(map[string]Merchant),
		Apps:        make(map[string]App),
		Orders:      make(map[string]Order),
		OrderIndex:  make(map[string]string),
		Refunds:     make(map[string]Refund),
		RefundIndex: make(map[string]string),
		Deliveries:  make(map[string]Delivery),
	}}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return store, os.MkdirAll(filepath.Dir(path), 0700)
	}
	if err != nil {
		return nil, err
	}

	existing, err := decodeSnapshot(raw)
	if err != nil {
		return nil, err
	}
	store.data = existing
	return store, nil
}

func decodeSnapshot(raw []byte) (snapshot, error) {
	var existing snapshot
	if err := json.Unmarshal(raw, &existing); err != nil {
		return snapshot{}, fmt.Errorf("decode snapshot: %w", err)
	}
	if existing.Version != 1 || existing.Merchants == nil || existing.Apps == nil ||
		existing.Orders == nil || existing.OrderIndex == nil || existing.Refunds == nil ||
		existing.RefundIndex == nil || existing.Deliveries == nil {
		return snapshot{}, errors.New("unsupported or incomplete snapshot")
	}
	return existing, nil
}

func (store *Store) read(inspect func(snapshot)) {
	store.mu.RLock()
	defer store.mu.RUnlock()
	inspect(store.data)
}

func (store *Store) update(change func(*snapshot) (bool, error)) error {
	store.mu.Lock()
	defer store.mu.Unlock()

	candidate := snapshot{
		Version:     store.data.Version,
		Merchants:   maps.Clone(store.data.Merchants),
		Apps:        maps.Clone(store.data.Apps),
		Orders:      maps.Clone(store.data.Orders),
		OrderIndex:  maps.Clone(store.data.OrderIndex),
		Refunds:     maps.Clone(store.data.Refunds),
		RefundIndex: maps.Clone(store.data.RefundIndex),
		Deliveries:  maps.Clone(store.data.Deliveries),
	}
	changed, err := change(&candidate)
	if err != nil || !changed {
		return err
	}
	if err := store.persist(candidate); err != nil {
		return fmt.Errorf("persist snapshot: %w", err)
	}
	store.data = candidate
	return nil
}

func (store *Store) persist(data snapshot) error {
	file, err := os.CreateTemp(filepath.Dir(store.path), ".payment-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()

	if err := json.NewEncoder(file).Encode(data); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), store.path)
}

type snapshotRecords struct {
	data    *snapshot
	changed bool
}

func (store *Store) view(ctx context.Context, inspect func(records) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var err error
	store.read(func(data snapshot) { err = inspect(&snapshotRecords{data: &data}) })
	return err
}

func (store *Store) mutate(ctx context.Context, change func(records) error) error {
	return store.update(func(data *snapshot) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		tx := &snapshotRecords{data: data}
		err := change(tx)
		return tx.changed, err
	})
}

func mapped[T any](items map[string]T, id string) (T, error) {
	item, ok := items[id]
	if !ok {
		return item, ErrNotFound
	}
	return item, nil
}

func (tx *snapshotRecords) merchant(id string) (Merchant, error) {
	return mapped(tx.data.Merchants, id)
}
func (tx *snapshotRecords) app(id string) (App, error)       { return mapped(tx.data.Apps, id) }
func (tx *snapshotRecords) order(id string) (Order, error)   { return mapped(tx.data.Orders, id) }
func (tx *snapshotRecords) refund(id string) (Refund, error) { return mapped(tx.data.Refunds, id) }
func (tx *snapshotRecords) delivery(id string) (Delivery, error) {
	return mapped(tx.data.Deliveries, id)
}

func (tx *snapshotRecords) orderByNumber(appID, number string) (Order, error) {
	return tx.order(tx.data.OrderIndex[orderKey(appID, number)])
}

func (tx *snapshotRecords) refundByNumber(appID, number string) (Refund, error) {
	return tx.refund(tx.data.RefundIndex[orderKey(appID, number)])
}

func (tx *snapshotRecords) reservedAmount(orderID string) (int64, error) {
	var reserved int64
	for _, refund := range tx.data.Refunds {
		if refund.OrderID == orderID && refund.Status == Pending {
			reserved += refund.Amount
		}
	}
	return reserved, nil
}

func (tx *snapshotRecords) dueDeliveries(now time.Time, limit int) ([]Delivery, error) {
	var ready []Delivery
	for _, delivery := range tx.data.Deliveries {
		if !delivery.Delivered && !delivery.Exhausted && !delivery.NextAttempt.After(now) {
			ready = append(ready, delivery)
		}
	}
	sort.Slice(ready, func(i, j int) bool {
		if ready[i].NextAttempt.Equal(ready[j].NextAttempt) {
			return ready[i].Event.ID < ready[j].Event.ID
		}
		return ready[i].NextAttempt.Before(ready[j].NextAttempt)
	})
	return ready[:min(len(ready), limit)], nil
}

func (tx *snapshotRecords) insertMerchant(item Merchant) error {
	if _, exists := tx.data.Merchants[item.ID]; exists {
		return ErrConflict
	}
	tx.data.Merchants[item.ID], tx.changed = item, true
	return nil
}

func (tx *snapshotRecords) insertApp(item App) error {
	if _, exists := tx.data.Apps[item.ID]; exists {
		return ErrConflict
	}
	tx.data.Apps[item.ID], tx.changed = item, true
	return nil
}

func (tx *snapshotRecords) insertOrder(item Order) error {
	tx.data.OrderIndex[orderKey(item.AppID, item.MerchantOrderNo)] = item.ID
	return tx.saveOrder(item)
}

func (tx *snapshotRecords) insertRefund(item Refund) error {
	tx.data.RefundIndex[orderKey(item.AppID, item.MerchantRefundNo)] = item.ID
	return tx.saveRefund(item)
}

func (tx *snapshotRecords) insertDelivery(item Delivery) error { return tx.saveDelivery(item) }

func (tx *snapshotRecords) saveOrder(item Order) error {
	tx.data.Orders[item.ID], tx.changed = item, true
	return nil
}

func (tx *snapshotRecords) saveRefund(item Refund) error {
	tx.data.Refunds[item.ID], tx.changed = item, true
	return nil
}

func (tx *snapshotRecords) saveDelivery(item Delivery) error {
	tx.data.Deliveries[item.Event.ID], tx.changed = item, true
	return nil
}
