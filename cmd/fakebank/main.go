// fakebank imitates a payment provider: it creates payments, shows a payment page
// and sends signed webhooks with retries. Learning tool only, keeps everything in memory.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"html/template"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"task-manager-api/internal/bank"
)

type payment struct {
	bank.CreatePaymentRequest
	ID     string
	Status string // pending, succeeded, declined
}

type server struct {
	mu       sync.Mutex
	payments map[string]*payment // by bank id
	byOrder  map[string]string   // order_id -> bank id

	apiKey, secret, webhookURL, publicURL string
	logger                                *slog.Logger
	client                                *http.Client
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	s := &server{
		payments:   map[string]*payment{},
		byOrder:    map[string]string{},
		apiKey:     os.Getenv("FAKEBANK_API_KEY"),
		secret:     os.Getenv("FAKEBANK_WEBHOOK_SECRET"),
		webhookURL: env("FAKEBANK_WEBHOOK_URL", "http://localhost:8080/webhooks/bank"),
		publicURL:  env("FAKEBANK_PUBLIC_URL", "http://localhost:8081"),
		logger:     logger,
		client:     &http.Client{Timeout: 5 * time.Second},
	}
	if s.apiKey == "" || s.secret == "" {
		logger.Error("FAKEBANK_API_KEY and FAKEBANK_WEBHOOK_SECRET are required")
		os.Exit(1)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/payments", s.handleCreate)
	mux.HandleFunc("GET /pay/{id}", s.handlePage)
	mux.HandleFunc("POST /pay/{id}/{action}", s.handleAction)

	addr := env("FAKEBANK_ADDR", ":8081")
	logger.Info("fake bank started", "addr", addr)
	if err := http.ListenAndServe(addr, mux); err != nil {
		logger.Error("fake bank stopped", "error", err)
		os.Exit(1)
	}
}

// handleCreate is idempotent by order_id: a retried request returns the same payment.
func (s *server) handleCreate(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+s.apiKey {
		http.Error(w, `{"error":"invalid api key"}`, http.StatusUnauthorized)
		return
	}
	var req bank.CreatePaymentRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil ||
		req.OrderID == "" || req.Amount <= 0 || req.Currency == "" {
		http.Error(w, `{"error":"invalid request"}`, http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	p, exists := s.payments[s.byOrder[req.OrderID]]
	if !exists {
		p = &payment{CreatePaymentRequest: req, ID: "pay_" + randomHex(8), Status: "pending"}
		s.payments[p.ID] = p
		s.byOrder[req.OrderID] = p.ID
	}
	s.mu.Unlock()

	s.logger.Info("payment created", "id", p.ID, "order_id", req.OrderID, "amount", req.Amount, "existing", exists)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(bank.CreatePaymentResponse{ID: p.ID, PaymentURL: s.publicURL + "/pay/" + p.ID})
}

var page = template.Must(template.New("pay").Parse(`<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>Fake Bank</title>
<style>body{font-family:system-ui;max-width:420px;margin:60px auto;padding:0 16px}
button{font-size:16px;padding:10px 18px;margin-right:8px;cursor:pointer}</style></head>
<body><h1>Fake Bank</h1>
<p>Order <b>{{.OrderID}}</b><br>Amount <b>{{.Amount}}</b> (minor units) {{.Currency}}<br>Status <b>{{.Status}}</b></p>
{{if eq .Status "pending"}}
<form method="post" action="/pay/{{.ID}}/confirm" style="display:inline"><button>Pay</button></form>
<form method="post" action="/pay/{{.ID}}/decline" style="display:inline"><button>Decline</button></form>
{{else}}<p>Done. You can close this tab.</p>{{end}}
</body></html>`))

func (s *server) handlePage(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	p, ok := s.payments[r.PathValue("id")]
	var snapshot payment
	if ok {
		snapshot = *p
	}
	s.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	page.Execute(w, snapshot)
}

func (s *server) handleAction(w http.ResponseWriter, r *http.Request) {
	status := map[string]string{"confirm": "succeeded", "decline": "declined"}[r.PathValue("action")]
	if status == "" {
		http.NotFound(w, r)
		return
	}

	s.mu.Lock()
	p, ok := s.payments[r.PathValue("id")]
	changed := ok && p.Status == "pending"
	if changed {
		p.Status = status
	}
	var event bank.WebhookEvent
	redirect := ""
	if ok {
		redirect = p.ReturnURL
		event = bank.WebhookEvent{PaymentID: p.ID, OrderID: p.OrderID, Status: p.Status, Amount: p.Amount, Currency: p.Currency}
	}
	s.mu.Unlock()

	if !ok {
		http.NotFound(w, r)
		return
	}
	if changed {
		go s.sendWebhook(event)
	}
	if redirect == "" {
		redirect = "/pay/" + event.PaymentID
	}
	http.Redirect(w, r, redirect, http.StatusSeeOther)
}

// sendWebhook retries with backoff until the merchant answers 2xx, like real providers do.
func (s *server) sendWebhook(event bank.WebhookEvent) {
	body, _ := json.Marshal(event)

	for attempt, delay := 1, time.Second; attempt <= 5; attempt, delay = attempt+1, delay*2 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, s.webhookURL, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		// Sign every attempt with a fresh timestamp: a retry an hour later must still be accepted.
		ts := time.Now().Unix()
		req.Header.Set(bank.TimestampHeader, strconv.FormatInt(ts, 10))
		req.Header.Set(bank.SignatureHeader, bank.Sign(body, ts, s.secret))

		resp, err := s.client.Do(req)
		cancel()
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode/100 == 2 {
				s.logger.Info("webhook delivered", "payment_id", event.PaymentID, "attempt", attempt)
				return
			}
			err = &statusError{resp.StatusCode}
		}
		s.logger.Warn("webhook failed, will retry", "payment_id", event.PaymentID, "attempt", attempt, "error", err)
		time.Sleep(delay)
	}
	s.logger.Error("webhook gave up", "payment_id", event.PaymentID)
}

type statusError struct{ code int }

func (e *statusError) Error() string { return "merchant returned " + http.StatusText(e.code) }

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}
