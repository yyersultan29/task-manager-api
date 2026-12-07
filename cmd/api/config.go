package main

import (
	"errors"
	"os"
	"strings"
	"time"
)

type config struct {
	databaseURL  string
	httpAddr     string
	readTimeout  time.Duration
	writeTimeout time.Duration
	idleTimeout  time.Duration
	jwtSecret    string
	jwtTTL       time.Duration

	bankURL           string
	bankAPIKey        string
	bankWebhookSecret string

	corsOrigins      []string
	paymentReturnURL string

	subscriptionPeriod time.Duration
}

var (
	defaultReadTimeout  = 5 * time.Second
	defaultWriteTimeout = 10 * time.Second
	defaultIdleTimeout  = 60 * time.Second
	defaultTokenTTL     = time.Hour
	defaultSubscription = 30 * 24 * time.Hour
)

func loadConfig() (config, error) {
	readTimeout, err := getDuration("READ_TIMEOUT", defaultReadTimeout)
	if err != nil {
		return config{}, err
	}

	writeTimeout, err := getDuration("WRITE_TIMEOUT", defaultWriteTimeout)
	if err != nil {
		return config{}, err
	}

	idleTimeout, err := getDuration("IDLE_TIMEOUT", defaultIdleTimeout)
	if err != nil {
		return config{}, err
	}

	jwtTTL, err := getDuration("JWT_TTL", defaultTokenTTL)
	if err != nil {
		return config{}, err
	}

	// SUBSCRIPTION_PERIOD=2m makes renewals visible in a demo.
	subscriptionPeriod, err := getDuration("SUBSCRIPTION_PERIOD", defaultSubscription)
	if err != nil {
		return config{}, err
	}

	cfg := config{
		databaseURL:  os.Getenv("DATABASE_URL"),
		httpAddr:     os.Getenv("HTTP_ADDR"),
		readTimeout:  readTimeout,
		writeTimeout: writeTimeout,
		idleTimeout:  idleTimeout,
		jwtSecret:    os.Getenv("JWT_SECRET"),
		jwtTTL:       jwtTTL,

		bankURL:           os.Getenv("BANK_URL"),
		bankAPIKey:        os.Getenv("BANK_API_KEY"),
		bankWebhookSecret: os.Getenv("BANK_WEBHOOK_SECRET"),

		corsOrigins:      strings.Split(getEnv("CORS_ALLOWED_ORIGINS", "http://localhost:3000"), ","),
		paymentReturnURL: getEnv("PAYMENT_RETURN_URL", "http://localhost:3000/payments/result"),

		subscriptionPeriod: subscriptionPeriod,
	}

	if cfg.bankAPIKey == "" || cfg.bankWebhookSecret == "" {
		return config{}, errors.New("BANK_API_KEY and BANK_WEBHOOK_SECRET are required")
	}

	if cfg.bankURL == "" {
		cfg.bankURL = "http://localhost:8081"
	}

	if cfg.jwtSecret == "" {
		return config{}, errors.New("JWT_SECRET is required")
	}

	if cfg.jwtTTL <= 0 {
		return config{}, errors.New("JWT_TTL must be greater than 0")
	}

	if cfg.subscriptionPeriod <= 0 {
		return config{}, errors.New("SUBSCRIPTION_PERIOD must be greater than 0")
	}

	if cfg.databaseURL == "" {
		return config{}, errors.New("DATABASE_URL is required")
	}

	if cfg.httpAddr == "" {
		cfg.httpAddr = ":8080"
	}

	return cfg, nil
}

func getDuration(envKey string, defaultValue time.Duration) (time.Duration, error) {
	envValue := os.Getenv(envKey)

	if envValue == "" {
		return defaultValue, nil
	}

	parsedTime, err := time.ParseDuration(envValue)

	if err != nil {
		return defaultValue, err
	}

	return parsedTime, nil
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
