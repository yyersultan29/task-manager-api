// Package bank is the HTTP client for the bank (payment provider) API
// and the webhook signature helpers.
package bank

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

// Wire types of the bank API.
// shortcut: cmd/fakebank reuses these structs; with a real bank they come from its docs.
type CreatePaymentRequest struct {
	OrderID  string `json:"order_id"` // our id; the bank deduplicates by it
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
	// ReturnURL is where the bank sends the user's browser after paying. UX only, not proof of payment.
	ReturnURL string `json:"return_url,omitempty"`
}

type CreatePaymentResponse struct {
	ID         string `json:"id"`
	PaymentURL string `json:"payment_url"`
}

type WebhookEvent struct {
	PaymentID string `json:"payment_id"`
	OrderID   string `json:"order_id"`
	Status    string `json:"status"` // "succeeded" or "declined"
	Amount    int64  `json:"amount"`
	Currency  string `json:"currency"`
}

const (
	SignatureHeader = "X-Signature"
	TimestampHeader = "X-Signature-Timestamp" // unix seconds, part of the signed data

	// SignatureTolerance is how old (or how far in the future) a webhook may be.
	// A captured request can be replayed only inside this window.
	SignatureTolerance = 5 * time.Minute
)

// Sign returns hex(HMAC-SHA256("<timestamp>.<body>", secret)).
// The timestamp is signed too, so an attacker can't refresh it on an old request.
func Sign(body []byte, timestamp int64, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(timestamp, 10) + "."))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// Verify checks the signature in constant time, so the response time leaks nothing,
// and rejects timestamps outside SignatureTolerance of now.
func Verify(body []byte, signature, timestamp, secret string, now time.Time) bool {
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return false
	}
	if age := now.Sub(time.Unix(ts, 0)).Abs(); age > SignatureTolerance {
		return false
	}
	return hmac.Equal([]byte(Sign(body, ts, secret)), []byte(signature))
}

type Client struct {
	baseURL string
	apiKey  string
	http    *http.Client
}

func NewClient(baseURL, apiKey string) *Client {
	return &Client{
		baseURL: baseURL,
		apiKey:  apiKey,
		// Never use http.DefaultClient for external calls: it has no timeout at all.
		http: &http.Client{Timeout: 10 * time.Second},
	}
}

func (c *Client) CreatePayment(ctx context.Context, orderID string, amount int64, currency, returnURL string) (bankPaymentID, paymentURL string, err error) {
	body, err := json.Marshal(CreatePaymentRequest{OrderID: orderID, Amount: amount, Currency: currency, ReturnURL: returnURL})
	if err != nil {
		return "", "", fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/payments", bytes.NewReader(body))
	if err != nil {
		return "", "", fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.apiKey)

	resp, err := c.http.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("call bank: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", "", fmt.Errorf("bank returned %d: %s", resp.StatusCode, msg)
	}

	var out CreatePaymentResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", "", fmt.Errorf("decode bank response: %w", err)
	}
	return out.ID, out.PaymentURL, nil
}
