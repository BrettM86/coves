package signupemail_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"Coves/internal/core/signupemail"
)

// Literal hash vectors for the secret below (see the chunk's conventions).
const (
	rtSecret = "signup-test-cursor-secret-0123456789"

	rtTicketOne     = "dGlja2V0LW9uZS0wMTIzNDU2Nzg5YWJjZGVmZ2hpams"
	rtTicketOneHash = "9542e81ae7eb276f7cef6f7c06257dcfbf8ca80bf9f5c4f73821f3f9ec36a205"
	rtTicketTwo     = "dGlja2V0LXR3by0wMTIzNDU2Nzg5YWJjZGVmZ2hpams"

	rtEmail      = "new.member@example.com"
	rtEmailHash  = "c50e3d5af42bc720ab3adf95eac275a99f8324917ab691c0c7b27297282d77e2"
	rtOtherEmail = "other.member@example.com"

	rtCode      = "042917"
	rtCodeHash  = "b9c6af9a4396b8c92c09cde9ac71d47aade63c73da4847ec3593b85414c8d16d"
	rtWrongCode = "999999"
)

// memTickets is an in-memory TicketRepository with the stored-row rules of
// the Postgres repository: a check runs under one lock and counts the wrong
// code its decision reports, and a claim succeeds only on an unused,
// unvoided, unexpired ticket.
type memTickets struct {
	mu   sync.Mutex
	rows map[string]signupemail.StoredTicket
}

func newMemTickets(rows ...signupemail.StoredTicket) *memTickets {
	m := &memTickets{rows: map[string]signupemail.StoredTicket{}}
	for _, r := range rows {
		m.rows[r.TicketHash] = r
	}
	return m
}

func (m *memTickets) Create(_ context.Context, t signupemail.Ticket) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows[t.TicketHash] = signupemail.StoredTicket{
		TicketHash: t.TicketHash, EmailHash: t.EmailHash, CodeHash: t.CodeHash, ExpiresAt: t.ExpiresAt,
	}
	return nil
}

func (m *memTickets) DeleteExpired(_ context.Context, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for hash, r := range m.rows {
		if r.ExpiresAt.Before(now) {
			delete(m.rows, hash)
		}
	}
	return nil
}

func (m *memTickets) CheckLocked(_ context.Context, ticketHash string, decide func(*signupemail.StoredTicket) (bool, error)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var stored *signupemail.StoredTicket
	if r, ok := m.rows[ticketHash]; ok {
		stored = &r
	}
	wrongCode, err := decide(stored)
	if wrongCode && stored != nil {
		stored.WrongAttempts++
		m.rows[ticketHash] = *stored
	}
	return err
}

func (m *memTickets) Claim(_ context.Context, ticketHash string, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[ticketHash]
	if !ok || r.UsedAt != nil || r.WrongAttempts >= signupemail.MaxWrongCodes || !r.ExpiresAt.After(now) {
		return false, nil
	}
	used := now
	r.UsedAt = &used
	m.rows[ticketHash] = r
	return true, nil
}

func (m *memTickets) Release(_ context.Context, ticketHash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.rows[ticketHash]; ok {
		r.UsedAt = nil
		m.rows[ticketHash] = r
	}
	return nil
}

// stored returns the stored row for ticket one; ok is false when it is gone.
func (m *memTickets) stored() (signupemail.StoredTicket, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[rtTicketOneHash]
	return r, ok
}

func rtPtr(s string) *string { return &s }

// rtRow is ticket one for rtEmail, expiring 10 minutes after rcNow, with the
// code sent unless codeHash is nil.
func rtRow(codeHash *string) signupemail.StoredTicket {
	return signupemail.StoredTicket{
		TicketHash: rtTicketOneHash,
		EmailHash:  rtEmailHash,
		CodeHash:   codeHash,
		ExpiresAt:  rcNow.Add(10 * time.Minute),
	}
}

func newRedeemer(repo signupemail.TicketRepository) *signupemail.TicketRedeemer {
	return signupemail.NewTicketRedeemer(repo, rtSecret, func() time.Time { return rcNow })
}

// B1 (DoD 3, 4, 5): Check's answer for each ticket state, and whether it
// counts a wrong code against the ticket.
func TestTicketRedeemer_Check(t *testing.T) {
	usedAt := rcNow.Add(-time.Minute)
	cases := []struct {
		name         string
		row          *signupemail.StoredTicket // nil: nothing stored
		ticket       string
		email        string
		code         *string
		wantVerified bool
		wantErr      error
		wantAttempts int
	}{
		{name: "code sent and correct", row: ptrRow(rtRow(rtPtr(rtCodeHash))), ticket: rtTicketOne, email: rtEmail, code: rtPtr(rtCode), wantVerified: true},
		{name: "address differs in case and whitespace", row: ptrRow(rtRow(rtPtr(rtCodeHash))), ticket: rtTicketOne, email: "  New.Member@Example.COM ", code: rtPtr(rtCode), wantVerified: true},
		{name: "skipped without code", row: ptrRow(rtRow(nil)), ticket: rtTicketOne, email: rtEmail, code: nil, wantVerified: false},
		{name: "code sent and code absent", row: ptrRow(rtRow(rtPtr(rtCodeHash))), ticket: rtTicketOne, email: rtEmail, code: nil, wantErr: signupemail.ErrCodeRequired},
		{name: "code sent and code empty", row: ptrRow(rtRow(rtPtr(rtCodeHash))), ticket: rtTicketOne, email: rtEmail, code: rtPtr(""), wantErr: signupemail.ErrCodeRequired},
		{name: "skipped with a code", row: ptrRow(rtRow(nil)), ticket: rtTicketOne, email: rtEmail, code: rtPtr(rtCode), wantErr: signupemail.ErrCodeNotExpected},
		{name: "skipped with an empty code", row: ptrRow(rtRow(nil)), ticket: rtTicketOne, email: rtEmail, code: rtPtr(""), wantErr: signupemail.ErrCodeNotExpected},
		{name: "wrong code", row: ptrRow(rtRow(rtPtr(rtCodeHash))), ticket: rtTicketOne, email: rtEmail, code: rtPtr(rtWrongCode), wantErr: signupemail.ErrInvalidCode, wantAttempts: 1},
		{name: "fifth wrong code", row: ptrRow(withAttempts(rtRow(rtPtr(rtCodeHash)), 4)), ticket: rtTicketOne, email: rtEmail, code: rtPtr(rtWrongCode), wantErr: signupemail.ErrInvalidCode, wantAttempts: 5},
		{name: "correct code after five wrong codes", row: ptrRow(withAttempts(rtRow(rtPtr(rtCodeHash)), 5)), ticket: rtTicketOne, email: rtEmail, code: rtPtr(rtCode), wantErr: signupemail.ErrInvalidTicket, wantAttempts: 5},
		{name: "unknown ticket", row: ptrRow(rtRow(rtPtr(rtCodeHash))), ticket: rtTicketTwo, email: rtEmail, code: rtPtr(rtCode), wantErr: signupemail.ErrInvalidTicket},
		{name: "empty ticket", row: ptrRow(rtRow(rtPtr(rtCodeHash))), ticket: "", email: rtEmail, code: rtPtr(rtCode), wantErr: signupemail.ErrInvalidTicket},
		{name: "used ticket", row: ptrRow(withUsedAt(rtRow(rtPtr(rtCodeHash)), usedAt)), ticket: rtTicketOne, email: rtEmail, code: rtPtr(rtCode), wantErr: signupemail.ErrInvalidTicket},
		{name: "other address", row: ptrRow(rtRow(rtPtr(rtCodeHash))), ticket: rtTicketOne, email: rtOtherEmail, code: rtPtr(rtCode), wantErr: signupemail.ErrInvalidTicket},
		{name: "other address with a wrong code", row: ptrRow(rtRow(rtPtr(rtCodeHash))), ticket: rtTicketOne, email: rtOtherEmail, code: rtPtr(rtWrongCode), wantErr: signupemail.ErrInvalidTicket},
		{name: "address that does not normalize", row: ptrRow(rtRow(rtPtr(rtCodeHash))), ticket: rtTicketOne, email: "not-an-address", code: rtPtr(rtCode), wantErr: signupemail.ErrInvalidTicket},
		{name: "expires now", row: ptrRow(withExpiry(rtRow(rtPtr(rtCodeHash)), rcNow)), ticket: rtTicketOne, email: rtEmail, code: rtPtr(rtCode), wantErr: signupemail.ErrExpiredTicket},
		{name: "expired earlier", row: ptrRow(withExpiry(rtRow(rtPtr(rtCodeHash)), rcNow.Add(-time.Second))), ticket: rtTicketOne, email: rtEmail, code: rtPtr(rtCode), wantErr: signupemail.ErrExpiredTicket},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newMemTickets()
			if tc.row != nil {
				repo = newMemTickets(*tc.row)
			}

			verified, err := newRedeemer(repo).Check(context.Background(), tc.ticket, tc.email, tc.code)

			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Fatalf("Check error = %v, want %v", err, tc.wantErr)
			}
			if verified != tc.wantVerified {
				t.Errorf("Check emailVerified = %v, want %v", verified, tc.wantVerified)
			}
			got, ok := repo.stored()
			if !ok {
				t.Fatalf("ticket one is no longer stored")
			}
			if got.WrongAttempts != tc.wantAttempts {
				t.Errorf("wrong_attempts = %d, want %d", got.WrongAttempts, tc.wantAttempts)
			}
			if (got.UsedAt == nil) != (tc.row.UsedAt == nil) {
				t.Errorf("used_at changed from %v to %v; Check must not claim or release", tc.row.UsedAt, got.UsedAt)
			}
		})
	}
}

// B1 (DoD 5): five wrong codes void the ticket, so the correct code then
// answers ErrInvalidTicket, and the stored count stops at five.
func TestTicketRedeemer_FiveWrongCodesVoidTicket(t *testing.T) {
	repo := newMemTickets(rtRow(rtPtr(rtCodeHash)))
	redeemer := newRedeemer(repo)
	ctx := context.Background()

	for attempt := 1; attempt <= signupemail.MaxWrongCodes; attempt++ {
		if _, err := redeemer.Check(ctx, rtTicketOne, rtEmail, rtPtr(rtWrongCode)); !errors.Is(err, signupemail.ErrInvalidCode) {
			t.Fatalf("wrong code %d: Check error = %v, want ErrInvalidCode", attempt, err)
		}
	}
	verified, err := redeemer.Check(ctx, rtTicketOne, rtEmail, rtPtr(rtCode))
	if !errors.Is(err, signupemail.ErrInvalidTicket) {
		t.Fatalf("correct code after five wrong codes: Check error = %v, want ErrInvalidTicket", err)
	}
	if verified {
		t.Errorf("Check emailVerified = true for a voided ticket")
	}
	if got, _ := repo.stored(); got.WrongAttempts != 5 {
		t.Errorf("wrong_attempts = %d, want 5", got.WrongAttempts)
	}
}

// B1: a ticket pruned by DeleteExpired is simply gone and answers
// ErrInvalidTicket, not ErrExpiredTicket.
func TestTicketRedeemer_PrunedTicketIsInvalid(t *testing.T) {
	repo := newMemTickets(withExpiry(rtRow(rtPtr(rtCodeHash)), rcNow.Add(-time.Hour)))
	if err := repo.DeleteExpired(context.Background(), rcNow); err != nil {
		t.Fatalf("DeleteExpired: %v", err)
	}

	_, err := newRedeemer(repo).Check(context.Background(), rtTicketOne, rtEmail, rtPtr(rtCode))

	if !errors.Is(err, signupemail.ErrInvalidTicket) {
		t.Fatalf("Check error = %v, want ErrInvalidTicket", err)
	}
}

// B1: Claim marks a fresh ticket used at the clock's time, refuses a used
// one with ErrInvalidTicket, and Release makes it claimable again.
func TestTicketRedeemer_ClaimAndRelease(t *testing.T) {
	repo := newMemTickets(rtRow(rtPtr(rtCodeHash)))
	redeemer := newRedeemer(repo)
	ctx := context.Background()

	if err := redeemer.Claim(ctx, rtTicketOne); err != nil {
		t.Fatalf("first Claim error = %v, want nil", err)
	}
	got, _ := repo.stored()
	if got.UsedAt == nil || !got.UsedAt.Equal(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("used_at after Claim = %v, want 2026-12-01T10:00:00Z", got.UsedAt)
	}

	if err := redeemer.Claim(ctx, rtTicketOne); !errors.Is(err, signupemail.ErrInvalidTicket) {
		t.Fatalf("Claim of a used ticket error = %v, want ErrInvalidTicket", err)
	}

	if err := redeemer.Release(ctx, rtTicketOne); err != nil {
		t.Fatalf("Release error = %v, want nil", err)
	}
	if got, _ := repo.stored(); got.UsedAt != nil {
		t.Fatalf("used_at after Release = %v, want unset", got.UsedAt)
	}
	if err := redeemer.Claim(ctx, rtTicketOne); err != nil {
		t.Fatalf("Claim after Release error = %v, want nil", err)
	}
}

func ptrRow(r signupemail.StoredTicket) *signupemail.StoredTicket { return &r }

func withAttempts(r signupemail.StoredTicket, n int) signupemail.StoredTicket {
	r.WrongAttempts = n
	return r
}

func withUsedAt(r signupemail.StoredTicket, at time.Time) signupemail.StoredTicket {
	r.UsedAt = &at
	return r
}

func withExpiry(r signupemail.StoredTicket, at time.Time) signupemail.StoredTicket {
	r.ExpiresAt = at
	return r
}
