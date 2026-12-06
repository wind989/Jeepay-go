package pay

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

type Status string

const (
	Pending         Status = "PENDING"
	Paid            Status = "PAID"
	Closed          Status = "CLOSED"
	Refunded        Status = "REFUNDED"
	RefundSucceeded Status = "SUCCEEDED"
	RefundFailed    Status = "FAILED"
)

const MaxAmount int64 = 999_999_999_999

var (
	ErrInvalid  = errors.New("invalid input")
	ErrNotFound = errors.New("record not found")
	ErrConflict = errors.New("request conflicts with an existing record")
	ErrState    = errors.New("operation is invalid in the current state")
)

type Merchant struct {
	ID        string    `json:"mchNo" gorm:"size:64;primaryKey"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"createdAt"`
}

type App struct {
	ID         string    `json:"appId" gorm:"size:64;primaryKey"`
	MerchantID string    `json:"mchNo" gorm:"size:64;index;not null"`
	Name       string    `json:"name"`
	Secret     string    `json:"secret"`
	Notify     bool      `json:"notify"`
	CreatedAt  time.Time `json:"createdAt"`
}

type Order struct {
	ID              string    `json:"payOrderId" gorm:"size:64;primaryKey"`
	MerchantID      string    `json:"mchNo" gorm:"size:64;not null"`
	AppID           string    `json:"appId" gorm:"size:64;not null;uniqueIndex:uq_order_number,priority:1"`
	MerchantOrderNo string    `json:"mchOrderNo" gorm:"size:64;not null;uniqueIndex:uq_order_number,priority:2"`
	Amount          int64     `json:"amount"`
	Currency        string    `json:"currency"`
	Subject         string    `json:"subject"`
	WayCode         string    `json:"wayCode"`
	ChannelOrderID  string    `json:"channelOrderId"`
	Status          Status    `json:"status"`
	RefundedAmount  int64     `json:"refundedAmount"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

type CreateOrder struct {
	MerchantOrderNo string `json:"mchOrderNo"`
	Amount          int64  `json:"amount"`
	Currency        string `json:"currency"`
	Subject         string `json:"subject"`
	WayCode         string `json:"wayCode"`
}

type Refund struct {
	ID               string    `json:"refundOrderId" gorm:"size:64;primaryKey"`
	OrderID          string    `json:"payOrderId" gorm:"size:64;not null;index:idx_refund_reservation,priority:1"`
	AppID            string    `json:"appId" gorm:"size:64;not null;uniqueIndex:uq_refund_number,priority:1"`
	MerchantRefundNo string    `json:"mchRefundNo" gorm:"size:64;not null;uniqueIndex:uq_refund_number,priority:2"`
	Amount           int64     `json:"refundAmount"`
	Reason           string    `json:"reason"`
	Status           Status    `json:"status" gorm:"size:16;not null;index:idx_refund_reservation,priority:2"`
	CreatedAt        time.Time `json:"createdAt"`
	UpdatedAt        time.Time `json:"updatedAt"`
}

type CreateRefund struct {
	OrderID          string `json:"payOrderId"`
	MerchantRefundNo string `json:"mchRefundNo"`
	Amount           int64  `json:"refundAmount"`
	Reason           string `json:"reason"`
}

type ChannelPayment struct {
	OrderID        string `json:"payOrderId"`
	ChannelOrderID string `json:"channelOrderId"`
	Amount         int64  `json:"amount"`
	Currency       string `json:"currency"`
}

type ChannelRefund struct {
	RefundID  string `json:"refundOrderId"`
	Amount    int64  `json:"refundAmount"`
	Succeeded bool   `json:"succeeded"`
}

type Event struct {
	ID        string    `json:"eventId"`
	Type      string    `json:"eventType"`
	AppID     string    `json:"appId"`
	Order     *Order    `json:"order,omitempty"`
	Refund    *Refund   `json:"refund,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

type Delivery struct {
	Event       Event     `json:"event"`
	Attempts    int       `json:"attempts"`
	NextAttempt time.Time `json:"nextAttempt"`
	Delivered   bool      `json:"delivered"`
	Exhausted   bool      `json:"exhausted"`
}

func ValidID(value string) bool {
	if len(value) == 0 || len(value) > 64 {
		return false
	}
	for _, c := range value {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' ||
			c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func ValidateAmount(amount int64) error {
	if amount <= 0 || amount > MaxAmount {
		return fmt.Errorf("%w: amount must be between 1 and %d fen", ErrInvalid, MaxAmount)
	}
	return nil
}

func validName(value string) bool {
	return strings.TrimSpace(value) != "" && len(value) <= 180
}
