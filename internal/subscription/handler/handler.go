package handler

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"task-manager-api/internal/auth"
	"task-manager-api/internal/httputil"
	"task-manager-api/internal/payment"
	"task-manager-api/internal/subscription"
)

type Service interface {
	Get(ctx context.Context, userID int64) (subscription.Subscription, error)
	Subscribe(ctx context.Context, userID, accountID int64) (subscription.Subscription, error)
	Cancel(ctx context.Context, userID int64) (subscription.Subscription, error)
}

type Handler struct {
	service Service
	logger  *slog.Logger
}

func New(service Service, logger *slog.Logger) *Handler {
	return &Handler{service: service, logger: logger}
}

type planResponse struct {
	Code     string `json:"code"`
	Name     string `json:"name"`
	Price    int64  `json:"price"`
	Currency string `json:"currency"`
}

// subscriptionResponse always carries the plan, so the frontend can show the price before subscribing.
type subscriptionResponse struct {
	Plan             planResponse `json:"plan"`
	Status           string       `json:"status"` // none, active, past_due, canceled
	Pro              bool         `json:"pro"`    // may the user use Pro features right now
	AccountID        int64        `json:"account_id,omitempty"`
	CurrentPeriodEnd *time.Time   `json:"current_period_end,omitempty"`
}

func toResponse(s subscription.Subscription, found bool) subscriptionResponse {
	p := subscription.Pro
	resp := subscriptionResponse{
		Plan:   planResponse{Code: p.Code, Name: p.Name, Price: p.Price, Currency: p.Currency},
		Status: "none",
	}
	if found {
		resp.Status = s.Status
		resp.Pro = s.HasAccess(time.Now())
		resp.AccountID = s.AccountID
		resp.CurrentPeriodEnd = &s.CurrentPeriodEnd
	}
	return resp
}

func (h *Handler) HandleGet(w http.ResponseWriter, r *http.Request) {
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	s, err := h.service.Get(r.Context(), userID)
	if errors.Is(err, subscription.ErrNotFound) {
		httputil.WriteJSON(w, http.StatusOK, toResponse(s, false))
		return
	}
	if h.writeError(w, err, "could not get subscription") {
		return
	}
	httputil.WriteJSON(w, http.StatusOK, toResponse(s, true))
}

type subscribeRequest struct {
	AccountID int64 `json:"account_id"`
}

func (h *Handler) HandleSubscribe(w http.ResponseWriter, r *http.Request) {
	var req subscribeRequest
	if !httputil.DecodeJSON(w, r, &req) {
		return
	}
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	s, err := h.service.Subscribe(r.Context(), userID, req.AccountID)
	if h.writeError(w, err, "could not subscribe") {
		return
	}
	httputil.WriteJSON(w, http.StatusCreated, toResponse(s, true))
}

func (h *Handler) HandleCancel(w http.ResponseWriter, r *http.Request) {
	userID, ok := auth.UserIDFromContext(r.Context())
	if !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	s, err := h.service.Cancel(r.Context(), userID)
	if h.writeError(w, err, "could not cancel subscription") {
		return
	}
	httputil.WriteJSON(w, http.StatusOK, toResponse(s, true))
}

func (h *Handler) writeError(w http.ResponseWriter, err error, internalMsg string) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, subscription.ErrNotFound), errors.Is(err, payment.ErrAccountNotFound):
		httputil.WriteError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, subscription.ErrAlreadyActive):
		httputil.WriteError(w, http.StatusConflict, err.Error())
	case errors.Is(err, payment.ErrInsufficientFunds), errors.Is(err, payment.ErrCurrencyMismatch):
		httputil.WriteError(w, http.StatusUnprocessableEntity, err.Error())
	default:
		h.logger.Error(internalMsg, "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, internalMsg)
	}
	return true
}
