package idempotency

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Store struct {
	db *pgxpool.Pool
}

func NewStore(db *pgxpool.Pool) *Store {
	return &Store{db: db}
}

type record struct {
	requestHash string
	statusCode  *int // nil = the first request is still in progress
	body        []byte
}

// claim tries to take the key. owned=true means this request is the first one and must run.
// Otherwise it returns what is stored for the key.
func (s *Store) claim(ctx context.Context, userID int64, key, requestHash string) (owned bool, rec record, err error) {
	// The primary key makes this atomic: of two concurrent requests only one INSERT wins.
	tag, err := s.db.Exec(ctx, `
		INSERT INTO idempotency_keys (user_id, key, request_hash)
		VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING`, userID, key, requestHash)
	if err != nil {
		return false, record{}, fmt.Errorf("insert idempotency key: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return true, record{}, nil
	}

	err = s.db.QueryRow(ctx, `
		SELECT request_hash, status_code, response_body
		FROM idempotency_keys WHERE user_id = $1 AND key = $2`, userID, key).
		Scan(&rec.requestHash, &rec.statusCode, &rec.body)
	if errors.Is(err, pgx.ErrNoRows) {
		// The owner failed and released the key a moment ago: report "in progress", the client retries.
		return false, record{requestHash: requestHash}, nil
	}
	if err != nil {
		return false, record{}, fmt.Errorf("select idempotency key: %w", err)
	}
	return false, rec, nil
}

func (s *Store) save(ctx context.Context, userID int64, key string, statusCode int, body []byte) error {
	_, err := s.db.Exec(ctx, `
		UPDATE idempotency_keys SET status_code = $3, response_body = $4
		WHERE user_id = $1 AND key = $2`, userID, key, statusCode, body)
	if err != nil {
		return fmt.Errorf("save idempotency response: %w", err)
	}
	return nil
}

// release deletes the key so the client can retry the same request.
func (s *Store) release(ctx context.Context, userID int64, key string) error {
	_, err := s.db.Exec(ctx, `DELETE FROM idempotency_keys WHERE user_id = $1 AND key = $2`, userID, key)
	if err != nil {
		return fmt.Errorf("release idempotency key: %w", err)
	}
	return nil
}
