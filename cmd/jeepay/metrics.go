package main

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"jeepay-go/internal/notify"
	"jeepay-go/internal/pay"
)

func outboxMetrics(store *pay.MySQL, w *notify.Worker) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		pending, dead, lag, err := store.OutboxDepth(ctx)
		if err != nil {
			http.Error(rw, "outbox metrics unavailable", http.StatusServiceUnavailable)
			return
		}
		n := w.Counters()
		rw.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		fmt.Fprintf(rw, `# TYPE ipay_outbox_pending gauge
ipay_outbox_pending %d
# TYPE ipay_outbox_exhausted gauge
ipay_outbox_exhausted %d
# TYPE ipay_outbox_due_lag_seconds gauge
ipay_outbox_due_lag_seconds %d
# TYPE ipay_outbox_published_total counter
ipay_outbox_published_total %d
# TYPE ipay_outbox_delivered_total counter
ipay_outbox_delivered_total{path="mq"} %d
ipay_outbox_delivered_total{path="recovery"} %d
# TYPE ipay_outbox_failed_total counter
ipay_outbox_failed_total %d
# TYPE ipay_outbox_skipped_total counter
ipay_outbox_skipped_total %d
`, pending, dead, lag, n.Published, n.Consumed, n.Recovered, n.Failed, n.Skipped)
	})
}
