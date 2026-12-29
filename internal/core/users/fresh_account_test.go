package users

import (
	"context"
	"net/http"
	"testing"
	"time"

	"Coves/internal/atproto/identity"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type accountAnswers struct {
	identity.Resolver
	document               *identity.DeclaredIdentity
	verified               *identity.Identity
	documentErr, verifyErr error
}

func (a accountAnswers) ResolveDeclaredIdentity(_ context.Context, did string) (*identity.DeclaredIdentity, error) {
	if did != hostedDID {
		return nil, &identity.ErrNotFound{Identifier: did}
	}
	return a.document, a.documentErr
}

func (a accountAnswers) Resolve(_ context.Context, did string) (*identity.Identity, error) {
	if did != hostedDID {
		return nil, &identity.ErrNotFound{Identifier: did}
	}
	return a.verified, a.verifyErr
}

func (accountAnswers) Purge(context.Context, string) error { return nil }

type accountRows struct {
	erasureAwareRepo
	rows map[string]User
}

func (r *accountRows) GetByDID(_ context.Context, did string) (*User, error) {
	row, ok := r.rows[did]
	if !ok {
		return nil, ErrUserNotFound
	}
	return &row, nil
}

func (r *accountRows) Create(_ context.Context, u *User) (*User, error) {
	r.rows[u.DID] = *u
	return u, nil
}

func (r *accountRows) CreateAccountWithTerms(ctx context.Context, u *User, _ string, _ time.Time, _ bool) (*User, error) {
	return r.Create(ctx, u)
}

func (r *accountRows) UpdateVerifiedIdentity(ctx context.Context, did, handle, pds string) (*User, error) {
	return r.Create(ctx, &User{DID: did, Handle: handle, PDSURL: pds})
}

func currentAnswers() accountAnswers {
	return accountAnswers{
		document: &identity.DeclaredIdentity{DID: hostedDID, DeclaredHandle: "current.example.com", PDSURL: "https://new.example.com"},
		verified: &identity.Identity{DID: hostedDID, Handle: "current.example.com", PDSURL: "https://new.example.com"},
	}
}

func TestFreshAccountRejectsIncompleteEvidence(t *testing.T) {
	const other = "did:plc:unrelated"
	for _, tc := range []struct {
		name      string
		change    func(*accountAnswers)
		transient bool
	}{
		{"missing document", func(a *accountAnswers) { a.document = nil }, false},
		{"temporary document failure", func(a *accountAnswers) { a.document = nil; a.documentErr = context.DeadlineExceeded }, true},
		{"document subject", func(a *accountAnswers) { a.document.DID = other }, false},
		{"missing endpoint", func(a *accountAnswers) { a.document.PDSURL = "" }, false},
		{"overflow port", func(a *accountAnswers) {
			a.document.PDSURL = "https://pds.example:65536"
			a.verified.PDSURL = a.document.PDSURL
		}, false},
		{"invalid endpoint even when repeated", func(a *accountAnswers) { a.document.PDSURL = "not a URL"; a.verified.PDSURL = "not a URL" }, false},
		{"verification subject", func(a *accountAnswers) { a.verified.DID = other }, false},
		{"declaration only", func(a *accountAnswers) { a.verified.Handle = "handle.invalid" }, false},
		{"temporary verification failure", func(a *accountAnswers) { a.verified = nil; a.verifyErr = context.DeadlineExceeded }, true},
		{"different endpoint", func(a *accountAnswers) { a.verified.PDSURL = "https://another.example.com" }, false},
		{"different handle", func(a *accountAnswers) { a.verified.Handle = "another.example.com" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh := currentAnswers()
			tc.change(&fresh)
			prior := User{DID: hostedDID, Handle: "prior.example.com", PDSURL: "https://prior.example.com"}
			repo := &accountRows{rows: make(map[string]User)}
			service := NewUserService(repo, currentAnswers(), "", nil, "", WithUncachedIdentityResolver(fresh))
			err := service.IndexUser(context.Background(), hostedDID, hostedHandle, "https://supplied.example.com")
			if tc.transient {
				assert.Error(t, err, "cannot report indexing success on temporary failure")
			}
			assert.Empty(t, repo.rows, "unverified input created an account")
			repo.rows[hostedDID] = prior
			_ = service.IndexUser(context.Background(), hostedDID, hostedHandle, "https://supplied.example.com")
			assert.Equal(t, map[string]User{hostedDID: prior}, repo.rows, "unverified input replaced accepted evidence")
		})
	}
}

func TestFreshAccountAdmissionChanged(t *testing.T) {
	repo := &accountRows{rows: make(map[string]User)}
	service := NewUserService(repo, currentAnswers(), "", nil, "", WithUncachedIdentityResolver(currentAnswers()))
	admitted := currentAnswers().verified
	admitted.PDSURL = "https://prior.example.com"
	err := service.IndexUser(RequireAccountIdentity(t.Context(), admitted), hostedDID, admitted.Handle, admitted.PDSURL)
	assert.Error(t, err)
	assert.Empty(t, repo.rows)
}

func TestFreshAccountHostedDiscordance(t *testing.T) {
	repo := &accountRows{rows: make(map[string]User)}
	fresh := currentAnswers()
	fresh.document.DeclaredHandle = hostedHandle
	service := NewUserService(repo, currentAnswers(), "https://signup.example.com", nil, "", WithUncachedIdentityResolver(fresh))
	err := service.(*userService).writeAccountWithTerms(t.Context(), &createdPDSAccount{DID: hostedDID, Handle: hostedHandle}, CreateHostedAccountRequest{AcceptedTermsVersion: CurrentTermsVersion}, true)
	assert.Error(t, err)
	assert.Empty(t, repo.rows)
}

func TestFreshAccountEntryPoints(t *testing.T) {
	for _, path := range []string{"login", "signup", "aggregator creation", "hosted terms"} {
		t.Run(path, func(t *testing.T) {
			ctx := context.Background()
			pds := startFakeSignupPDS(t, http.StatusOK)
			repo := &accountRows{rows: make(map[string]User)}
			stale := accountAnswers{verified: &identity.Identity{DID: hostedDID, Handle: hostedHandle, PDSURL: pds.server.URL}}
			service := NewUserService(repo, stale, pds.server.URL, nil, "", WithUncachedIdentityResolver(currentAnswers()))
			switch path {
			case "login":
				require.NoError(t, service.IndexAuthenticatedUser(ctx, hostedDID, hostedHandle, pds.server.URL))
			case "signup":
				_, err := service.RegisterAccount(ctx, RegisterAccountRequest{Handle: hostedHandle, Email: emailSentinel, Password: passwordSentinel})
				require.NoError(t, err)
			case "aggregator creation":
				_, err := service.CreateUser(ctx, CreateUserRequest{DID: hostedDID, Handle: hostedHandle, PDSURL: pds.server.URL})
				require.NoError(t, err)
			case "hosted terms":
				require.NoError(t, service.(*userService).writeAccountWithTerms(ctx, &createdPDSAccount{DID: hostedDID, Handle: hostedHandle}, CreateHostedAccountRequest{AcceptedTermsVersion: CurrentTermsVersion}, true))
			}
			require.Len(t, repo.rows, 1)
			got := repo.rows[hostedDID]
			assert.Equal(t, "current.example.com", got.Handle)
			assert.Equal(t, "https://new.example.com", got.PDSURL)
		})
	}
}
