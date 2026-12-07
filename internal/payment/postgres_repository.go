package payment

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type PostgresRepository struct {
	db *pgxpool.Pool
}

func NewPostgresRepository(db *pgxpool.Pool) *PostgresRepository {
	return &PostgresRepository{db: db}
}

func (r *PostgresRepository) CreateAccount(ctx context.Context, userID int64, currency string) (Account, error) {
	var a Account
	err := r.db.QueryRow(ctx, `
		INSERT INTO accounts (user_id, currency)
		VALUES ($1, $2)
		RETURNING id, user_id, balance, currency, created_at`, userID, currency).
		Scan(&a.ID, &a.UserID, &a.Balance, &a.Currency, &a.CreatedAt)
	if err != nil {
		return Account{}, fmt.Errorf("insert account: %w", err)
	}
	return a, nil
}

func (r *PostgresRepository) FindAccountByID(ctx context.Context, id int64) (Account, error) {
	var a Account
	err := r.db.QueryRow(ctx, `
		SELECT id, user_id, balance, currency, created_at
		FROM accounts WHERE id = $1`, id).
		Scan(&a.ID, &a.UserID, &a.Balance, &a.Currency, &a.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Account{}, ErrAccountNotFound
	}
	if err != nil {
		return Account{}, fmt.Errorf("find account %d: %w", id, err)
	}
	return a, nil
}

func (r *PostgresRepository) ListAccounts(ctx context.Context, userID int64) ([]Account, error) {
	rows, err := r.db.Query(ctx, `
		SELECT id, user_id, balance, currency, created_at
		FROM accounts WHERE user_id = $1 ORDER BY id`, userID)
	if err != nil {
		return nil, fmt.Errorf("list accounts: %w", err)
	}
	accounts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Account])
	if err != nil {
		return nil, fmt.Errorf("scan accounts: %w", err)
	}
	return accounts, nil
}

// Transfer moves amount (in minor units, e.g. tiyn) from one account to another atomically.
// Amount and from != to are validated by the caller (service layer) and by DB constraints.
func (r *PostgresRepository) Transfer(ctx context.Context, fromID, toID, amount int64) error {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transfer: %w", err)
	}
	defer tx.Rollback(ctx) // no-op after Commit

	// Always touch rows in id order: A→B and B→A running at once would deadlock otherwise.
	first, second := fromID, toID
	if toID < fromID {
		first, second = toID, fromID
	}
	delta := map[int64]int64{fromID: -amount, toID: amount}

	firstCurrency, err := addBalance(ctx, tx, first, delta[first])
	if err != nil {
		return err
	}
	secondCurrency, err := addBalance(ctx, tx, second, delta[second])
	if err != nil {
		return err
	}
	if firstCurrency != secondCurrency {
		return ErrCurrencyMismatch // deferred Rollback undoes both updates
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO transfers (from_account_id, to_account_id, amount)
		VALUES ($1, $2, $3)`, fromID, toID, amount)
	if err != nil {
		return fmt.Errorf("insert transfer: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit transfer: %w", err)
	}
	return nil
}

// addBalance changes the balance atomically in SQL (no read-modify-write in Go)
// and returns the account currency.
func addBalance(ctx context.Context, tx pgx.Tx, accountID, delta int64) (string, error) {
	var currency string
	err := tx.QueryRow(ctx, `
		UPDATE accounts SET balance = balance + $2
		WHERE id = $1
		RETURNING currency`, accountID, delta).Scan(&currency)

	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", ErrAccountNotFound
	case errors.As(err, &pgErr) && pgErr.Code == "23514" && pgErr.ConstraintName == "accounts_balance_check":
		return "", ErrInsufficientFunds
	case err != nil:
		return "", fmt.Errorf("update balance of account %d: %w", accountID, err)
	}
	return currency, nil
}

func (r *PostgresRepository) CreatePayment(ctx context.Context, accountID, amount int64, currency string) (Payment, error) {
	var p Payment
	err := r.db.QueryRow(ctx, `
		INSERT INTO payments (account_id, amount, currency)
		VALUES ($1, $2, $3)
		RETURNING id, account_id, amount, currency, status, bank_payment_id, created_at`,
		accountID, amount, currency).
		Scan(&p.ID, &p.AccountID, &p.Amount, &p.Currency, &p.Status, &p.BankPaymentID, &p.CreatedAt)
	if err != nil {
		return Payment{}, fmt.Errorf("insert payment: %w", err)
	}
	return p, nil
}

func (r *PostgresRepository) FindPaymentByID(ctx context.Context, id int64) (Payment, error) {
	var p Payment
	err := r.db.QueryRow(ctx, `
		SELECT id, account_id, amount, currency, status, bank_payment_id, created_at
		FROM payments WHERE id = $1`, id).
		Scan(&p.ID, &p.AccountID, &p.Amount, &p.Currency, &p.Status, &p.BankPaymentID, &p.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Payment{}, ErrPaymentNotFound
	}
	if err != nil {
		return Payment{}, fmt.Errorf("select payment: %w", err)
	}
	return p, nil
}

// SetBankPaymentID keeps the first value: the webhook may have saved it already.
func (r *PostgresRepository) SetBankPaymentID(ctx context.Context, id int64, bankPaymentID string) error {
	_, err := r.db.Exec(ctx, `
		UPDATE payments SET bank_payment_id = COALESCE(bank_payment_id, $2), updated_at = now()
		WHERE id = $1`, id, bankPaymentID)
	if err != nil {
		return fmt.Errorf("set bank payment id: %w", err)
	}
	return nil
}

// ApplyPaymentResult moves a pending payment to its final status and, if paid,
// credits the account, in one transaction. Returns applied=false when the payment
// was already final: that is a duplicate webhook, and the money must not move again.
func (r *PostgresRepository) ApplyPaymentResult(ctx context.Context, id int64, bankPaymentID, status string) (bool, error) {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)

	// WHERE status = 'pending' is the idempotency guard. A concurrent duplicate
	// waits for this row lock, then sees 'paid' and matches 0 rows.
	var accountID, amount int64
	err = tx.QueryRow(ctx, `
		UPDATE payments
		SET status = $2, bank_payment_id = COALESCE(bank_payment_id, $3), updated_at = now()
		WHERE id = $1 AND status = 'pending'
		RETURNING account_id, amount`, id, status, bankPaymentID).
		Scan(&accountID, &amount)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("update payment: %w", err)
	}

	if status == StatusPaid {
		if _, err := addBalance(ctx, tx, accountID, amount); err != nil {
			return false, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return true, nil
}
