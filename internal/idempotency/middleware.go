// Package idempotency makes POST requests safe to retry: the same Idempotency-Key
// returns the stored response instead of running the operation again.
package idempotency

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"task-manager-api/internal/auth"
	"task-manager-api/internal/httputil"
)

const Header = "Idempotency-Key"

// Middleware must run after authMiddleware: keys are stored per user.
// shortcut: keys are kept forever, add a job deleting keys older than 24h when the table grows.
func Middleware(store *Store, logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.Header.Get(Header)
			if key == "" || len(key) > 255 {
				httputil.WriteError(w, http.StatusBadRequest, Header+" header is required (max 255 chars)")
				return
			}
			userID, ok := auth.UserIDFromContext(r.Context())
			if !ok {
				httputil.WriteError(w, http.StatusUnauthorized, "unauthorized")
				return
			}

			// Read the body to hash it, then put it back for the handler.
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				httputil.WriteError(w, http.StatusRequestEntityTooLarge, "request body too large")
				return
			}
			if err != nil {
				httputil.WriteError(w, http.StatusBadRequest, "could not read body")
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			sum := sha256.Sum256(append([]byte(r.Method+" "+r.URL.Path+"\n"), body...))
			requestHash := hex.EncodeToString(sum[:])

			owned, rec, err := store.claim(r.Context(), userID, key, requestHash)
			if err != nil {
				logger.Error("idempotency claim failed", "error", err)
				httputil.WriteError(w, http.StatusInternalServerError, "internal server error")
				return
			}
			if !owned {
				switch {
				case rec.requestHash != requestHash:
					// Same key, different body: a client bug, never silently replay the wrong answer.
					httputil.WriteError(w, http.StatusUnprocessableEntity, Header+" was already used with a different request")
				case rec.statusCode == nil:
					httputil.WriteError(w, http.StatusConflict, "a request with this "+Header+" is still in progress")
				default:
					if len(rec.body) > 0 {
						w.Header().Set("Content-Type", "application/json")
					}
					w.Header().Set("Idempotent-Replayed", "true")
					w.WriteHeader(*rec.statusCode)
					w.Write(rec.body)
				}
				return
			}

			rw := &recorder{ResponseWriter: w, status: http.StatusOK}
			defer func() {
				p := recover()
				// The request ctx may already be cancelled (timeout, client left), but the key must be finalized.
				ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
				defer cancel()

				var err error
				if p != nil || rw.status >= 500 {
					// Server failure: nothing reliable to replay, let the client retry with the same key.
					err = store.release(ctx, userID, key)
				} else {
					// 2xx and 4xx are final answers: 422 "insufficient funds" replays as 422.
					err = store.save(ctx, userID, key, rw.status, rw.body.Bytes())
				}
				if err != nil {
					logger.Error("idempotency finalize failed", "error", err)
				}
				if p != nil {
					panic(p) // let recoverMiddleware handle it as before
				}
			}()
			next.ServeHTTP(rw, r)
		})
	}
}

// recorder passes the response through and keeps a copy to store it.
type recorder struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (r *recorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (r *recorder) Write(b []byte) (int, error) {
	r.body.Write(b)
	return r.ResponseWriter.Write(b)
}
