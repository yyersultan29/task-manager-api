package payment

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"task-manager-api/internal/bank"
	"task-manager-api/internal/events"
)

// Repository is declared here, next to its consumer, not next to the Postgres implementation.
type Repository interface {
	CreateAccount(ctx context.Context, userID int64, currency string) (Account, error)
	FindAccountByID(ctx context.Context, id int64) (Account, error)
	ListAccounts(ctx context.Context, userID int64) ([]Account, error)
	Transfer(ctx context.Context, fromID, toID, amount int64) error
	CreatePayment(ctx context.Context, accountID, amount int64, currency string) (Payment, error)
	FindPaymentByID(ctx context.Context, id int64) (Payment, error)
	SetBankPaymentID(ctx context.Context, id int64, bankPaymentID string) error
	ApplyPaymentResult(ctx context.Context, id int64, bankPaymentID, status string) (bool, error)
}

// Bank is what the service needs from the payment provider; *bank.Client implements it.
type Bank interface {
	CreatePayment(ctx context.Context, orderID string, amount int64, currency, returnURL string) (bankPaymentID, paymentURL string, err error)
}

// Notifier pushes live updates to the user's open tabs; *events.Broker implements it.
type Notifier interface {
	Publish(userID int64, e events.Event)
}

type Service struct {
	repo      Repository
	bank      Bank
	notifier  Notifier
	returnURL string // frontend page the bank redirects the user to after paying
}

func NewService(repo Repository, bank Bank, notifier Notifier, returnURL string) *Service {
	return &Service{repo: repo, bank: bank, notifier: notifier, returnURL: returnURL}
}

// accountEvent tells the frontend which balance changed and why.
type accountEvent struct {
	AccountID int64  `json:"account_id"`
	Amount    int64  `json:"amount"`
	Currency  string `json:"currency"`
	PaymentID int64  `json:"payment_id,omitempty"`
}

func (s *Service) CreateAccount(ctx context.Context, userID int64, currency string) (Account, error) {
	currency = strings.ToUpper(strings.TrimSpace(currency))
	if !supportedCurrencies[currency] {
		return Account{}, ErrInvalidCurrency
	}
	return s.repo.CreateAccount(ctx, userID, currency)
}

func (s *Service) ListAccounts(ctx context.Context, userID int64) ([]Account, error) {
	return s.repo.ListAccounts(ctx, userID)
}

// Transfer sends money from the user's own account to any account.
func (s *Service) Transfer(ctx context.Context, userID, fromID, toID, amount int64) error {
	if amount <= 0 {
		return ErrInvalidAmount
	}
	if fromID == toID {
		return ErrSameAccount
	}

	from, err := s.repo.FindAccountByID(ctx, fromID)
	if err != nil {
		return err
	}
	// Someone else's account looks like a missing one: don't reveal which ids exist.
	if from.UserID != userID {
		return ErrAccountNotFound
	}

	if err := s.repo.Transfer(ctx, fromID, toID, amount); err != nil {
		return err
	}

	// Notify only after the commit: an event must never announce money that was rolled back.
	// The money has moved already, so a failed lookup here is not an error for the caller.
	s.notifier.Publish(from.UserID, events.Event{Name: "transfer_out",
		Data: accountEvent{AccountID: fromID, Amount: amount, Currency: from.Currency}})
	if to, err := s.repo.FindAccountByID(ctx, toID); err == nil {
		s.notifier.Publish(to.UserID, events.Event{Name: "transfer_in",
			Data: accountEvent{AccountID: toID, Amount: amount, Currency: to.Currency}})
	}
	return nil
}

// CreateTopUp creates a pending payment and asks the bank for a payment page.
// The balance changes later, only when the bank's webhook says the money arrived.
func (s *Service) CreateTopUp(ctx context.Context, userID, accountID, amount int64) (Payment, string, error) {
	if amount <= 0 {
		return Payment{}, "", ErrInvalidAmount
	}
	account, err := s.repo.FindAccountByID(ctx, accountID)
	if err != nil {
		return Payment{}, "", err
	}
	if account.UserID != userID {
		return Payment{}, "", ErrAccountNotFound
	}

	// Save first, call the bank second: our id is the order_id the bank deduplicates by.
	p, err := s.repo.CreatePayment(ctx, accountID, amount, account.Currency)
	if err != nil {
		return Payment{}, "", err
	}

	bankID, paymentURL, err := s.bank.CreatePayment(ctx, strconv.FormatInt(p.ID, 10), amount, account.Currency,
		s.returnURL+"?payment_id="+strconv.FormatInt(p.ID, 10))
	if err != nil {
		// The payment stays pending: on a timeout the bank may have created it anyway.
		// shortcut: nobody resolves such stuck payments yet, add a reconciliation job later.
		return Payment{}, "", fmt.Errorf("%w: %v", ErrBankUnavailable, err)
	}
	if err := s.repo.SetBankPaymentID(ctx, p.ID, bankID); err != nil {
		return Payment{}, "", err
	}
	p.BankPaymentID = &bankID
	return p, paymentURL, nil
}

// HandleBankEvent applies a verified webhook. Returns applied=false for a duplicate.
func (s *Service) HandleBankEvent(ctx context.Context, e bank.WebhookEvent) (bool, error) {
	status := map[string]string{"succeeded": StatusPaid, "declined": StatusFailed}[e.Status]
	if status == "" {
		return false, ErrInvalidWebhook
	}
	id, err := strconv.ParseInt(e.OrderID, 10, 64)
	if err != nil {
		return false, ErrInvalidWebhook
	}

	p, err := s.repo.FindPaymentByID(ctx, id)
	if err != nil {
		return false, err
	}
	// Even a correctly signed event must describe this exact payment.
	if e.Amount != p.Amount || e.Currency != p.Currency ||
		(p.BankPaymentID != nil && *p.BankPaymentID != e.PaymentID) {
		return false, ErrWebhookMismatch
	}

	applied, err := s.repo.ApplyPaymentResult(ctx, id, e.PaymentID, status)
	if err != nil || !applied {
		return applied, err // a duplicate webhook announces nothing new
	}
	if account, err := s.repo.FindAccountByID(ctx, p.AccountID); err == nil {
		s.notifier.Publish(account.UserID, events.Event{Name: "payment_" + status,
			Data: accountEvent{AccountID: p.AccountID, Amount: p.Amount, Currency: p.Currency, PaymentID: p.ID}})
	}
	return true, nil
}

// GetPayment hides other users' payments behind ErrPaymentNotFound, so ids can't be probed.
func (s *Service) GetPayment(ctx context.Context, userID, id int64) (Payment, error) {
	p, err := s.repo.FindPaymentByID(ctx, id)
	if err != nil {
		return Payment{}, err
	}
	account, err := s.repo.FindAccountByID(ctx, p.AccountID)
	if err != nil {
		return Payment{}, err
	}
	if account.UserID != userID {
		return Payment{}, ErrPaymentNotFound
	}
	return p, nil
}
