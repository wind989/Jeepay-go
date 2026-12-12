package pay

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
)

// Requires a fresh disposable schema. Never truncate or reuse the business DB.
func TestMySQLBatchLeases(t *testing.T) {
	dsn := os.Getenv("IPAY_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set IPAY_TEST_MYSQL_DSN to an empty ipay_test_* schema")
	}
	cfg, err := driver.ParseDSN(dsn)
	if err != nil || !strings.HasPrefix(cfg.DBName, "ipay_test_") {
		t.Fatal("expected disposable ipay_test_* schema")
	}
	store, err := OpenMySQL(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	var tables int
	if err := store.db.Raw("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE()").Row().Scan(&tables); err != nil || tables != 0 {
		t.Fatal("expected an empty test database")
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var rows []outboxEvent
	for i := range 36 {
		rows = append(rows, newOutboxEvent(Delivery{Event: Event{ID: fmt.Sprintf("test-%02d", i), AppID: "test"}, NextAttempt: time.Now().UTC().Add(-time.Minute)}))
	}
	if err := insertBatch(store.db, rows); err != nil {
		t.Fatal(err)
	}
	// Hold one row open to make a missing SKIP LOCKED visible.
	tx := store.db.Begin()
	defer tx.Rollback()
	if err := tx.Exec("SELECT id FROM outbox_events WHERE id='test-00' FOR UPDATE").Error; err != nil {
		t.Fatal(err)
	}
	var groups [3][]DeliveryClaim
	var wg sync.WaitGroup
	for i := range groups {
		wg.Go(func() {
			claims, err := store.ClaimOverdue(ctx, 12)
			if err != nil {
				t.Error(err)
			}
			groups[i] = claims
		})
	}
	wg.Wait()
	if err := tx.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, group := range groups {
		for _, c := range group {
			if seen[c.Event.ID] || c.Token == "" || c.Event.ID == "test-00" {
				t.Fatalf("bad claim: %s", c.Event.ID)
			}
			seen[c.Event.ID] = true
		}
	}
	if len(seen) != 35 {
		t.Fatalf("claimed %d, want 35", len(seen))
	}
	lease, err := store.ClaimMessages(ctx, []string{"test-00", "test-00", "test-01", "missing"})
	if err != nil || len(lease) != 1 || lease[0].Event.ID != "test-00" {
		t.Fatalf("duplicate or leased IDs claimed: %v %v", lease, err)
	}
	if err := store.db.Exec("UPDATE outbox_events SET claim_until=UTC_TIMESTAMP()-INTERVAL 1 SECOND WHERE id='test-00'").Error; err != nil {
		t.Fatal(err)
	}
	next, err := store.ClaimOverdue(ctx, 1)
	if err != nil || len(next) != 1 || next[0].Token == lease[0].Token {
		t.Fatal("lease not renewed")
	}
	ids := []string{"test-00"}
	if !errors.Is(store.MarkDelivered(ctx, ids, lease[0].Token), ErrDeliveryLeaseLost) {
		t.Fatal("stale owner completed")
	}
	if !errors.Is(store.RecordFailure(ctx, lease[0]), ErrDeliveryLeaseLost) {
		t.Fatal("stale owner scheduled retry")
	}
	if err := store.RecordFailure(ctx, next[0]); err != nil {
		t.Fatal(err)
	}
	var row outboxEvent
	if err := store.db.Where("id = ?", ids[0]).Take(&row).Error; err != nil || row.Delivered || row.Attempts != 1 || row.ClaimToken != "" || row.ClaimUntil != nil || !row.NextAttempt.After(time.Now().UTC()) {
		t.Fatal("retry state not persisted")
	}
	for _, group := range groups {
		if len(group) == 0 {
			continue
		}
		var batch []string
		for _, c := range group {
			batch = append(batch, c.Event.ID)
		}
		if err := store.MarkDelivered(ctx, batch, group[0].Token); err != nil {
			t.Fatal(err)
		}
		if !errors.Is(store.MarkDelivered(ctx, batch, group[0].Token), ErrDeliveryLeaseLost) {
			t.Fatal("second completion accepted")
		}
	}
	n, dead, _, err := store.OutboxDepth(ctx)
	if err != nil || n != 1 || dead != 0 {
		t.Fatalf("unexpected depth: %d %d %v", n, dead, err)
	}
}
