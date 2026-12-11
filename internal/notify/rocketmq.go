package notify

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	rocket "github.com/apache/rocketmq-clients/golang/v5"
	"github.com/apache/rocketmq-clients/golang/v5/credentials"
	v2 "github.com/apache/rocketmq-clients/golang/v5/protocol/v2"

	"jeepay-go/internal/pay"
)

type RocketMQ struct {
	Endpoint  string
	Topic     string
	Group     string
	AccessKey string
	SecretKey string
}

type outbox interface {
	ReservePublications(context.Context, int) ([]string, error)
	OverdueDeliveries(context.Context, int) ([]string, error)
	ClaimDelivery(context.Context, string, bool) (pay.DeliveryClaim, error)
	CompleteDelivery(context.Context, pay.DeliveryClaim, bool) error
}

// RunRocketMQ leaves durable delivery state in MySQL. RocketMQ carries the
// event ID only. Retrying a publish or a lost ACK cannot create a new event ID.
func (worker *Worker) RunRocketMQ(ctx context.Context, store outbox, config RocketMQ) {
	defer worker.client.CloseIdleConnections()
	var tasks sync.WaitGroup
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
		ids, err := store.OverdueDeliveries(ctx, 8)
		if err != nil && ctx.Err() == nil {
			worker.logger.Warn("scan overdue outbox events", "error", err)
		}
		for _, id := range ids {
			if err := worker.deliverOutboxEvent(ctx, store, id, true); err != nil && ctx.Err() == nil {
				worker.logger.Warn("deliver overdue outbox event", "event_id", id, "error", err)
			}
		}
		if !waitFor(ctx, time.Second) {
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
		ids, err := store.ReservePublications(ctx, 8)
		if err != nil {
			return err
		}
		for _, id := range ids {
			message := &rocket.Message{Topic: config.Topic, Body: []byte(id)}
			message.SetKeys(id)
			sendCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			_, err := producer.Send(sendCtx, message)
			cancel()
			if err != nil && ctx.Err() == nil {
				worker.logger.Warn("outbox publish failed; event will be retried", "event_id", id, "error", err)
			}
		}
		if !waitFor(ctx, time.Second) {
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
	for ctx.Err() == nil {
		// Use an explicit poll deadline so a long-poll timeout can be
		// distinguished from a broker connection failure.
		pollCtx, cancel := context.WithTimeout(ctx, 7*time.Second)
		messages, err := consumer.Receive(pollCtx, 4, time.Minute)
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
		for _, message := range messages {
			id := string(message.GetBody())
			if err := worker.deliverOutboxEvent(ctx, store, id, false); err != nil {
				if ctx.Err() == nil {
					worker.logger.Warn("outbox message not acknowledged", "event_id", id, "error", err)
				}
				continue
			}
			ackCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			err := consumer.Ack(ackCtx, message)
			cancel()
			if err != nil && ctx.Err() == nil {
				worker.logger.Warn("outbox acknowledgement failed", "event_id", id, "error", err)
			}
		}
	}
	return nil
}

func (worker *Worker) deliverOutboxEvent(ctx context.Context, store outbox, id string, overdue bool) error {
	if !pay.ValidID(id) {
		worker.logger.Warn("discard invalid outbox message")
		return nil
	}
	claim, err := store.ClaimDelivery(ctx, id, overdue)
	if errors.Is(err, pay.ErrNotFound) {
		worker.logger.Warn("discard unknown outbox event", "event_id", id)
		return nil
	}
	if err != nil || claim.Token == "" {
		return err
	}
	err = worker.deliver(ctx, claim.Event)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		worker.logger.Warn("merchant notification failed", "event_id", id, "error", err)
	}
	if completeErr := store.CompleteDelivery(ctx, claim, err == nil); completeErr != nil {
		return fmt.Errorf("persist delivery result: %w", completeErr)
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
