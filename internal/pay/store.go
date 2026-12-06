package pay

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sync"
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

	var existing snapshot
	if err := json.Unmarshal(raw, &existing); err != nil {
		return nil, fmt.Errorf("decode snapshot: %w", err)
	}
	if existing.Version != 1 || existing.Merchants == nil || existing.Apps == nil ||
		existing.Orders == nil || existing.OrderIndex == nil || existing.Refunds == nil ||
		existing.RefundIndex == nil || existing.Deliveries == nil {
		return nil, errors.New("unsupported or incomplete snapshot")
	}
	store.data = existing
	return store, nil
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
