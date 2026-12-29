//go:build integration

package users_test

import (
	"context"
	"testing"

	"Coves/internal/atproto/identity"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type verifiedAccountTickets struct{ acceptingSignupTickets }

func (verifiedAccountTickets) Check(context.Context, string, string, *string) (bool, error) {
	return true, nil
}

func TestFreshAccountPromotion(t *testing.T) {
	for _, path := range []string{"login after move", "terms after move", "login during document outage"} {
		t.Run(path, func(t *testing.T) {
			db := testkit.DB(t)
			ctx := context.Background()
			repo := postgres.NewUserRepository(db)
			label := testkit.UniqueID(t)
			did := "did:plc:" + label
			supplied := label + ".coves.social"
			pds := startHostedAccountPDS(t, did, nil)
			seed := &users.User{DID: did, Handle: "current.example.com", PDSURL: "https://new.example.com", IndexSource: users.IndexSourceAuthorHydration}
			if path == "login after move" {
				seed.Handle = supplied
				seed.PDSURL = pds.URL
			}
			_, err := repo.Create(ctx, seed)
			require.NoError(t, err)
			fresh := &scriptedIdentityResolver{wantDID: did, answer: &identity.Identity{DID: did, Handle: "current.example.com", PDSURL: "https://new.example.com"}}
			cached := &scriptedIdentityResolver{wantDID: did, err: &identity.ErrNotFound{Identifier: did}}
			service := users.NewUserService(repo, cached, pds.URL, verifiedAccountTickets{}, "integration-admin-password", users.WithInstanceDomain("coves.social"), users.WithUncachedIdentityResolver(fresh))
			switch path {
			case "login during document outage":
				fresh.documentErr = context.DeadlineExceeded
				err := service.IndexAuthenticatedUser(ctx, did, supplied, pds.URL)
				assert.ErrorIs(t, err, users.ErrAccountIdentity)
				assert.ErrorIs(t, err, context.DeadlineExceeded)
			case "login after move":
				require.NoError(t, service.IndexAuthenticatedUser(ctx, did, supplied, pds.URL))
			case "terms after move":
				_, err := service.CreateHostedAccount(ctx, users.CreateHostedAccountRequest{
					Handle: supplied, Email: label + "@example.com", Password: "integration-password-1",
					AcceptedTermsVersion: "2026-11-14", SignupTicket: "integration-signup-ticket",
				})
				require.NoError(t, err)
			}
			got, err := repo.GetByDID(ctx, did)
			require.NoError(t, err)
			assert.Equal(t, users.IndexSourceAccount, got.IndexSource)
			assert.Equal(t, "current.example.com", got.Handle)
			assert.Equal(t, "https://new.example.com", got.PDSURL)
			if path == "terms after move" {
				assert.Equal(t, "2026-11-14", got.TermsVersion)
				assert.NotNil(t, got.TermsAcceptedAt)
				var verified bool
				require.NoError(t, db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM user_verifications WHERE did=$1 AND method='email')`, did).Scan(&verified))
				assert.True(t, verified)
			}
			require.NoError(t, repo.Delete(ctx, did))
			require.NoError(t, service.IndexUser(ctx, did, supplied, pds.URL))
			assert.True(t, markerExists(t, db, did))
			assert.False(t, userRowExists(t, db, did))
		})
	}
}
