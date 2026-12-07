package subscription

import (
	"context"
	"log/slog"
	"time"

	"task-manager-api/internal/events"
)

type Repository interface {
	Find(ctx context.Context, userID int64) (Subscription, error)
	Subscribe(ctx context.Context, userID, accountID int64, plan Plan, now time.Time, period time.Duration) (Subscription, error)
	Cancel(ctx context.Context, userID int64) (Subscription, error)
	RenewDue(ctx context.Context, plan Plan, now time.Time, period time.Duration) ([]Renewal, error)
}

type Notifier interface {
	Publish(userID int64, e events.Event)
}

type Service struct {
	repo     Repository
	notifier Notifier
	period   time.Duration // 30 days in production, minutes for a demo
}

func NewService(repo Repository, notifier Notifier, period time.Duration) *Service {
	return &Service{repo: repo, notifier: notifier, period: period}
}

func (s *Service) Get(ctx context.Context, userID int64) (Subscription, error) {
	return s.repo.Find(ctx, userID)
}

func (s *Service) Subscribe(ctx context.Context, userID, accountID int64) (Subscription, error) {
	return s.repo.Subscribe(ctx, userID, accountID, Pro, time.Now(), s.period)
}

func (s *Service) Cancel(ctx context.Context, userID int64) (Subscription, error) {
	return s.repo.Cancel(ctx, userID)
}

// RenewDue charges what is due and tells each user's open tabs what happened.
func (s *Service) RenewDue(ctx context.Context) error {
	renewals, err := s.repo.RenewDue(ctx, Pro, time.Now(), s.period)
	if err != nil {
		return err
	}
	// Publish only after commit: never announce money that a rollback took back.
	for _, r := range renewals {
		name := "subscription_renewed"
		if !r.Charged {
			name = "subscription_past_due"
		}
		s.notifier.Publish(r.UserID, events.Event{Name: name, Data: map[string]any{
			"account_id":         r.AccountID,
			"amount":             Pro.Price,
			"currency":           Pro.Currency,
			"current_period_end": r.CurrentPeriodEnd,
		}})
	}
	return nil
}

// Run is the renewal worker. It blocks until ctx is canceled, so start it with `go`.
func (s *Service) Run(ctx context.Context, every time.Duration, logger *slog.Logger) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()

	for {
		if err := s.RenewDue(ctx); err != nil && ctx.Err() == nil {
			logger.Error("renew subscriptions", "error", err)
		}
		select {
		case <-ctx.Done():
			logger.Info("subscription worker stopped")
			return
		case <-ticker.C:
		}
	}
}
