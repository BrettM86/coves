//go:build integration

package aggregator

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"Coves/internal/atproto/identity"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"
)

const movedRegistrantPDS = "https://moved.example.com"

type registrationMove struct {
	*fakeIdentityResolver
	failure string
	checks  int
}

func (r *registrationMove) ResolveDeclaredIdentity(_ context.Context, did string) (*identity.DeclaredIdentity, error) {
	if r.checks > 0 || !strings.HasPrefix(r.failure, "recheck") {
		r.identities[did] = &identity.Identity{DID: did, Handle: registrantHandle, PDSURL: movedRegistrantPDS}
	}
	return &identity.DeclaredIdentity{DID: did, DeclaredHandle: registrantHandle, PDSURL: r.identities[did].PDSURL}, nil
}

func (r *registrationMove) Resolve(ctx context.Context, did string) (*identity.Identity, error) {
	r.checks++
	if r.checks == 1 && strings.HasPrefix(r.failure, "recheck") {
		return r.fakeIdentityResolver.Resolve(ctx, did)
	}
	if r.failure == "timeout" || r.failure == "recheck timeout" {
		return nil, context.DeadlineExceeded
	}
	if r.failure != "" && r.failure != "recheck" {
		r.identities[did].Handle = identity.InvalidHandle
	}
	return r.fakeIdentityResolver.Resolve(ctx, did)
}

func TestRegisterVerifiedMoveBeforeRefusal(t *testing.T) {
	for _, tc := range []struct {
		servedDID, refusal, oldHandle string
		status, usersAfter            int
	}{
		{registrantDID, "AlreadyRegistered", "old.example.com", http.StatusConflict, 1},
		{"did:plc:somebodyelse", "DomainVerificationFailed", "", http.StatusUnauthorized, 0},
	} {
		t.Run(tc.refusal, func(t *testing.T) {
			ctx, db := t.Context(), testkit.DB(t)
			repo := postgres.NewUserRepository(db)
			if tc.oldHandle != "" {
				_, err := repo.Create(ctx, &users.User{DID: registrantDID, Handle: tc.oldHandle, PDSURL: "https://old.example.com"})
				require.NoError(t, err)
				_, err = db.ExecContext(ctx, `UPDATE account_identities SET paired=true WHERE did=$1`, registrantDID)
				require.NoError(t, err)
			} else {
				_, err := db.ExecContext(ctx, `INSERT INTO account_identities(did,handle,pds_url) VALUES($1,'','https://old.example.com')`, registrantDID)
				require.NoError(t, err)
			}
			f := newRegisterFixture(t, wellKnownServing(tc.servedDID))
			fresh := &registrationMove{fakeIdentityResolver: f.resolver}
			f.handler.userService = users.NewUserService(repo, f.resolver, "", nil, "", users.WithUncachedIdentityResolver(fresh))
			f.handler.uncachedIdentityResolver = fresh
			assertRegisterError(t, f.register(t, registrantDID, f.domain), tc.status, tc.refusal)

			var endpoint, handle string
			var paired bool
			var count int
			require.NoError(t, db.QueryRowContext(ctx, `SELECT pds_url,handle,paired,(SELECT count(*) FROM users WHERE did=$1)
				FROM account_identities WHERE did=$1`, registrantDID).Scan(&endpoint, &handle, &paired, &count))
			require.Equal(t, tc.usersAfter, count)
			require.Equal(t, tc.oldHandle, handle)
			require.Equal(t, movedRegistrantPDS, endpoint)
			require.False(t, paired)
		})
	}
}

func TestRegisterRefusalEndpoint(t *testing.T) {
	for _, scenario := range []string{"timeout", "invalid", "recheck", "unknown", "recheck timeout", "recheck invalid", "unknown recheck timeout", "unknown recheck invalid"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, db := t.Context(), testkit.DB(t)
			unknown := strings.HasPrefix(scenario, "unknown")
			if !unknown {
				_, err := db.ExecContext(ctx, `INSERT INTO account_identities(did,handle,pds_url) VALUES($1,'','https://old.example.com')`, registrantDID)
				require.NoError(t, err)
			}
			f := newRegisterFixture(t, wellKnownServing(registrantDID))
			fresh := &registrationMove{fakeIdentityResolver: f.resolver, failure: strings.TrimPrefix(scenario, "unknown ")}
			f.handler.userService = users.NewUserService(postgres.NewUserRepository(db), f.resolver, "", nil, "", users.WithUncachedIdentityResolver(fresh))
			f.handler.uncachedIdentityResolver = fresh
			rec := f.register(t, registrantDID, f.domain)
			require.GreaterOrEqual(t, rec.Code, 400)
			if strings.HasPrefix(fresh.failure, "recheck") {
				require.Equal(t, 2, fresh.checks)
			} else {
				require.Equal(t, 1, fresh.checks)
			}
			var count int
			require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE did=$1`, registrantDID).Scan(&count))
			require.Zero(t, count)
			if unknown {
				require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM account_identities WHERE did=$1`, registrantDID).Scan(&count))
				require.Zero(t, count)
				return
			}
			var endpoint string
			require.NoError(t, db.QueryRowContext(ctx, `SELECT pds_url FROM account_identities WHERE did=$1`, registrantDID).Scan(&endpoint))
			require.Equal(t, movedRegistrantPDS, endpoint)
		})
	}
}
