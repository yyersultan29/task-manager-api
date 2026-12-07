// Package subscription is the paid Pro plan: subscribe, cancel at period end,
// and a background worker that renews it from the user's account.
package subscription

import (
	"errors"
	"time"
)

type Plan struct {
	Code     string
	Name     string
	Price    int64 // minor units: 200000 = 2000.00 KZT
	Currency string
}

// Pro is the only plan.
// shortcut: hardcoded, move to a plans table once there are several plans or prices change.
var Pro = Plan{Code: "pro", Name: "Pro", Price: 200000, Currency: "KZT"}

const (
	StatusActive   = "active"
	StatusPastDue  = "past_due" // renewal failed, the worker retries
	StatusCanceled = "canceled" // stays usable until CurrentPeriodEnd
)

type Subscription struct {
	ID               int64
	UserID           int64
	AccountID        int64
	Status           string
	CurrentPeriodEnd time.Time
}

// HasAccess: a canceled plan works until the end of the period the user already paid for.
func (s Subscription) HasAccess(now time.Time) bool {
	return s.Status == StatusActive || (s.Status == StatusCanceled && now.Before(s.CurrentPeriodEnd))
}

// Renewal is one subscription the worker handled; Charged=false means the payment failed.
type Renewal struct {
	Subscription
	Charged bool
}

var (
	ErrNotFound      = errors.New("subscription not found")
	ErrAlreadyActive = errors.New("subscription already active")
)
