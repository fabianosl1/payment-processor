package usecase

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/huncoding/payment-processor-course/internal/ledger/domain"
)

type repositoryStub struct {
	find    func(context.Context, string, string) (domain.Result, bool, bool, error)
	persist func(context.Context, PersistCommand) error
	history func(context.Context, string, int) ([]HistoryEntry, error)
	reviews func(context.Context, string, int) ([]ReviewEntry, error)
	recent  func(context.Context, int) ([]PaymentEntry, error)
}

func (r repositoryStub) FindIdempotency(ctx context.Context, key, hash string) (domain.Result, bool, bool, error) {
	return r.find(ctx, key, hash)
}
func (r repositoryStub) PersistDecision(ctx context.Context, cmd PersistCommand) error {
	return r.persist(ctx, cmd)
}
func (r repositoryStub) AccountHistory(ctx context.Context, account string, limit int) ([]HistoryEntry, error) {
	return r.history(ctx, account, limit)
}
func (r repositoryStub) ListReview(ctx context.Context, status string, limit int) ([]ReviewEntry, error) {
	return r.reviews(ctx, status, limit)
}
func (r repositoryStub) RecentPayments(ctx context.Context, limit int) ([]PaymentEntry, error) {
	return r.recent(ctx, limit)
}

type fraudStub func(context.Context, string, domain.Charge) (domain.Decision, error)

func (f fraudStub) Score(ctx context.Context, id string, c domain.Charge) (domain.Decision, error) {
	return f(ctx, id, c)
}

type processorStub func(context.Context, string, domain.Charge) error

func (p processorStub) Charge(ctx context.Context, id string, c domain.Charge) error {
	return p(ctx, id, c)
}

func testAuthorizer(repo Repository, fraud FraudScore, processor PaymentProcessor) *Authorizer {
	return NewAuthorizer(repo, fraud, processor, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func validCharge() domain.Charge {
	return domain.Charge{IdempotencyKey: "key", AccountID: "account", CardFingerprint: "card", AmountCents: 1000, Currency: "BRL"}
}

func TestAuthorizeValidation(t *testing.T) {
	for _, tt := range []struct {
		name   string
		charge domain.Charge
		want   error
	}{
		{"missing key", domain.Charge{}, domain.ErrMissingIdempotencyKey},
		{"missing account", domain.Charge{IdempotencyKey: "key"}, domain.ErrMissingAccount},
		{"invalid amount", domain.Charge{IdempotencyKey: "key", AccountID: "account"}, domain.ErrInvalidAmount},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := testAuthorizer(nil, nil, nil).Authorize(context.Background(), tt.charge)
			if err != tt.want || !reflect.DeepEqual(got, domain.Result{}) {
				t.Fatalf("Authorize() = %+v, %v; want zero result, %v", got, err, tt.want)
			}
		})
	}
}

func TestAuthorizeIdempotency(t *testing.T) {
	failure := errors.New("lookup failed")
	stored := domain.Result{PaymentID: "existing", Decision: domain.Decision{Status: domain.StatusApproved}}
	for _, tt := range []struct {
		name               string
		found, conflict    bool
		lookupErr, wantErr error
	}{
		{"replay", true, false, nil, nil},
		{"conflict", false, true, nil, domain.ErrIdempotencyConflict},
		{"lookup error", false, false, failure, failure},
	} {
		t.Run(tt.name, func(t *testing.T) {
			charge := validCharge()
			repo := repositoryStub{find: func(ctx context.Context, key, hash string) (domain.Result, bool, bool, error) {
				if key != charge.IdempotencyKey || hash != hashCharge(charge) {
					t.Fatalf("unexpected lookup: %q, %q", key, hash)
				}
				return stored, tt.found, tt.conflict, tt.lookupErr
			}}
			got, err := testAuthorizer(repo, nil, nil).Authorize(context.Background(), charge)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
			want := domain.Result{}
			if tt.found {
				want = stored
				want.Replayed = true
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("result = %+v, want %+v", got, want)
			}
		})
	}
}

func TestAuthorizeDecisions(t *testing.T) {
	failure := errors.New("dependency failed")
	for _, tt := range []struct {
		name, status                       string
		fraudErr, processorErr, persistErr error
		occurredAt                         time.Time
	}{
		{name: "approved", status: domain.StatusApproved},
		{name: "approved with supplied timestamp", status: domain.StatusApproved, occurredAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("local", -10800))},
		{name: "denied", status: domain.StatusDenied},
		{name: "manual review", status: domain.StatusManualReview},
		{name: "fraud unavailable", fraudErr: failure},
		{name: "processor failure", status: domain.StatusApproved, processorErr: failure},
		{name: "persist failure", status: domain.StatusApproved, persistErr: failure},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			charge := validCharge()
			charge.OccurredAt = tt.occurredAt
			start := time.Now()
			decision := domain.Decision{Status: tt.status, RiskScore: 0.42, Reasons: []string{"risk_reason"}}
			wantDecision := decision
			if tt.fraudErr != nil {
				wantDecision = domain.Decision{Status: domain.StatusManualReview, Reasons: []string{"fraud_service_unavailable"}, Degraded: true}
			}
			var scoredID string
			var scoredCharge domain.Charge
			processorCalls, persistCalls := 0, 0
			repo := repositoryStub{
				find: func(gotCtx context.Context, key, hash string) (domain.Result, bool, bool, error) {
					if gotCtx != ctx || key != charge.IdempotencyKey || hash != hashCharge(charge) {
						t.Fatal("incorrect idempotency lookup")
					}
					return domain.Result{}, false, false, nil
				},
				persist: func(gotCtx context.Context, cmd PersistCommand) error {
					persistCalls++
					if gotCtx != ctx || cmd.PaymentID != scoredID || !reflect.DeepEqual(cmd.Charge, scoredCharge) || !reflect.DeepEqual(cmd.Decision, wantDecision) || cmd.RequestHash != hashCharge(charge) {
						t.Fatalf("unexpected persist command: %+v", cmd)
					}
					var wantEntries []domain.Entry
					if tt.status == domain.StatusApproved && tt.fraudErr == nil {
						wantEntries = domain.EntriesFor(charge)
					}
					if !reflect.DeepEqual(cmd.Entries, wantEntries) {
						t.Fatalf("persisted entries = %+v, want %+v", cmd.Entries, wantEntries)
					}
					return tt.persistErr
				},
			}
			fraud := fraudStub(func(scoreCtx context.Context, id string, c domain.Charge) (domain.Decision, error) {
				if _, err := uuid.Parse(id); err != nil {
					t.Fatalf("invalid payment ID: %v", err)
				}
				deadline, ok := scoreCtx.Deadline()
				if !ok || deadline.After(time.Now().Add(100*time.Millisecond)) {
					t.Fatal("missing fraud time budget")
				}
				wantCharge := charge
				wantCharge.OccurredAt = c.OccurredAt
				if !reflect.DeepEqual(c, wantCharge) {
					t.Fatalf("scored charge = %+v, want %+v", c, wantCharge)
				}
				if charge.OccurredAt.IsZero() {
					if c.OccurredAt.Before(start) || c.OccurredAt.After(time.Now()) || c.OccurredAt.Location() != time.UTC {
						t.Fatalf("invalid default timestamp: %v", c.OccurredAt)
					}
				} else if c.OccurredAt != charge.OccurredAt {
					t.Fatal("supplied timestamp changed")
				}
				scoredID, scoredCharge = id, c
				return decision, tt.fraudErr
			})
			processor := processorStub(func(gotCtx context.Context, id string, c domain.Charge) error {
				processorCalls++
				if gotCtx != ctx || id != scoredID || !reflect.DeepEqual(c, scoredCharge) {
					t.Fatal("incorrect processor arguments")
				}
				return tt.processorErr
			})
			got, err := testAuthorizer(repo, fraud, processor).Authorize(ctx, charge)
			wantErr := tt.processorErr
			if wantErr == nil {
				wantErr = tt.persistErr
			}
			if !errors.Is(err, wantErr) {
				t.Fatalf("error = %v, want %v", err, wantErr)
			}
			wantProcessorCalls := 0
			if tt.status == domain.StatusApproved && tt.fraudErr == nil {
				wantProcessorCalls = 1
			}
			wantPersistCalls := 1
			if tt.processorErr != nil {
				wantPersistCalls = 0
			}
			if processorCalls != wantProcessorCalls || persistCalls != wantPersistCalls {
				t.Fatalf("processor/persist calls = %d/%d, want %d/%d", processorCalls, persistCalls, wantProcessorCalls, wantPersistCalls)
			}
			want := domain.Result{}
			if wantErr == nil {
				want = domain.Result{PaymentID: scoredID, Decision: wantDecision}
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("result = %+v, want %+v", got, want)
			}
		})
	}
}

func TestAuthorizeFraudTimeout(t *testing.T) {
	var persisted PersistCommand
	repo := repositoryStub{
		find: func(context.Context, string, string) (domain.Result, bool, bool, error) {
			return domain.Result{}, false, false, nil
		},
		persist: func(_ context.Context, cmd PersistCommand) error { persisted = cmd; return nil },
	}
	fraud := fraudStub(func(ctx context.Context, _ string, _ domain.Charge) (domain.Decision, error) {
		<-ctx.Done()
		return domain.Decision{}, ctx.Err()
	})
	a := testAuthorizer(repo, fraud, nil)
	a.fraudTimeout = time.Millisecond
	got, err := a.Authorize(context.Background(), validCharge())
	want := domain.Decision{Status: domain.StatusManualReview, Reasons: []string{"fraud_service_unavailable"}, Degraded: true}
	if err != nil || !reflect.DeepEqual(got.Decision, want) || !reflect.DeepEqual(persisted.Decision, want) || len(persisted.Entries) != 0 {
		t.Fatalf("timeout result = %+v, %v; persisted = %+v", got, err, persisted)
	}
}

func TestAuthorizerQueries(t *testing.T) {
	ctx := context.Background()
	failure := errors.New("query failed")
	for _, queryErr := range []error{nil, failure} {
		for _, tt := range []struct{ limit, want int }{{-1, 20}, {0, 20}, {1, 1}, {100, 100}, {101, 20}} {
			history := []HistoryEntry{{PaymentID: "history"}}
			reviews := []ReviewEntry{{PaymentID: "review"}}
			recent := []PaymentEntry{{PaymentID: "recent"}}
			repo := repositoryStub{
				history: func(c context.Context, account string, limit int) ([]HistoryEntry, error) {
					if c != ctx || account != "account" || limit != tt.want {
						t.Fatal("incorrect history arguments")
					}
					return history, queryErr
				},
				reviews: func(c context.Context, status string, limit int) ([]ReviewEntry, error) {
					if c != ctx || limit != tt.want {
						t.Fatal("incorrect review arguments")
					}
					return reviews, queryErr
				},
				recent: func(c context.Context, limit int) ([]PaymentEntry, error) {
					if c != ctx || limit != tt.want {
						t.Fatal("incorrect recent arguments")
					}
					return recent, queryErr
				},
			}
			a := testAuthorizer(repo, nil, nil)
			if got, err := a.History(ctx, "account", tt.limit); !reflect.DeepEqual(got, history) || !errors.Is(err, queryErr) {
				t.Fatalf("History() = %+v, %v", got, err)
			}
			if got, err := a.Recent(ctx, tt.limit); !reflect.DeepEqual(got, recent) || !errors.Is(err, queryErr) {
				t.Fatalf("Recent() = %+v, %v", got, err)
			}
			for _, status := range []string{"", "pending", "investigating", "resolved", "closed"} {
				base := repo.reviews
				repo.reviews = func(c context.Context, gotStatus string, limit int) ([]ReviewEntry, error) {
					if gotStatus != status {
						t.Fatalf("status = %q, want %q", gotStatus, status)
					}
					return base(c, gotStatus, limit)
				}
				if got, err := testAuthorizer(repo, nil, nil).Reviews(ctx, status, tt.limit); !reflect.DeepEqual(got, reviews) || !errors.Is(err, queryErr) {
					t.Fatalf("Reviews() = %+v, %v", got, err)
				}
				repo.reviews = base
			}
		}
	}
	if got, err := testAuthorizer(nil, nil, nil).Reviews(ctx, "unknown", 20); err == nil || got != nil {
		t.Fatalf("invalid status result = %+v, %v", got, err)
	}
}

func TestHashCharge(t *testing.T) {
	charge := validCharge()
	// A fixed digest guards the persisted idempotency format.
	want := "547a58d4279c67c8ac3e612f2913a74e3f5f1f292fa4f319880c4ccdf409e795"
	if got := hashCharge(charge); got != want {
		t.Fatalf("hashCharge() = %q, want %q", got, want)
	}
	for _, field := range []string{"account", "card", "amount", "currency"} {
		changed := charge
		switch field {
		case "account":
			changed.AccountID = "other"
		case "card":
			changed.CardFingerprint = "other"
		case "amount":
			changed.AmountCents++
		case "currency":
			changed.Currency = "USD"
		}
		if hashCharge(changed) == hashCharge(charge) {
			t.Errorf("changing %s did not change hash", field)
		}
	}
	changed := charge
	changed.IdempotencyKey = "other"
	changed.ClientIP = "127.0.0.1"
	changed.MerchantCategory = "retail"
	changed.OccurredAt = time.Now()
	if hashCharge(changed) != hashCharge(charge) {
		t.Fatal("metadata changed request hash")
	}
}
