package notify

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	rocket "github.com/apache/rocketmq-clients/golang/v5"
	"github.com/apache/rocketmq-clients/golang/v5/credentials"
	v2 "github.com/apache/rocketmq-clients/golang/v5/protocol/v2"

	"jeepay-go/internal/pay"
)

const (
	publicationBatch   = 48
	recoveryBatch      = 12
	publishConcurrency = 8
	perPollConcurrency = 4
	consumerPollers    = 4
)

// Keep the number of in-flight operations bounded even for a full backlog.
func eachBounded[T any](ctx context.Context, ids []T, concurrency int, fn func(T)) {
	var wg sync.WaitGroup
	for i := 0; i < min(concurrency, len(ids)); i++ {
		wg.Go(func() {
			for j := i; j < len(ids) && ctx.Err() == nil; j += concurrency {
				fn(ids[j])
			}
		})
	}
	wg.Wait()
}

type deliveryStats struct {
	published, consumed, recovered, failed, skipped atomic.Uint64
}

// Counters are cumulative for the lifetime of this worker. Reading them
// must not reset a concurrent scrape or change the five-second log window.
type Counters struct{ Published, Consumed, Recovered, Failed, Skipped uint64 }

func (worker *Worker) Counters() Counters {
	s := &worker.stats
	return Counters{s.published.Load(), s.consumed.Load(), s.recovered.Load(), s.failed.Load(), s.skipped.Load()}
}

func (worker *Worker) logStats(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	var last Counters
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			n := worker.Counters()
			if n != last {
				worker.logger.Info("outbox interval", "published", n.Published-last.Published,
					"mq_delivered", n.Consumed-last.Consumed, "recovery_delivered", n.Recovered-last.Recovered,
					"failed", n.Failed-last.Failed, "skipped", n.Skipped-last.Skipped)
				last = n
			}
		}
	}
}

type RocketMQ struct {
	Endpoint  string
	Topic     string
	Group     string
	AccessKey string
	SecretKey string
}

type outbox interface {
	ReservePublications(context.Context, int) ([]string, error)
	ClaimOverdue(context.Context, int) ([]pay.DeliveryClaim, error)
	ClaimMessages(context.Context, []string) ([]pay.DeliveryClaim, error)
	MarkDelivered(context.Context, []string, string) error
	RecordFailure(context.Context, pay.DeliveryClaim) error
}

// RunRocketMQ leaves durable delivery state in MySQL. RocketMQ carries the
// event ID only. Retrying a publish or a lost ACK cannot create a new event ID.
func (worker *Worker) RunRocketMQ(ctx context.Context, store outbox, config RocketMQ) {
	defer worker.client.CloseIdleConnections()
	var tasks sync.WaitGroup
	tasks.Go(func() { worker.logStats(ctx) })
	tasks.Add(3)
	go func() {
		defer tasks.Done()
		worker.retryBroker(ctx, "publisher", func() error { return worker.publish(ctx, store, config) })
	}()
	go func() {
		defer tasks.Done()
		worker.retryBroker(ctx, "consumer", func() error { return worker.consume(ctx, store, config) })
	}()
	go func() {
		defer tasks.Done()
		worker.recoverOverdue(ctx, store)
	}()
	tasks.Wait()
}

func (worker *Worker) recoverOverdue(ctx context.Context, store outbox) {
	for ctx.Err() == nil {
		claims, err := store.ClaimOverdue(ctx, recoveryBatch)
		if err != nil && ctx.Err() == nil {
			worker.logger.Warn("scan overdue outbox events", "error", err)
		}
		if err == nil {
			err = worker.deliverBatch(ctx, store, claims, true)
			if err != nil && !errors.Is(err, errAttemptRecorded) && ctx.Err() == nil {
				worker.logger.Warn("recover outbox batch", "error", err)
			}
		}
		// Back off when idle or unhealthy. Give foreground transactions headroom.
		pause := 5 * time.Millisecond
		if err != nil || len(claims) < recoveryBatch {
			pause = time.Second
		}
		if !waitFor(ctx, pause) {
			return
		}
	}
}

func (worker *Worker) retryBroker(ctx context.Context, role string, run func() error) {
	for ctx.Err() == nil {
		if err := run(); err != nil && ctx.Err() == nil {
			worker.logger.Warn("RocketMQ worker unavailable", "role", role, "error", err)
		}
		if !waitFor(ctx, 3*time.Second) {
			return
		}
	}
}

func (config RocketMQ) clientConfig(group string) *rocket.Config {
	return &rocket.Config{Endpoint: config.Endpoint, ConsumerGroup: group, Credentials: &credentials.SessionCredentials{
		AccessKey: config.AccessKey, AccessSecret: config.SecretKey,
	}}
}

func (worker *Worker) publish(ctx context.Context, store outbox, config RocketMQ) error {
	producer, err := rocket.NewProducer(config.clientConfig(""), rocket.WithTopics(config.Topic))
	if err != nil {
		return err
	}
	if err := producer.Start(); err != nil {
		return err
	}
	defer producer.GracefulStop()
	for ctx.Err() == nil {
		ids, err := store.ReservePublications(ctx, publicationBatch)
		if err != nil {
			return err
		}
		var failed atomic.Bool
		eachBounded(ctx, ids, publishConcurrency, func(id string) {
			if failed.Load() {
				return
			}
			message := &rocket.Message{Topic: config.Topic, Body: []byte(id)}
			message.SetKeys(id)
			sendCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			_, err := producer.Send(sendCtx, message)
			cancel()
			if err == nil {
				worker.stats.published.Add(1)
				return
			}
			failed.Store(true)
			if ctx.Err() == nil {
				worker.logger.Warn("outbox publish failed; event will be retried", "event_id", id, "error", err)
			}
		})
		if failed.Load() {
			return errors.New("outbox publish failed")
		}
		if len(ids) < publicationBatch && !waitFor(ctx, 100*time.Millisecond) {
			return nil
		}
	}
	return nil
}

func (worker *Worker) consume(ctx context.Context, store outbox, config RocketMQ) error {
	consumer, err := rocket.NewSimpleConsumer(config.clientConfig(config.Group),
		rocket.WithSimpleAwaitDuration(5*time.Second),
		rocket.WithSimpleSubscriptionExpressions(map[string]*rocket.FilterExpression{config.Topic: rocket.SUB_ALL}))
	if err != nil {
		return err
	}
	if err := consumer.Start(); err != nil {
		return err
	}
	defer consumer.GracefulStop()
	// Concurrent long polls prevent an empty queue from stalling the other queues.
	pollCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var tasks sync.WaitGroup
	var firstErr error
	var once sync.Once
	for range consumerPollers {
		tasks.Go(func() {
			if err := worker.poll(ctx, pollCtx, store, consumer); err != nil {
				once.Do(func() { firstErr = err; cancel() })
			}
		})
	}
	tasks.Wait()
	return firstErr
}

func (worker *Worker) poll(ctx, polling context.Context, store outbox, consumer rocket.SimpleConsumer) error {
	for polling.Err() == nil {
		// Use an explicit poll deadline so a long-poll timeout can be
		// distinguished from a broker connection failure.
		pollCtx, cancel := context.WithTimeout(polling, 7*time.Second)
		messages, err := consumer.Receive(pollCtx, 8, time.Minute)
		pollExpired := errors.Is(pollCtx.Err(), context.DeadlineExceeded)
		cancel()
		var status *rocket.ErrRpcStatus
		emptyPoll := errors.As(err, &status) && status.Code == int32(v2.Code_MESSAGE_NOT_FOUND)
		// Preserve the consumer's queue position across empty polls and
		// individual deadlines. Reconnect on other receive errors.
		if err != nil && !emptyPoll && !pollExpired {
			return err
		}
		if len(messages) == 0 && !waitFor(ctx, 100*time.Millisecond) {
			return nil
		}
		if len(messages) == 0 {
			continue
		}
		ids := make([]string, 0, len(messages))
		for _, m := range messages {
			if id := string(m.GetBody()); pay.ValidID(id) {
				ids = append(ids, id)
			} else {
				worker.logger.Warn("discard invalid outbox message")
			}
		}
		if polling.Err() != nil {
			return nil
		}
		if err := worker.consumeBatch(ctx, store, ids); err != nil && !errors.Is(err, errAttemptRecorded) {
			if ctx.Err() == nil {
				worker.logger.Warn("outbox batch not acknowledged", "error", err)
			}
			continue
		}
		eachBounded(ctx, messages, perPollConcurrency, func(message *rocket.MessageView) {
			id := string(message.GetBody())
			ackCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			err := consumer.Ack(ackCtx, message)
			cancel()
			if err != nil && ctx.Err() == nil {
				worker.logger.Warn("outbox acknowledgement failed", "event_id", id, "error", err)
			}
		})
	}
	return nil
}

var errAttemptRecorded = errors.New("merchant delivery attempt persisted")

func (worker *Worker) consumeBatch(ctx context.Context, store outbox, ids []string) error {
	claims, err := store.ClaimMessages(ctx, ids)
	if err != nil {
		return err
	}
	worker.stats.skipped.Add(uint64(len(ids) - len(claims)))
	return worker.deliverBatch(ctx, store, claims, false)
}

// Never hold SQL locks across HTTP. Bound a batch to two waves of four-second
// calls for MQ, one for recovery, below the twenty-second delivery lease.
func (worker *Worker) deliverBatch(ctx context.Context, store outbox, claims []pay.DeliveryClaim, recovery bool) error {
	if len(claims) == 0 {
		return nil
	}
	parallel := perPollConcurrency
	if recovery {
		parallel = recoveryBatch
	}
	var mu sync.Mutex
	var failures []pay.DeliveryClaim
	var successes []string
	eachBounded(ctx, claims, parallel, func(c pay.DeliveryClaim) {
		err := worker.deliver(ctx, c.Event)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			worker.logger.Warn("merchant notification failed", "event_id", c.Event.ID, "error", err)
			failures = append(failures, c)
		} else {
			successes = append(successes, c.Event.ID)
		}
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if len(successes) > 0 {
		if err := store.MarkDelivered(ctx, successes, claims[0].Token); err != nil {
			return err
		}
		if recovery {
			worker.stats.recovered.Add(uint64(len(successes)))
		} else {
			worker.stats.consumed.Add(uint64(len(successes)))
		}
	}
	for _, c := range failures {
		if err := store.RecordFailure(ctx, c); err != nil {
			return err
		}
		worker.stats.failed.Add(1)
	}
	if len(failures) > 0 {
		return errAttemptRecorded
	}
	return nil
}

func waitFor(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
