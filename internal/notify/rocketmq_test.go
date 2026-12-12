package notify

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"jeepay-go/internal/pay"
)

func TestEachIDBoundedAndCancelable(t *testing.T) {
	ids := make([]string, 32)
	for i := range ids {
		ids[i] = fmt.Sprint(i)
	}
	var active, peak atomic.Int32
	var mu sync.Mutex
	seen := map[string]int{}
	eachBounded(t.Context(), ids, 4, func(id string) {
		n := active.Add(1)
		defer active.Add(-1)
		mu.Lock()
		if peak.Load() < n {
			peak.Store(n)
		}
		seen[id]++
		mu.Unlock()
	})
	if peak.Load() > 4 || active.Load() != 0 {
		t.Fatal("concurrency bound exceeded or jobs left running")
	}
	for _, id := range ids {
		if seen[id] != 1 {
			t.Errorf("%s processed %d times", id, seen[id])
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls atomic.Int32
	eachBounded(ctx, ids, 4, func(string) { calls.Add(1); cancel() })
	if n := calls.Load(); n < 1 || n > 4 {
		t.Fatalf("started %d jobs during cancellation", n)
	}
}

type testClaims struct {
	outbox
	claim      pay.DeliveryClaim
	persistErr error
	completed  int
	sent       bool
}

func (s *testClaims) ClaimMessages(context.Context, []string) ([]pay.DeliveryClaim, error) {
	if s.claim.Token == "" {
		return nil, nil
	}
	return []pay.DeliveryClaim{s.claim}, nil
}
func (s *testClaims) MarkDelivered(_ context.Context, ids []string, token string) error {
	if token != s.claim.Token || len(ids) != 1 || ids[0] != s.claim.Event.ID {
		return pay.ErrDeliveryLeaseLost
	}
	s.completed++
	s.sent = true
	return s.persistErr
}
func (s *testClaims) RecordFailure(_ context.Context, c pay.DeliveryClaim) error {
	s.completed++
	s.sent = false
	return s.persistErr
}

func TestOutboxCompletionAndCounters(t *testing.T) {
	st, err := pay.Open(filepath.Join(t.TempDir(), "test.json"))
	if err != nil {
		t.Fatal(err)
	}
	svc := pay.NewService(st, true)
	if _, err = svc.CreateMerchant("M1", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.CreateApp("M1", "A1", "test", true); err != nil {
		t.Fatal(err)
	}
	w := New(svc, "https://merchant.example/notify", slog.New(slog.NewTextHandler(io.Discard, nil)))
	status := 204
	calls := 0
	w.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		r.Body.Close()
		return &http.Response{StatusCode: status, Body: http.NoBody}, nil
	})
	db := &testClaims{}
	run := func(recovery bool) error {
		if recovery {
			return w.deliverBatch(t.Context(), db, []pay.DeliveryClaim{db.claim}, true)
		}
		return w.consumeBatch(t.Context(), db, []string{"E1"})
	}
	if err := run(false); err != nil || calls != 0 || db.completed != 0 || w.stats.skipped.Load() != 1 {
		t.Fatal("delivery without lease")
	}
	db.claim = pay.DeliveryClaim{Token: "claim", Event: pay.Event{ID: "E1", AppID: "A1"}}
	db.persistErr = pay.ErrDeliveryLeaseLost
	if !errors.Is(run(false), pay.ErrDeliveryLeaseLost) || w.stats.consumed.Load() != 0 {
		t.Fatal("lost lease must not be acknowledged")
	}
	db.persistErr = nil
	status = 503
	if !errors.Is(run(false), errAttemptRecorded) || db.sent || w.stats.failed.Load() != 1 {
		t.Fatal("unsuccessful webhook must persist its retry state")
	}
	status = 204
	if run(true) != nil || !db.sent || w.stats.recovered.Load() != 1 {
		t.Fatal("missing recovery")
	}
	if run(false) != nil || w.stats.consumed.Load() != 1 || db.completed != 4 || calls != 4 {
		t.Fatal("incorrect MQ delivery accounting")
	}
}

type mixedClaims struct {
	outbox
	okIDs      []string
	failedIDs  []string
	persistErr error
}

func (s *mixedClaims) MarkDelivered(_ context.Context, ids []string, token string) error {
	if token != "batch" {
		return pay.ErrDeliveryLeaseLost
	}
	s.okIDs = ids
	return nil
}

func (s *mixedClaims) RecordFailure(_ context.Context, c pay.DeliveryClaim) error {
	s.failedIDs = append(s.failedIDs, c.Event.ID)
	return s.persistErr
}

func TestMixedBatchPersistsBeforeAck(t *testing.T) {
	st, err := pay.Open(filepath.Join(t.TempDir(), "mixed.json"))
	if err != nil {
		t.Fatal(err)
	}
	svc := pay.NewService(st, true)
	if _, err = svc.CreateMerchant("M", "merchant"); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.CreateApp("M", "A", "app", true); err != nil {
		t.Fatal(err)
	}
	w := New(svc, "https://merchant.example/notify", slog.New(slog.NewTextHandler(io.Discard, nil)))
	w.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		code := 204
		if r.Header.Get("X-Event-Id") == "bad" {
			code = 503
		}
		return &http.Response{StatusCode: code, Body: http.NoBody}, nil
	})
	batch := []pay.DeliveryClaim{
		{Token: "batch", Event: pay.Event{ID: "ok", AppID: "A"}},
		{Token: "batch", Event: pay.Event{ID: "bad", AppID: "A"}},
	}
	for _, fail := range []error{nil, pay.ErrDeliveryLeaseLost} {
		db := &mixedClaims{persistErr: fail}
		err := w.deliverBatch(t.Context(), db, batch, false)
		if fail == nil && !errors.Is(err, errAttemptRecorded) || fail != nil && !errors.Is(err, fail) {
			t.Fatalf("unexpected batch status %v", err)
		}
		if len(db.okIDs) != 1 || db.okIDs[0] != "ok" || len(db.failedIDs) != 1 || db.failedIDs[0] != "bad" {
			t.Fatalf("incorrect partition: %v %v", db.okIDs, db.failedIDs)
		}
	}
	a, b := w.Counters(), w.Counters()
	if a != b || a.Consumed != 2 || a.Failed != 1 {
		t.Fatalf("bad counters: %v %v", a, b)
	}
}

func TestNotificationConnectionLimit(t *testing.T) {
	var active, peak atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := active.Add(1)
		for prev := peak.Load(); prev < n; prev = peak.Load() {
			if peak.CompareAndSwap(prev, n) {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
		active.Add(-1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer s.Close()
	worker := NewWithConnections(nil, s.URL, nil, 2)
	defer worker.client.CloseIdleConnections()
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			res, err := worker.client.Post(s.URL, "application/json", nil)
			if err != nil {
				t.Error(err)
				return
			}
			res.Body.Close()
		})
	}
	wg.Wait()
	if peak.Load() > 2 || peak.Load() == 0 {
		t.Fatalf("unexpected peak requests: %d", peak.Load())
	}
}
