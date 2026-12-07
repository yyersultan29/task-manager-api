package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"task-manager-api/internal/auth"
	"task-manager-api/internal/bank"
	"task-manager-api/internal/httputil"
	"task-manager-api/internal/payment"
)

type Service interface {
	CreateAccount(ctx context.Context, userID int64, currency string) (payment.Account, error)
	ListAccounts(ctx context.Context, userID int64) ([]payment.Account, error)
	Transfer(ctx context.Context, userID, fromID, toID, amount int64) error
	CreateTopUp(ctx context.Context, userID, accountID, amount int64) (payment.Payment, string, error)
	HandleBankEvent(ctx context.Context, e bank.WebhookEvent) (bool, error)
	GetPayment(ctx context.Context, userID, id int64) (payment.Payment, error)
}

type Handler struct {
	service       Service
	logger        *slog.Logger
	webhookSecret string
}

func New(service Service, logger *slog.Logger, webhookSecret string) *Handler {
	return &Handler{service: service, logger: logger, webhookSecret: webhookSecret}
}

type createAccountRequest struct {
	Currency string `json:"currency"`
}

type transferRequest struct {
	FromAccountID int64 `json:"from_account_id"`
	ToAccountID   int64 `json:"to_account_id"`
	Amount        int64 `json:"amount"` // minor units: 50000 = 500.00 KZT
}

type accountResponse struct {
	ID        int64     `json:"id"`
	Balance   int64     `json:"balance"`
	Currency  string    `json:"currency"`
	CreatedAt time.Time `json:"created_at"`
}

func toAccountResponse(a payment.Account) accountResponse {
	return accountResponse{ID: a.ID, Balance: a.Balance, Currency: a.Currency, CreatedAt: a.CreatedAt}
}

func (h *Handler) HandleAccountCreate(w http.ResponseWriter, r *http.Request) {
	var req createAccountRequest
	if !httputil.DecodeJSON(w, r, &req) {
		return
	}
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	account, err := h.service.CreateAccount(r.Context(), userID, req.Currency)
	if h.writeError(w, err, "could not create account") {
		return
	}
	httputil.WriteJSON(w, http.StatusCreated, toAccountResponse(account))
}

func (h *Handler) HandleAccounts(w http.ResponseWriter, r *http.Request) {
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	accounts, err := h.service.ListAccounts(r.Context(), userID)
	if h.writeError(w, err, "could not list accounts") {
		return
	}
	resp := make([]accountResponse, 0, len(accounts))
	for _, a := range accounts {
		resp = append(resp, toAccountResponse(a))
	}
	httputil.WriteJSON(w, http.StatusOK, resp)
}

func (h *Handler) HandleTransfer(w http.ResponseWriter, r *http.Request) {
	var req transferRequest
	if !httputil.DecodeJSON(w, r, &req) {
		return
	}
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	err := h.service.Transfer(r.Context(), userID, req.FromAccountID, req.ToAccountID, req.Amount)
	if h.writeError(w, err, "could not make transfer") {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type createPaymentRequest struct {
	AccountID int64 `json:"account_id"`
	Amount    int64 `json:"amount"`
}

type paymentResponse struct {
	ID         int64  `json:"id"`
	AccountID  int64  `json:"account_id"`
	Amount     int64  `json:"amount"`
	Currency   string `json:"currency"`
	Status     string `json:"status"`
	PaymentURL string `json:"payment_url,omitempty"` // only on create
}

func (h *Handler) HandlePaymentCreate(w http.ResponseWriter, r *http.Request) {
	var req createPaymentRequest
	if !httputil.DecodeJSON(w, r, &req) {
		return
	}
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	p, paymentURL, err := h.service.CreateTopUp(r.Context(), userID, req.AccountID, req.Amount)
	if h.writeError(w, err, "could not create payment") {
		return
	}
	httputil.WriteJSON(w, http.StatusCreated, paymentResponse{
		ID: p.ID, AccountID: p.AccountID, Amount: p.Amount,
		Currency: p.Currency, Status: p.Status, PaymentURL: paymentURL,
	})
}

// HandlePaymentByID lets the frontend poll the status after the bank redirects the user back.
func (h *Handler) HandlePaymentByID(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		httputil.WriteError(w, http.StatusBadRequest, "invalid payment id")
		return
	}
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	p, err := h.service.GetPayment(r.Context(), userID, id)
	if h.writeError(w, err, "could not get payment") {
		return
	}
	httputil.WriteJSON(w, http.StatusOK, paymentResponse{
		ID: p.ID, AccountID: p.AccountID, Amount: p.Amount, Currency: p.Currency, Status: p.Status,
	})
}

// HandleBankWebhook has no JWT: the bank proves itself with an HMAC signature instead.
// 2xx tells the bank "stop retrying", so return it only when the event is handled
// (or is a duplicate); a 500 makes the bank deliver it again later.
func (h *Handler) HandleBankWebhook(w http.ResponseWriter, r *http.Request) {
	// Verify the raw bytes: after decode+encode the JSON could differ and the signature wouldn't match.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "could not read body")
		return
	}
	sig, ts := r.Header.Get(bank.SignatureHeader), r.Header.Get(bank.TimestampHeader)
	if !bank.Verify(body, sig, ts, h.webhookSecret, time.Now()) {
		h.logger.Warn("webhook with invalid signature", "remote_addr", r.RemoteAddr)
		httputil.WriteError(w, http.StatusUnauthorized, "invalid or expired signature")
		return
	}

	var event bank.WebhookEvent
	if err := json.Unmarshal(body, &event); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid json")
		return
	}

	applied, err := h.service.HandleBankEvent(r.Context(), event)
	if h.writeError(w, err, "could not handle webhook") {
		return
	}
	h.logger.Info("bank webhook", "order_id", event.OrderID, "status", event.Status, "applied", applied)
	w.WriteHeader(http.StatusOK)
}

// writeError maps domain errors to HTTP statuses; unknown errors are logged and become 500.
// Returns false when err is nil.
func (h *Handler) writeError(w http.ResponseWriter, err error, internalMsg string) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, payment.ErrAccountNotFound),
		errors.Is(err, payment.ErrPaymentNotFound):
		httputil.WriteError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, payment.ErrInvalidAmount),
		errors.Is(err, payment.ErrSameAccount),
		errors.Is(err, payment.ErrInvalidCurrency),
		errors.Is(err, payment.ErrInvalidWebhook),
		errors.Is(err, payment.ErrWebhookMismatch):
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, payment.ErrInsufficientFunds),
		errors.Is(err, payment.ErrCurrencyMismatch):
		httputil.WriteError(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, payment.ErrBankUnavailable):
		h.logger.Error(internalMsg, "error", err)
		httputil.WriteError(w, http.StatusBadGateway, payment.ErrBankUnavailable.Error())
	default:
		h.logger.Error(internalMsg, "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, internalMsg)
	}
	return true
}
