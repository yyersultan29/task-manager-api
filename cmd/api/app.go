package main

import (
	"log/slog"
	"net/http"
	"task-manager-api/internal/auth"
	authhandler "task-manager-api/internal/auth"
	"task-manager-api/internal/bank"
	"task-manager-api/internal/events"
	"task-manager-api/internal/idempotency"
	"task-manager-api/internal/payment"
	paymenthandler "task-manager-api/internal/payment/handler"
	"task-manager-api/internal/subscription"
	subscriptionhandler "task-manager-api/internal/subscription/handler"
	"task-manager-api/internal/task"
	taskhandler "task-manager-api/internal/task/handler"
	"task-manager-api/internal/user"
	"time"
)

type app struct {
	taskHandler    *taskhandler.Handler
	authHandler    *authhandler.Handler
	paymentHandler *paymenthandler.Handler
	subHandler     *subscriptionhandler.Handler
	subscriptions  *subscription.Service // main runs its renewal worker
	logger         *slog.Logger
	tokenManager   *auth.TokenManager
	limiter        *rateLimiter
	idempotency    func(http.Handler) http.Handler
	events         *events.Broker
}

func newApp(
	logger *slog.Logger,
	taskRepo task.Repository,
	userRepo user.Repository,
	paymentRepo payment.Repository,
	bankClient *bank.Client,
	bankWebhookSecret string,
	idempotencyStore *idempotency.Store,
	paymentReturnURL string,
	subscriptionRepo subscription.Repository,
	subscriptionPeriod time.Duration,
	tokenManager *auth.TokenManager,
) *app {
	taskService := task.NewService(taskRepo)

	userService := auth.NewService(userRepo, tokenManager)
	broker := events.NewBroker()
	subscriptionService := subscription.NewService(subscriptionRepo, broker, subscriptionPeriod)

	return &app{
		logger:         logger,
		taskHandler:    taskhandler.New(taskService, logger),
		authHandler:    authhandler.New(*userService, logger),
		paymentHandler: paymenthandler.New(payment.NewService(paymentRepo, bankClient, broker, paymentReturnURL), logger, bankWebhookSecret),
		subHandler:     subscriptionhandler.New(subscriptionService, logger),
		subscriptions:  subscriptionService,
		tokenManager:   tokenManager,
		limiter:        newRateLimiter(),
		idempotency:    idempotency.Middleware(idempotencyStore, logger),
		events:         broker,
	}
}
