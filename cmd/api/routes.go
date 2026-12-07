package main

import (
	"net/http"

	"github.com/go-chi/chi/v5"
)

func (app *app) routes() http.Handler {
	r := chi.NewRouter()

	r.Use(requestIDMiddleware)

	// SSE stream lives for minutes: it can't sit behind the 1s timeout, and the logging/timeout
	// writers can't flush. So it's mounted before them, with auth only.
	r.With(app.authMiddleware).Get("/events", app.events.HandleStream)

	r.Group(func(r chi.Router) {
		// Order matters: the first Use is the outermost wrapper.
		r.Use(
			func(next http.Handler) http.Handler { return loggingMiddleware(app.logger, next) },
			timeoutMiddleware,
			func(next http.Handler) http.Handler { return recoverMiddleware(app.logger, next) },
		)
		app.apiRoutes(r)
	})

	return r
}

func (app *app) apiRoutes(r chi.Router) {

	r.Get("/health", app.handleHealth)
	r.Get("/slow", app.handleSlow)
	r.Get("/timeout", app.handleTimeout)

	r.Route("/auth", func(r chi.Router) {
		r.Use(app.rateLimitMiddleware)
		r.Post("/register", app.authHandler.HandleRegister)
		r.Post("/login", app.authHandler.HandleLogin)
	})

	r.Route("/tasks", func(r chi.Router) {
		r.Use(app.authMiddleware)
		r.Get("/", app.taskHandler.HandleTasks)
		r.Post("/", app.taskHandler.HandleTaskCreate)
		r.Get("/{id}", app.taskHandler.HandleTaskByID)
		r.Delete("/{id}", app.taskHandler.HandleTaskDelete)
		r.Post("/{id}/complete", app.taskHandler.HandleTaskComplete)
	})

	r.Group(func(r chi.Router) {
		r.Use(app.authMiddleware)
		r.Get("/accounts", app.paymentHandler.HandleAccounts)
		r.Post("/accounts", app.paymentHandler.HandleAccountCreate)
		// Money-moving POSTs require Idempotency-Key: a double click must not pay twice.
		r.With(app.idempotency).Post("/transfers", app.paymentHandler.HandleTransfer)
		r.With(app.idempotency).Post("/payments", app.paymentHandler.HandlePaymentCreate)
		r.Get("/payments/{id}", app.paymentHandler.HandlePaymentByID)

		r.Get("/subscription", app.subHandler.HandleGet)
		r.With(app.idempotency).Post("/subscriptions", app.subHandler.HandleSubscribe)
		r.Delete("/subscription", app.subHandler.HandleCancel) // cancels at period end
	})

	// No authMiddleware: the bank signs the request body instead of sending a JWT.
	r.Post("/webhooks/bank", app.paymentHandler.HandleBankWebhook)
}
