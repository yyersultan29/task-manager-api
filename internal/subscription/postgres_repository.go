package subscription

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"task-manager-api/internal/payment"
)

type PostgresRepository struct {
	db *pgxpool.Pool
}

func NewPostgresRepository(db *pgxpool.Pool) *PostgresRepository {
	return &PostgresRepository{db: db}
}

const columns = `id, user_id, account_id, status, current_period_end`

func scan(row pgx.Row) (Subscription, error) {
	var s Subscription
	err := row.Scan(&s.ID, &s.UserID, &s.AccountID, &s.Status, &s.CurrentPeriodEnd)
	if errors.Is(err, pgx.ErrNoRows) {
		return Subscription{}, ErrNotFound
	}
	return s, err
}

func (r *PostgresRepository) Find(ctx context.Context, userID int64) (Subscription, error) {
	s, err := scan(r.db.QueryRow(ctx, `SELECT `+columns+` FROM subscriptions WHERE user_id = $1`, userID))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Subscription{}, fmt.Errorf("find subscription: %w", err)
	}
	return s, err
}

func (r *PostgresRepository) Subscribe(ctx context.Context, userID, accountID int64, plan Plan, now time.Time, period time.Duration) (Subscription, error) {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return Subscription{}, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	// A first subscribe has no row to lock, so two parallel requests would both charge.
	// Insert an expired placeholder first: the second request waits on the UNIQUE(user_id) until we commit.
	_, err = tx.Exec(ctx, `
		INSERT INTO subscriptions (user_id, account_id, status, current_period_end)
		VALUES ($1, $2, 'canceled', $3)
		ON CONFLICT (user_id) DO NOTHING`, userID, accountID, now)
	if err != nil {
		return Subscription{}, fmt.Errorf("insert subscription: %w", err)
	}
	sub, err := scan(tx.QueryRow(ctx, `SELECT `+columns+` FROM subscriptions WHERE user_id = $1 FOR UPDATE`, userID))
	if err != nil {
		return Subscription{}, fmt.Errorf("lock subscription: %w", err)
	}

	switch {
	case sub.Status == StatusActive:
		return Subscription{}, ErrAlreadyActive
	case sub.HasAccess(now):
		// Canceled, but the period is paid: resume without charging again.
		sub, err = scan(tx.QueryRow(ctx, `
			UPDATE subscriptions SET status = 'active', updated_at = now()
			WHERE id = $1 RETURNING `+columns, sub.ID))
	default:
		sub.AccountID = accountID
		sub, err = charge(ctx, tx, sub, plan, now.Add(period))
	}
	if err != nil {
		return Subscription{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return Subscription{}, fmt.Errorf("commit: %w", err)
	}
	return sub, nil
}

func (r *PostgresRepository) Cancel(ctx context.Context, userID int64) (Subscription, error) {
	s, err := scan(r.db.QueryRow(ctx, `
		UPDATE subscriptions SET status = 'canceled', updated_at = now()
		WHERE user_id = $1 AND status IN ('active', 'past_due')
		RETURNING `+columns, userID))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Subscription{}, fmt.Errorf("cancel subscription: %w", err)
	}
	return s, err
}

// RenewDue charges every subscription whose period ended, in one transaction.
// FOR UPDATE SKIP LOCKED: a second API instance running the same worker takes other rows instead of waiting.
// shortcut: up to 100 per tick and past_due is retried every tick forever; add a retry schedule
// (e.g. 3 tries over a week, then cancel) before real users.
func (r *PostgresRepository) RenewDue(ctx context.Context, plan Plan, now time.Time, period time.Duration) ([]Renewal, error) {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, `
		SELECT `+columns+` FROM subscriptions
		WHERE status IN ('active', 'past_due') AND current_period_end <= $1
		ORDER BY status = 'past_due', current_period_end -- on-time renewals first
		LIMIT 100
		FOR UPDATE SKIP LOCKED`, now)
	if err != nil {
		return nil, fmt.Errorf("select due: %w", err)
	}
	due, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Subscription, error) { return scan(row) })
	if err != nil {
		return nil, fmt.Errorf("scan due: %w", err)
	}

	var out []Renewal
	for _, sub := range due {
		// Keep the billing day; after a long past_due start a fresh period instead of charging for missed ones.
		end := sub.CurrentPeriodEnd.Add(period)
		if !end.After(now) {
			end = now.Add(period)
		}

		renewed, err := charge(ctx, tx, sub, plan, end)
		switch {
		case err == nil:
			out = append(out, Renewal{Subscription: renewed, Charged: true})
		case errors.Is(err, payment.ErrInsufficientFunds), errors.Is(err, payment.ErrAccountNotFound),
			errors.Is(err, payment.ErrCurrencyMismatch):
			if sub.Status == StatusPastDue {
				continue // already told the user
			}
			if _, err := tx.Exec(ctx, `UPDATE subscriptions SET status = 'past_due', updated_at = now() WHERE id = $1`, sub.ID); err != nil {
				return nil, fmt.Errorf("mark past_due: %w", err)
			}
			sub.Status = StatusPastDue
			out = append(out, Renewal{Subscription: sub, Charged: false})
		default:
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return out, nil
}

// charge takes plan.Price from sub.AccountID, records the charge and makes the subscription active until periodEnd.
// It checks the balance itself instead of relying on the CHECK constraint: a failed statement
// would abort the whole transaction, and RenewDue must go on with the other subscriptions.
func charge(ctx context.Context, tx pgx.Tx, sub Subscription, plan Plan, periodEnd time.Time) (Subscription, error) {
	var currency string
	var balance int64
	err := tx.QueryRow(ctx, `
		SELECT currency, balance FROM accounts
		WHERE id = $1 AND user_id = $2
		FOR UPDATE`, sub.AccountID, sub.UserID).Scan(&currency, &balance)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Subscription{}, payment.ErrAccountNotFound
	case err != nil:
		return Subscription{}, fmt.Errorf("lock account: %w", err)
	case currency != plan.Currency:
		return Subscription{}, payment.ErrCurrencyMismatch
	case balance < plan.Price:
		return Subscription{}, payment.ErrInsufficientFunds
	}

	if _, err := tx.Exec(ctx, `UPDATE accounts SET balance = balance - $2 WHERE id = $1`, sub.AccountID, plan.Price); err != nil {
		return Subscription{}, fmt.Errorf("debit account: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO subscription_charges (subscription_id, account_id, amount, period_end)
		VALUES ($1, $2, $3, $4)`, sub.ID, sub.AccountID, plan.Price, periodEnd); err != nil {
		return Subscription{}, fmt.Errorf("insert charge: %w", err)
	}
	renewed, err := scan(tx.QueryRow(ctx, `
		UPDATE subscriptions
		SET account_id = $2, status = 'active', current_period_end = $3, updated_at = now()
		WHERE id = $1 RETURNING `+columns, sub.ID, sub.AccountID, periodEnd))
	if err != nil {
		return Subscription{}, fmt.Errorf("activate subscription: %w", err)
	}
	return renewed, nil
}
