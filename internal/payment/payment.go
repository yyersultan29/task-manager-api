package payment

import (
	"errors"
	"time"
)

// Account balance is stored in minor units (tiyn, cents) to avoid float rounding.
type Account struct {
	ID        int64
	UserID    int64
	Balance   int64
	Currency  string
	CreatedAt time.Time
}

// Payment is a top-up of an account through the bank.
type Payment struct {
	ID            int64
	AccountID     int64
	Amount        int64
	Currency      string
	Status        string
	BankPaymentID *string // nil until the bank answers
	CreatedAt     time.Time
}

// Must match the CHECK constraint in migration 000006.
const (
	StatusPending = "pending"
	StatusPaid    = "paid"
	StatusFailed  = "failed"
)

var (
	ErrAccountNotFound   = errors.New("account not found")
	ErrInsufficientFunds = errors.New("insufficient funds")
	ErrCurrencyMismatch  = errors.New("accounts have different currencies")
	ErrInvalidCurrency   = errors.New("unsupported currency")
	ErrInvalidAmount     = errors.New("amount must be greater than 0")
	ErrSameAccount       = errors.New("cannot transfer to the same account")
	ErrPaymentNotFound   = errors.New("payment not found")
	ErrBankUnavailable   = errors.New("bank is unavailable, try again later")
	ErrInvalidWebhook    = errors.New("invalid webhook event")
	ErrWebhookMismatch   = errors.New("webhook does not match the payment")
)

// Must match the CHECK constraint in migration 000005.
var supportedCurrencies = map[string]bool{"KZT": true, "USD": true}
