package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"task-manager-api/internal/auth"
	"task-manager-api/internal/httputil"
	"time"
)

type statusResponseWriter struct {
	http.ResponseWriter
	status int
}

type contextKey string

const requestIDKey contextKey = "request_id"

func (w *statusResponseWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func loggingMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startedAt := time.Now()

		wrappedWriter := &statusResponseWriter{
			ResponseWriter: w,
			status:         http.StatusOK,
		}
		next.ServeHTTP(wrappedWriter, r)

		requestID, _ := r.Context().Value(requestIDKey).(string)
		logger.Info("request completed",
			"method", r.Method,
			"path", r.URL.Path,
			"status", wrappedWriter.status,
			"duration", time.Since(startedAt),
			"request_id", requestID,
		)
	})
}

func requestIDMiddleware(next http.Handler) http.Handler {

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID, err := generateRequestID()

		if err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, "could not create request id")
			return
		}
		w.Header().Set("X-Request-ID", requestID)

		ctx := context.WithValue(r.Context(), requestIDKey, requestID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func generateRequestID() (string, error) {
	b := make([]byte, 16)

	if _, err := rand.Read(b); err != nil {
		return "", err
	}

	return hex.EncodeToString(b), nil
}

func (app *app) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")

		scheme, accessToken, found := strings.Cut(authHeader, " ")
		if !found || scheme != "Bearer" || accessToken == "" {
			httputil.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}

		userID, err := app.tokenManager.Verify(accessToken)

		if err != nil {
			httputil.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		ctx := auth.WithUserID(r.Context(), userID)

		next.ServeHTTP(w, r.WithContext(ctx))

	})
}

func (app *app) rateLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {

		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}

		if !app.limiter.allow(host) {
			httputil.WriteError(w, http.StatusTooManyRequests, "too many requests")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func recoverMiddleware(logger *slog.Logger, next http.Handler) http.Handler {

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			recovered := recover()

			if recovered == nil {
				return
			}

			if recovered == http.ErrAbortHandler {
				panic(recovered)
			}

			requestID, _ := r.Context().Value(requestIDKey).(string)

			logger.Error("panic recovered",
				slog.Any("error", recovered),
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.String("request_id", requestID),
				slog.String("stack", string(debug.Stack())),
			)

			httputil.WriteError(w, http.StatusInternalServerError, "internal server error")

		}()
		next.ServeHTTP(w, r)
	})

}

type timeoutWriter struct {
	w        http.ResponseWriter
	mu       sync.Mutex
	wrote    bool
	timedOut bool
}

func (tw *timeoutWriter) Header() http.Header {
	return tw.w.Header()
}

func (tw *timeoutWriter) WriteHeader(statusCode int) {
	tw.mu.Lock()
	defer tw.mu.Unlock()

	if tw.timedOut || tw.wrote {
		return
	}

	tw.wrote = true
	tw.w.WriteHeader(statusCode)
}

func (tw *timeoutWriter) Write(b []byte) (int, error) {
	tw.mu.Lock()
	defer tw.mu.Unlock()

	if tw.timedOut {
		return 0, http.ErrHandlerTimeout
	}

	tw.wrote = true

	return tw.w.Write(b)
}

func timeoutMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()

		tw := &timeoutWriter{
			w: w,
		}

		done := make(chan struct{})

		go func() {
			defer close(done)

			next.ServeHTTP(tw, r.WithContext(ctx))
		}()

		select {
		case <-done:
		case <-ctx.Done():
		}

		tw.mu.Lock()
		defer tw.mu.Unlock()

		if ctx.Err() != nil {
			tw.timedOut = true
			if !tw.wrote {
				httputil.WriteError(w, http.StatusGatewayTimeout, "request timeout")
			}
		}
	})
}

// rate limiter for requests

type rateLimiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
}

func (r *rateLimiter) allow(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	reqDateList, ok := r.hits[key]

	if !ok {
		r.hits[key] = []time.Time{time.Now()}
		return true
	}

	var fresh []time.Time
	now := time.Now()
	for _, t := range reqDateList {
		if now.Sub(t) < time.Minute {
			fresh = append(fresh, t)
		}
	}

	if len(fresh) >= 5 {
		r.hits[key] = fresh
		return false
	}

	r.hits[key] = append(fresh, now)
	return true
}

func newRateLimiter() *rateLimiter {
	return &rateLimiter{
		hits: make(map[string][]time.Time),
	}
}
