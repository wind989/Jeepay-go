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

// OverdueDeliveries allows time for broker delivery before making an event
// eligible for direct recovery through the same delivery lease.
func (store *MySQL) OverdueDeliveries(ctx context.Context, limit int) ([]string, error) {
	now := time.Now().UTC()
	var ids []string
	err := dueEvents(store.db.WithContext(ctx).Model(&outboxEvent{}), now.Add(-recoveryGrace), limit).
		Where("(claim_until IS NULL OR claim_until <= ?)", now).Pluck("id", &ids).Error
	return ids, err
}

func (store *MySQL) ClaimDelivery(ctx context.Context, id string, overdue bool) (DeliveryClaim, error) {
	var claim DeliveryClaim
	err := store.mutate(ctx, func(tx records) error {
		claim = DeliveryClaim{}
		r := tx.(sqlRecords)
		row, err := findOne[outboxEvent](r.lock(), "id = ?", id)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		cutoff := now
		if overdue {
			cutoff = now.Add(-recoveryGrace)
		}
		if row.Delivered || row.Exhausted || row.NextAttempt.After(cutoff) ||
			(row.ClaimUntil != nil && row.ClaimUntil.After(now)) {
			return nil
		}
		token, err := randomID("", 16)
		if err != nil {
			return err
		}
		claim = DeliveryClaim{Event: row.Event, Token: token}
		return r.db.Model(&outboxEvent{}).Where("id = ?", id).Updates(map[string]any{
			"claim_token": token, "claim_until": now.Add(deliveryLease),
		}).Error
	})
	return claim, err
}

func (store *MySQL) CompleteDelivery(ctx context.Context, claim DeliveryClaim, sent bool) error {
	return store.mutate(ctx, func(tx records) error {
		r := tx.(sqlRecords)
		row, err := findOne[outboxEvent](r.lock(), "id = ?", claim.Event.ID)
		if err != nil {
			return err
		}
		if claim.Token == "" || row.ClaimToken != claim.Token {
			return ErrDeliveryLeaseLost
		}
		return r.saveDelivery(deliveryResult(row.delivery(), sent, time.Now().UTC()))
	})
}
