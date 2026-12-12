package pay

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Notifications are recoverable from MySQL even if a broker message is lost
// or a publisher stops between reserving and sending it.
const dispatchLease = 45 * time.Second
const deliveryLease = 20 * time.Second
const recoveryGrace = 20 * time.Second

var ErrDeliveryLeaseLost = errors.New("notification delivery lease lost")

type DeliveryClaim struct {
	Event Event
	Token string
}

func (store *MySQL) ReservePublications(ctx context.Context, limit int) ([]string, error) {
	var ids []string
	now := time.Now().UTC()
	err := store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		due := dueEvents(tx.Model(&outboxEvent{}), now, limit).
			Where("dispatch_after <= ? AND (claim_until IS NULL OR claim_until <= ?)", now, now).
			Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
		if err := due.Pluck("id", &ids).Error; err != nil || len(ids) == 0 {
			return err
		}
		return tx.Model(&outboxEvent{}).Where("id IN ?", ids).
			Update("dispatch_after", now.Add(dispatchLease)).Error
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	return ids, err
}

// ClaimOverdue locks only the rows this replica can take now. Commit before
// calling the merchant. A batch shares a nonce, always checked together with ID.
func (store *MySQL) ClaimOverdue(ctx context.Context, limit int) ([]DeliveryClaim, error) {
	return store.claimBatch(ctx, nil, limit)
}

func (store *MySQL) ClaimMessages(ctx context.Context, ids []string) ([]DeliveryClaim, error) {
	return store.claimBatch(ctx, ids, len(ids))
}

func (store *MySQL) claimBatch(ctx context.Context, messages []string, limit int) ([]DeliveryClaim, error) {
	if limit <= 0 {
		return nil, nil
	}
	var claims []DeliveryClaim
	err := store.mutate(ctx, func(tx records) error {
		claims = nil
		db := tx.(sqlRecords).db
		now := time.Now().UTC()
		var rows []outboxEvent
		query := db.Model(&outboxEvent{}).Where("(claim_until IS NULL OR claim_until <= ?)", now)
		if messages == nil {
			query = dueEvents(query, now.Add(-recoveryGrace), limit).Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
		} else {
			// Wait for competing transactions before deciding whether an MQ ID can be ACKed.
			query = query.Where("id IN ? AND delivered=0 AND exhausted=0 AND next_attempt<=?", messages, now).
				Order("id").Clauses(clause.Locking{Strength: "UPDATE"})
		}
		err := query.Find(&rows).Error
		if err != nil || len(rows) == 0 {
			return err
		}
		token, err := randomID("", 16)
		if err != nil {
			return err
		}
		ids := make([]string, len(rows))
		for i, r := range rows {
			ids[i] = r.ID
			claims = append(claims, DeliveryClaim{Event: r.Event, Token: token})
		}
		return db.Model(&outboxEvent{}).Where("id IN ?", ids).Updates(map[string]any{
			"claim_token": token, "claim_until": time.Now().UTC().Add(deliveryLease),
		}).Error
	})
	if err != nil {
		return nil, err
	}
	return claims, nil
}

// MarkDelivered persists the successful subset of a single claim batch.
// The ID and nonce guard every row against completion by an expired owner.
func (store *MySQL) MarkDelivered(ctx context.Context, ids []string, token string) error {
	if len(ids) == 0 {
		return nil
	}
	if token == "" {
		return ErrDeliveryLeaseLost
	}
	result := store.db.WithContext(ctx).Model(&outboxEvent{}).
		Where("id IN ? AND claim_token = ? AND delivered = ?", ids, token, false).
		Updates(map[string]any{"attempts": gorm.Expr("attempts + 1"), "delivered": true,
			"claim_token": "", "claim_until": nil})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != int64(len(ids)) {
		return ErrDeliveryLeaseLost
	}
	return nil
}

func (store *MySQL) RecordFailure(ctx context.Context, claim DeliveryClaim) error {
	if claim.Token == "" {
		return ErrDeliveryLeaseLost
	}
	return store.mutate(ctx, func(tx records) error {
		r := tx.(sqlRecords)
		row, err := findOne[outboxEvent](r.lock(), "id = ?", claim.Event.ID)
		if err != nil {
			return err
		}
		if row.ClaimToken != claim.Token {
			return ErrDeliveryLeaseLost
		}
		return r.saveDelivery(deliveryResult(row.delivery(), false, time.Now().UTC()))
	})
}

// OutboxDepth reads the shared queue. Age is measured from the next eligible
// attempt, not the original order time. Backoff is not counted as lag.
func (store *MySQL) OutboxDepth(ctx context.Context) (pending, exhausted, lag int64, err error) {
	err = store.db.WithContext(ctx).Raw(`
 SELECT COUNT(CASE WHEN exhausted=0 THEN 1 END),
 COUNT(CASE WHEN exhausted=1 THEN 1 END),
 COALESCE(GREATEST(0,TIMESTAMPDIFF(SECOND,MIN(CASE WHEN exhausted=0 THEN next_attempt END),UTC_TIMESTAMP())),0)
 FROM outbox_events WHERE delivered=0`).Row().Scan(&pending, &exhausted, &lag)
	return
}
