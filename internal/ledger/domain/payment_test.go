package domain_test

import (
	"math"
	"reflect"
	"testing"

	"github.com/huncoding/payment-processor-course/internal/ledger/domain"
)

func TestChargeValidate(t *testing.T) {
	tests := []struct {
		name   string
		charge domain.Charge
		want   error
	}{
		{"valid charge", domain.Charge{IdempotencyKey: "key", AccountID: "account", AmountCents: 1000}, nil},
		{"minimum positive amount", domain.Charge{IdempotencyKey: "key", AccountID: "account", AmountCents: 1}, nil},
		{"maximum amount", domain.Charge{IdempotencyKey: "key", AccountID: "account", AmountCents: math.MaxInt64}, nil},
		{"missing idempotency key", domain.Charge{AccountID: "account", AmountCents: 1000}, domain.ErrMissingIdempotencyKey},
		{"missing account", domain.Charge{IdempotencyKey: "key", AmountCents: 1000}, domain.ErrMissingAccount},
		{"zero amount", domain.Charge{IdempotencyKey: "key", AccountID: "account"}, domain.ErrInvalidAmount},
		{"negative amount", domain.Charge{IdempotencyKey: "key", AccountID: "account", AmountCents: -1}, domain.ErrInvalidAmount},
		{"idempotency key error takes precedence", domain.Charge{}, domain.ErrMissingIdempotencyKey},
		{"account error takes precedence over amount", domain.Charge{IdempotencyKey: "key", AmountCents: -1}, domain.ErrMissingAccount},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.charge.Validate(); got != tt.want {
				t.Errorf("Validate() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestEntriesFor(t *testing.T) {
	for _, amount := range []int64{1, 1000, math.MaxInt64} {
		charge := domain.Charge{AccountID: "customer-account", AmountCents: amount}
		want := []domain.Entry{
			{AccountID: charge.AccountID, Direction: domain.DirectionDebit, AmountCents: amount},
			{AccountID: domain.MerchantSettlementAccount, Direction: domain.DirectionCredit, AmountCents: amount},
		}
		got := domain.EntriesFor(charge)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("EntriesFor(%+v) = %+v, want %+v", charge, got, want)
		}
		if !domain.Balanced(got) {
			t.Errorf("EntriesFor(%+v) produced unbalanced entries: %+v", charge, got)
		}
	}
}

func TestBalanced(t *testing.T) {
	tests := []struct {
		name    string
		entries []domain.Entry
		want    bool
	}{
		{"nil entries", nil, true},
		{"empty entries", []domain.Entry{}, true},
		{"matching debit and credit", []domain.Entry{{Direction: domain.DirectionDebit, AmountCents: 100}, {Direction: domain.DirectionCredit, AmountCents: 100}}, true},
		{"multiple debits and credits", []domain.Entry{{Direction: domain.DirectionDebit, AmountCents: 40}, {Direction: domain.DirectionCredit, AmountCents: 25}, {Direction: domain.DirectionDebit, AmountCents: 60}, {Direction: domain.DirectionCredit, AmountCents: 75}}, true},
		{"debits exceed credits", []domain.Entry{{Direction: domain.DirectionDebit, AmountCents: 101}, {Direction: domain.DirectionCredit, AmountCents: 100}}, false},
		{"credits exceed debits", []domain.Entry{{Direction: domain.DirectionDebit, AmountCents: 100}, {Direction: domain.DirectionCredit, AmountCents: 101}}, false},
		{"debit only", []domain.Entry{{Direction: domain.DirectionDebit, AmountCents: 100}}, false},
		{"credit only", []domain.Entry{{Direction: domain.DirectionCredit, AmountCents: 100}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := domain.Balanced(tt.entries); got != tt.want {
				t.Errorf("Balanced(%+v) = %v, want %v", tt.entries, got, tt.want)
			}
		})
	}
}
