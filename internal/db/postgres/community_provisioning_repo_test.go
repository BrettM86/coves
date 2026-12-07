//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"Coves/internal/core/communities"
	"Coves/internal/crypto/credentialcipher/credentialciphertest"
	"Coves/tests/testkit"
)

// TestCommunityRepository_AttachHostedCredentials covers the step that makes a
// community hosted after the firehose consumer won the race and indexed its row
// without credentials: credentials attach only to a credential-less row this
// host owns, and never overwrite a finished community or another host's row.
func TestCommunityRepository_AttachHostedCredentials(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	repo := NewCommunityRepository(db, credentialciphertest.Fixed())
	ctx := context.Background()
	pdsURL := testkit.Endpoints().PDS.BaseURL

	const thisHost = "did:web:coves.local"

	newRow := func(t *testing.T, id, hostedBy string) *communities.Community {
		t.Helper()
		did := "did:plc:attach" + id
		return &communities.Community{
			DID:          did,
			Handle:       fmt.Sprintf("!%s@coves.local", id),
			Name:         id,
			OwnerDID:     did,
			CreatedByDID: "did:plc:creator" + id,
			HostedByDID:  hostedBy,
			Visibility:   "public",
			CreatedAt:    time.Now(),
			UpdatedAt:    time.Now(),
		}
	}
	withCredentials := func(c *communities.Community, prefix string) *communities.Community {
		attached := *c
		attached.HostedByDID = thisHost
		attached.PDSEmail = prefix + "@communities.coves.local"
		attached.PDSPassword = prefix + "-password"
		attached.PDSAccessToken = prefix + "-access-token"
		attached.PDSRefreshToken = prefix + "-refresh-token"
		attached.PDSURL = pdsURL
		return &attached
	}

	t.Run("attaches to a credential-less row of this host", func(t *testing.T) {
		row := newRow(t, testkit.UniqueIDWithPrefix(t, "attachok"), thisHost)
		if _, err := repo.Create(ctx, row); err != nil {
			t.Fatalf("create credential-less row: %v", err)
		}

		if err := repo.AttachHostedCredentials(ctx, withCredentials(row, "attached")); err != nil {
			t.Fatalf("AttachHostedCredentials: %v", err)
		}

		got, err := repo.GetByDID(ctx, row.DID)
		if err != nil {
			t.Fatalf("GetByDID: %v", err)
		}
		want := [5]string{"attached@communities.coves.local", "attached-password", "attached-access-token", "attached-refresh-token", pdsURL}
		if have := [5]string{got.PDSEmail, got.PDSPassword, got.PDSAccessToken, got.PDSRefreshToken, got.PDSURL}; have != want {
			t.Errorf("stored credentials after attach = %q, want %q", have, want)
		}

		dids, err := NewHostedCommunityQuery(db).HostedCommunityDIDs(ctx)
		if err != nil {
			t.Fatalf("HostedCommunityDIDs: %v", err)
		}
		if !slices.Contains(dids, row.DID) {
			t.Errorf("community %s is not hosted after AttachHostedCredentials", row.DID)
		}
	})

	tests := []struct {
		name string
		// rowHostedBy is the stored row's hosted_by_did; empty means no row exists.
		rowHostedBy       string
		rowHasCredentials bool
		wantErr           error
		// wantStored is the PDS refresh token the row must still hold afterwards.
		wantStored string
	}{
		{
			name:              "row already has credentials",
			rowHostedBy:       thisHost,
			rowHasCredentials: true,
			wantErr:           communities.ErrCommunityCredentialsConflict,
			wantStored:        "original-refresh-token",
		},
		{
			name:        "row hosted by another instance",
			rowHostedBy: "did:web:elsewhere.example",
			wantErr:     communities.ErrCommunityCredentialsConflict,
			wantStored:  "",
		},
		{
			name:    "no row",
			wantErr: communities.ErrCommunityNotFound,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			row := newRow(t, testkit.UniqueIDWithPrefix(t, "attachno"), tc.rowHostedBy)
			if tc.rowHostedBy != "" {
				stored := row
				if tc.rowHasCredentials {
					stored = withCredentials(row, "original")
				}
				if _, err := repo.Create(ctx, stored); err != nil {
					t.Fatalf("create row: %v", err)
				}
			}

			err := repo.AttachHostedCredentials(ctx, withCredentials(row, "intruder"))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("AttachHostedCredentials error = %v, want %v", err, tc.wantErr)
			}

			if tc.rowHostedBy == "" {
				return
			}
			got, err := repo.GetByDID(ctx, row.DID)
			if err != nil {
				t.Fatalf("GetByDID: %v", err)
			}
			if got.PDSRefreshToken != tc.wantStored {
				t.Errorf("stored refresh token = %q, want %q", got.PDSRefreshToken, tc.wantStored)
			}
		})
	}
}

// TestCommunityRepository_ProvisioningAccounts covers the record that holds a
// community PDS account's generated credentials from before createAccount until
// the community row stores them. It must round-trip by handle, refuse a second
// account for one handle, delete cleanly, and never store the password in
// cleartext.
func TestCommunityRepository_ProvisioningAccounts(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	repo := NewCommunityRepository(db, credentialciphertest.Fixed())
	ctx := context.Background()

	id := testkit.UniqueIDWithPrefix(t, "prov")
	handle := "c-" + id + ".communities.coves.local"
	account := newProvisioningAccount(id, "did:plc:creator"+id, "did:web:coves.local")

	if err := repo.SaveProvisioningAccount(ctx, account); err != nil {
		t.Fatalf("SaveProvisioningAccount: %v", err)
	}

	got, err := repo.GetProvisioningAccountByHandle(ctx, handle)
	switch {
	case err != nil:
		t.Errorf("GetProvisioningAccountByHandle: %v", err)
	case got == nil:
		t.Errorf("GetProvisioningAccountByHandle returned no account and no error")
	default:
		have := [7]string{got.Handle, got.Name, got.CreatedByDID, got.HostedByDID, got.PDSURL, got.PDSEmail, got.PDSPassword}
		want := [7]string{handle, id, "did:plc:creator" + id, "did:web:coves.local", testkit.Endpoints().PDS.BaseURL, "c-" + id + "@communities.coves.local", "generated-password-" + id}
		if have != want {
			t.Errorf("provisioning account = %q, want %q", have, want)
		}
		if got.CreatedAt.IsZero() {
			t.Errorf("provisioning account CreatedAt is zero")
		}
	}

	second := *account
	second.CreatedByDID = "did:plc:other" + id
	second.PDSPassword = "another-password-" + id
	if err := repo.SaveProvisioningAccount(ctx, &second); !errors.Is(err, communities.ErrProvisioningAccountExists) {
		t.Errorf("second SaveProvisioningAccount for one handle error = %v, want %v", err, communities.ErrProvisioningAccountExists)
	}

	var sealed []byte
	if err := db.QueryRowContext(ctx,
		`SELECT pds_password_encrypted FROM community_provisioning_accounts WHERE handle = $1`, handle,
	).Scan(&sealed); err != nil {
		t.Errorf("read raw pds_password_encrypted: %v", err)
	} else if len(sealed) == 0 || string(sealed) == "generated-password-"+id {
		t.Errorf("pds_password_encrypted = %q, want non-empty ciphertext that is not the cleartext password", sealed)
	}

	if err := repo.DeleteProvisioningAccount(ctx, handle); err != nil {
		t.Errorf("DeleteProvisioningAccount: %v", err)
	}
	if _, err := repo.GetProvisioningAccountByHandle(ctx, handle); !errors.Is(err, communities.ErrProvisioningAccountNotFound) {
		t.Errorf("GetProvisioningAccountByHandle after delete error = %v, want %v", err, communities.ErrProvisioningAccountNotFound)
	}
}

// newProvisioningAccount is the provisioning account fixture for handle
// "c-<id>.communities.coves.local", created by createdBy and hosted by hostedBy.
func newProvisioningAccount(id, createdBy, hostedBy string) *communities.ProvisioningAccount {
	return &communities.ProvisioningAccount{
		Handle:       "c-" + id + ".communities.coves.local",
		Name:         id,
		CreatedByDID: createdBy,
		HostedByDID:  hostedBy,
		PDSURL:       testkit.Endpoints().PDS.BaseURL,
		PDSEmail:     "c-" + id + "@communities.coves.local",
		PDSPassword:  "generated-password-" + id,
	}
}

// creationLimitThisHost is the instance DID the creation-limit fixtures host
// their communities on.
const creationLimitThisHost = "did:web:coves.local"

// creationLimitRow is one row a creation-limit count may see: either a
// finished community or a pending provisioning account, aged by the database
// clock.
type creationLimitRow struct {
	// id makes the handle "c-<id>.communities.coves.local"; rows sharing an id
	// share a handle (a finished community with a leftover provisioning row).
	id        string
	createdBy string
	// hostedBy defaults to creationLimitThisHost.
	hostedBy string
	// community is true for a communities row, false for a provisioning row.
	community bool
	// uncredentialed makes a communities row without stored PDS credentials:
	// the row the firehose consumer indexes from a profile record, which
	// anyone on the instance's domain can publish. Communities rows have
	// credentials (are hosted by this instance) unless this is set.
	uncredentialed bool
	// age is a Postgres interval subtracted from now(), e.g. "23 hours".
	age string
}

// seedCreationLimitRows writes rows and backdates their created_at against
// the database clock.
func seedCreationLimitRows(t *testing.T, ctx context.Context, db *sql.DB, repo communities.Repository, rows []creationLimitRow) {
	t.Helper()
	for _, row := range rows {
		hostedBy := row.hostedBy
		if hostedBy == "" {
			hostedBy = creationLimitThisHost
		}
		account := newProvisioningAccount(row.id, row.createdBy, hostedBy)
		if !row.community {
			if err := repo.SaveProvisioningAccount(ctx, account); err != nil {
				t.Fatalf("seed provisioning row %s: %v", row.id, err)
			}
			if _, err := db.ExecContext(ctx,
				`UPDATE community_provisioning_accounts SET created_at = now() - $2::interval WHERE handle = $1`,
				account.Handle, row.age); err != nil {
				t.Fatalf("backdate provisioning row %s: %v", row.id, err)
			}
			continue
		}
		did := "did:plc:limit" + row.id
		community := &communities.Community{
			DID:          did,
			Handle:       account.Handle,
			Name:         row.id,
			OwnerDID:     did,
			CreatedByDID: row.createdBy,
			HostedByDID:  hostedBy,
			Visibility:   "public",
			CreatedAt:    time.Now(),
			UpdatedAt:    time.Now(),
		}
		if !row.uncredentialed {
			community.PDSEmail = account.PDSEmail
			community.PDSPassword = account.PDSPassword
			community.PDSAccessToken = "access-token-" + row.id
			community.PDSRefreshToken = "refresh-token-" + row.id
			community.PDSURL = account.PDSURL
		}
		if _, err := repo.Create(ctx, community); err != nil {
			t.Fatalf("seed community row %s: %v", row.id, err)
		}
		if _, err := db.ExecContext(ctx,
			`UPDATE communities SET created_at = now() - $2::interval WHERE did = $1`,
			did, row.age); err != nil {
			t.Fatalf("backdate community row %s: %v", row.id, err)
		}
	}
}

// assertCreationLimitRefusal checks err is a *CreationLimitError with the
// given code and limit, and that the refused account was not saved.
func assertCreationLimitRefusal(t *testing.T, ctx context.Context, repo communities.Repository, err error, account *communities.ProvisioningAccount, wantCode communities.CreationLimitCode, wantLimit int) {
	t.Helper()
	var limitErr *communities.CreationLimitError
	if !errors.As(err, &limitErr) {
		t.Fatalf("ReserveProvisioningAccount error = %v, want *CreationLimitError %q", err, wantCode)
	}
	if limitErr.Code != wantCode || limitErr.Limit != wantLimit {
		t.Errorf("CreationLimitError = {Code: %q, Limit: %d}, want {Code: %q, Limit: %d}", limitErr.Code, limitErr.Limit, wantCode, wantLimit)
	}
	if _, getErr := repo.GetProvisioningAccountByHandle(ctx, account.Handle); !errors.Is(getErr, communities.ErrProvisioningAccountNotFound) {
		t.Errorf("refused account lookup error = %v, want %v (nothing persisted)", getErr, communities.ErrProvisioningAccountNotFound)
	}
}

// assertReservationSaved checks the reservation succeeded and the account is
// readable with its credentials intact.
func assertReservationSaved(t *testing.T, ctx context.Context, repo communities.Repository, err error, account *communities.ProvisioningAccount) {
	t.Helper()
	if err != nil {
		t.Fatalf("ReserveProvisioningAccount: %v", err)
	}
	got, getErr := repo.GetProvisioningAccountByHandle(ctx, account.Handle)
	if getErr != nil {
		t.Fatalf("GetProvisioningAccountByHandle after reserve: %v", getErr)
	}
	have := [6]string{got.Name, got.CreatedByDID, got.HostedByDID, got.PDSURL, got.PDSEmail, got.PDSPassword}
	want := [6]string{account.Name, account.CreatedByDID, account.HostedByDID, account.PDSURL, account.PDSEmail, account.PDSPassword}
	if have != want {
		t.Errorf("reserved account = %q, want %q", have, want)
	}
}

// TestCommunityRepository_ReserveProvisioningAccount_AccountWeekly covers the
// per-account limit: finished local communities and pending provisioning rows
// the creator made in the last 7 days both count, a finished community with
// a leftover provisioning row counts once, and old rows, other creators' rows
// and communities hosted elsewhere do not count.
func TestCommunityRepository_ReserveProvisioningAccount_AccountWeekly(t *testing.T) {
	t.Parallel()
	const creator = "did:plc:limitcreator"
	const other = "did:plc:limitother"

	tests := []struct {
		name   string
		rows   []creationLimitRow
		limits communities.CreationLimits
		// wantCode empty means the reservation must succeed.
		wantCode  communities.CreationLimitCode
		wantLimit int
	}{
		{
			name: "two communities and one pending at limit three refuse",
			rows: []creationLimitRow{
				{id: "acct-c1", createdBy: creator, community: true, age: "2 hours"},
				{id: "acct-c2", createdBy: creator, community: true, age: "3 days"},
				{id: "acct-p1", createdBy: creator, age: "6 days"},
			},
			limits:    communities.CreationLimits{PerAccountPerWeek: 3, InstancePerHour: 1000},
			wantCode:  communities.CreationLimitAccountWeekly,
			wantLimit: 3,
		},
		{
			name: "account limit is checked before the instance limit",
			rows: []creationLimitRow{
				{id: "both-c1", createdBy: creator, community: true, age: "10 minutes"},
				{id: "both-p1", createdBy: creator, age: "20 minutes"},
			},
			limits:    communities.CreationLimits{PerAccountPerWeek: 2, InstancePerHour: 2},
			wantCode:  communities.CreationLimitAccountWeekly,
			wantLimit: 2,
		},
		{
			name: "old rows other creators and other hosts do not count",
			rows: []creationLimitRow{
				{id: "under-c1", createdBy: creator, community: true, age: "3 hours"},
				{id: "under-p1", createdBy: creator, age: "1 hour"},
				{id: "under-oldc", createdBy: creator, community: true, age: "8 days"},
				{id: "under-oldp", createdBy: creator, age: "8 days"},
				{id: "under-otherc", createdBy: other, community: true, age: "1 hour"},
				{id: "under-otherp", createdBy: other, age: "1 hour"},
				{id: "under-remote", createdBy: creator, hostedBy: "did:web:elsewhere.example", community: true, age: "1 hour"},
			},
			limits: communities.CreationLimits{PerAccountPerWeek: 3, InstancePerHour: 1000},
		},
		{
			name: "rows just inside seven days count",
			rows: []creationLimitRow{
				{id: "edge-c1", createdBy: creator, community: true, age: "6 days 23 hours"},
				{id: "edge-p1", createdBy: creator, age: "6 days 23 hours"},
			},
			limits:    communities.CreationLimits{PerAccountPerWeek: 2, InstancePerHour: 1000},
			wantCode:  communities.CreationLimitAccountWeekly,
			wantLimit: 2,
		},
		{
			name: "rows just past seven days do not count",
			rows: []creationLimitRow{
				{id: "edgeold-c1", createdBy: creator, community: true, age: "7 days 1 hour"},
				{id: "edgeold-p1", createdBy: creator, age: "7 days 1 hour"},
			},
			limits: communities.CreationLimits{PerAccountPerWeek: 1, InstancePerHour: 1000},
		},
		{
			name: "a finished community with a leftover provisioning row counts once",
			rows: []creationLimitRow{
				{id: "dedupe-c1", createdBy: creator, community: true, age: "2 hours"},
				{id: "dedupe-c2", createdBy: creator, community: true, age: "3 hours"},
				{id: "dedupe-c2", createdBy: creator, age: "3 hours"},
			},
			limits: communities.CreationLimits{PerAccountPerWeek: 3, InstancePerHour: 1000},
		},
		{
			name: "a local-claiming community without credentials does not count",
			rows: []creationLimitRow{
				{id: "forged-c1", createdBy: creator, community: true, uncredentialed: true, age: "1 hour"},
			},
			limits: communities.CreationLimits{PerAccountPerWeek: 1, InstancePerHour: 1000},
		},
		{
			name: "a pending row with an uncredentialed community of its handle counts once",
			rows: []creationLimitRow{
				{id: "race-c1", createdBy: creator, community: true, uncredentialed: true, age: "30 minutes"},
				{id: "race-c1", createdBy: creator, age: "30 minutes"},
			},
			limits:    communities.CreationLimits{PerAccountPerWeek: 1, InstancePerHour: 1000},
			wantCode:  communities.CreationLimitAccountWeekly,
			wantLimit: 1,
		},
		{
			name: "a zero account limit is not enforced",
			rows: []creationLimitRow{
				{id: "zeroacct-c1", createdBy: creator, community: true, age: "2 hours"},
				{id: "zeroacct-p1", createdBy: creator, age: "3 hours"},
			},
			limits: communities.CreationLimits{PerAccountPerWeek: 0, InstancePerHour: 1000},
		},
		{
			name: "a zero instance limit is not enforced",
			rows: []creationLimitRow{
				{id: "zeroinst-c1", createdBy: other, community: true, age: "10 minutes"},
				{id: "zeroinst-p1", createdBy: other, age: "20 minutes"},
			},
			limits: communities.CreationLimits{PerAccountPerWeek: 1000, InstancePerHour: 0},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testkit.DB(t)
			repo := NewCommunityRepository(db, credentialciphertest.Fixed())
			ctx := context.Background()
			seedCreationLimitRows(t, ctx, db, repo, tc.rows)

			account := newProvisioningAccount("acct-new", creator, creationLimitThisHost)
			err := repo.ReserveProvisioningAccount(ctx, account, tc.limits)
			if tc.wantCode != "" {
				assertCreationLimitRefusal(t, ctx, repo, err, account, tc.wantCode, tc.wantLimit)
				return
			}
			assertReservationSaved(t, ctx, repo, err, account)
		})
	}
}

// countedCreate names one seeded row whose stored created_at
// ListRecentCommunityCreateTimes must return: a communities row (community
// true) or a provisioning row with handle "c-<id>.communities.coves.local".
type countedCreate struct {
	id        string
	community bool
}

// storedCreatedAt reads the created_at the database stored for a seeded row.
func storedCreatedAt(t *testing.T, ctx context.Context, db *sql.DB, row countedCreate) time.Time {
	t.Helper()
	query := `SELECT created_at FROM community_provisioning_accounts WHERE handle = $1`
	key := "c-" + row.id + ".communities.coves.local"
	if row.community {
		query = `SELECT created_at FROM communities WHERE did = $1`
		key = "did:plc:limit" + row.id
	}
	var createdAt time.Time
	if err := db.QueryRowContext(ctx, query, key).Scan(&createdAt); err != nil {
		t.Fatalf("read stored created_at of %+v: %v", row, err)
	}
	return createdAt
}

// TestCommunityRepository_ListRecentCommunityCreateTimes covers the read
// behind the creation allowance: it returns, ascending, the created_at of
// exactly the creates ReserveProvisioningAccount counts against the creator.
func TestCommunityRepository_ListRecentCommunityCreateTimes(t *testing.T) {
	t.Parallel()
	const creator = "did:plc:listcreator"
	const other = "did:plc:listother"

	tests := []struct {
		name string
		rows []creationLimitRow
		// reservations are ids reserved for creator through
		// ReserveProvisioningAccount with a per-account limit of 2 before the
		// list; when set, a further reservation after the list must be refused.
		reservations []string
		// want lists the counted rows in ascending created_at order.
		want []countedCreate
	}{
		{
			name: "no rows lists nothing",
		},
		{
			name: "only excluded rows lists nothing",
			rows: []creationLimitRow{
				{id: "excl-oldc", createdBy: creator, community: true, age: "8 days"},
				{id: "excl-oldp", createdBy: creator, age: "8 days"},
				{id: "excl-otherc", createdBy: other, community: true, age: "1 day"},
				{id: "excl-otherp", createdBy: other, age: "1 day"},
				{id: "excl-remote", createdBy: creator, hostedBy: "did:web:elsewhere.example", community: true, age: "1 day"},
				{id: "excl-forged", createdBy: creator, community: true, uncredentialed: true, age: "1 day"},
			},
		},
		{
			name: "counted rows are listed ascending and excluded rows are not",
			rows: []creationLimitRow{
				{id: "mix-c1", createdBy: creator, community: true, age: "1 day"},
				{id: "mix-p1", createdBy: creator, age: "6 days"},
				// A finished community with its leftover provisioning row
				// counts once, at the community's created_at.
				{id: "mix-done", createdBy: creator, community: true, age: "3 days"},
				{id: "mix-done", createdBy: creator, age: "4 days"},
				{id: "mix-oldc", createdBy: creator, community: true, age: "8 days"},
				{id: "mix-oldp", createdBy: creator, age: "8 days"},
				{id: "mix-otherc", createdBy: other, community: true, age: "2 days"},
				{id: "mix-otherp", createdBy: other, age: "2 days"},
				{id: "mix-remote", createdBy: creator, hostedBy: "did:web:elsewhere.example", community: true, age: "2 days"},
				{id: "mix-forged", createdBy: creator, community: true, uncredentialed: true, age: "2 days"},
			},
			want: []countedCreate{
				{id: "mix-p1"},
				{id: "mix-done", community: true},
				{id: "mix-c1", community: true},
			},
		},
		{
			name: "a pending row with an uncredentialed community of its handle is listed once",
			rows: []creationLimitRow{
				{id: "race-c1", createdBy: creator, community: true, uncredentialed: true, age: "1 day"},
				{id: "race-c1", createdBy: creator, age: "2 days"},
			},
			want: []countedCreate{{id: "race-c1"}},
		},
		{
			name:         "two reservations at limit two are listed and the next is refused",
			reservations: []string{"cons-r1", "cons-r2"},
			want:         []countedCreate{{id: "cons-r1"}, {id: "cons-r2"}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testkit.DB(t)
			repo := NewCommunityRepository(db, credentialciphertest.Fixed())
			ctx := context.Background()
			seedCreationLimitRows(t, ctx, db, repo, tc.rows)

			limits := communities.CreationLimits{PerAccountPerWeek: 2, InstancePerHour: 1000}
			for _, id := range tc.reservations {
				account := newProvisioningAccount(id, creator, creationLimitThisHost)
				assertReservationSaved(t, ctx, repo, repo.ReserveProvisioningAccount(ctx, account, limits), account)
			}

			got, err := repo.ListRecentCommunityCreateTimes(ctx, creator, creationLimitThisHost)
			if err != nil {
				t.Fatalf("ListRecentCommunityCreateTimes: %v", err)
			}
			want := make([]time.Time, len(tc.want))
			for i, row := range tc.want {
				want[i] = storedCreatedAt(t, ctx, db, row)
			}
			if !slices.EqualFunc(got, want, time.Time.Equal) {
				t.Errorf("ListRecentCommunityCreateTimes = %v (%d times), want %v (%d times)", got, len(got), want, len(want))
			}

			if len(tc.reservations) > 0 {
				account := newProvisioningAccount("cons-next", creator, creationLimitThisHost)
				err := repo.ReserveProvisioningAccount(ctx, account, limits)
				assertCreationLimitRefusal(t, ctx, repo, err, account, communities.CreationLimitAccountWeekly, 2)
			}
		})
	}
}

// TestCommunityRepository_WeeklyWindowIsExactly168Hours covers the length of
// the per-account window: 168 hours of elapsed time, not seven calendar days in
// the session time zone, which are an hour shorter across a spring-forward
// change. The session time zone is a POSIX rule built from the database clock
// so that a spring-forward change always falls three to four days before now,
// whatever the date the test runs on.
func TestCommunityRepository_WeeklyWindowIsExactly168Hours(t *testing.T) {
	t.Parallel()
	const creator = "did:plc:dstcreator"
	db := testkit.DB(t)
	repo := NewCommunityRepository(db, credentialciphertest.Fixed())
	ctx := context.Background()

	var databaseNow time.Time
	if err := db.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&databaseNow); err != nil {
		t.Fatalf("read the database clock: %v", err)
	}
	// Standard time UTC+0, daylight time UTC+1. Daylight time starts at 00:00
	// on the UTC day three days ago (zero-based day of year, leap days
	// counted) and ends 180 days later, far outside the window.
	springForwardDay := databaseNow.UTC().AddDate(0, 0, -3).YearDay() - 1
	timeZone := fmt.Sprintf("AAA0BBB,%d/0,%d/0", springForwardDay, (springForwardDay+180)%365)
	var databaseName string
	if err := db.QueryRowContext(ctx, `SELECT current_database()`).Scan(&databaseName); err != nil {
		t.Fatalf("read the database name: %v", err)
	}
	if _, err := db.ExecContext(ctx, fmt.Sprintf(`ALTER DATABASE %q SET TimeZone = '%s'`, databaseName, timeZone)); err != nil {
		t.Fatalf("set the database time zone: %v", err)
	}
	// Drop pooled connections so every later connection starts with the
	// database's time zone.
	db.SetMaxIdleConns(0)
	var calendarWeekSeconds float64
	if err := db.QueryRowContext(ctx,
		`WITH clock AS (SELECT clock_timestamp() AS now)
		 SELECT extract(epoch FROM now - (now - interval '7 days')) FROM clock`).Scan(&calendarWeekSeconds); err != nil {
		t.Fatalf("measure a calendar week: %v", err)
	}
	if calendarWeekSeconds != 167*3600 {
		t.Fatalf("fixture: with session time zone %q seven calendar days should be 167 hours, got %v seconds", timeZone, calendarWeekSeconds)
	}

	seedCreationLimitRows(t, ctx, db, repo, []creationLimitRow{
		{id: "dst-c", createdBy: creator, community: true, age: "167 hours 40 minutes"},
		{id: "dst-p", createdBy: creator, age: "167 hours 20 minutes"},
		{id: "dst-old", createdBy: creator, age: "168 hours 30 minutes"},
	})

	got, err := repo.ListRecentCommunityCreateTimes(ctx, creator, creationLimitThisHost)
	if err != nil {
		t.Fatalf("ListRecentCommunityCreateTimes: %v", err)
	}
	want := []time.Time{
		storedCreatedAt(t, ctx, db, countedCreate{id: "dst-c", community: true}),
		storedCreatedAt(t, ctx, db, countedCreate{id: "dst-p"}),
	}
	if !slices.EqualFunc(got, want, time.Time.Equal) {
		t.Errorf("ListRecentCommunityCreateTimes = %v (%d times), want %v (%d times)", got, len(got), want, len(want))
	}

	limits := communities.CreationLimits{PerAccountPerWeek: 2, InstancePerHour: 1000}
	account := newProvisioningAccount("dst-next", creator, creationLimitThisHost)
	err = repo.ReserveProvisioningAccount(ctx, account, limits)
	assertCreationLimitRefusal(t, ctx, repo, err, account, communities.CreationLimitAccountWeekly, 2)
}

// TestCommunityRepository_ReserveProvisioningAccount_InstanceHourly covers the
// instance-wide limit: every creator's local communities and pending
// provisioning rows from the last hour count; older rows and communities
// hosted elsewhere do not.
func TestCommunityRepository_ReserveProvisioningAccount_InstanceHourly(t *testing.T) {
	t.Parallel()
	const newCreator = "did:plc:limitnewcreator"

	tests := []struct {
		name      string
		rows      []creationLimitRow
		wantCode  communities.CreationLimitCode
		wantLimit int
	}{
		{
			name: "three rows from several creators in the last hour refuse",
			rows: []creationLimitRow{
				{id: "inst-a", createdBy: "did:plc:limita", community: true, age: "10 minutes"},
				{id: "inst-b", createdBy: "did:plc:limitb", age: "20 minutes"},
				{id: "inst-c", createdBy: "did:plc:limitc", community: true, age: "50 minutes"},
			},
			wantCode:  communities.CreationLimitInstanceHourly,
			wantLimit: 3,
		},
		{
			name: "rows older than an hour and remote communities do not count",
			rows: []creationLimitRow{
				{id: "instu-a", createdBy: "did:plc:limita", community: true, age: "10 minutes"},
				{id: "instu-b", createdBy: "did:plc:limitb", age: "20 minutes"},
				{id: "instu-oldc", createdBy: "did:plc:limitc", community: true, age: "70 minutes"},
				{id: "instu-oldp", createdBy: "did:plc:limitd", age: "70 minutes"},
				{id: "instu-remote", createdBy: "did:plc:limite", hostedBy: "did:web:elsewhere.example", community: true, age: "10 minutes"},
			},
		},
		{
			name: "rows just inside an hour count",
			rows: []creationLimitRow{
				{id: "instedge-a", createdBy: "did:plc:limita", community: true, age: "59 minutes"},
				{id: "instedge-b", createdBy: "did:plc:limitb", age: "59 minutes"},
				{id: "instedge-c", createdBy: "did:plc:limitc", community: true, age: "59 minutes"},
			},
			wantCode:  communities.CreationLimitInstanceHourly,
			wantLimit: 3,
		},
		{
			name: "rows just past an hour do not count",
			rows: []creationLimitRow{
				{id: "instedgeold-a", createdBy: "did:plc:limita", community: true, age: "61 minutes"},
				{id: "instedgeold-b", createdBy: "did:plc:limitb", age: "61 minutes"},
				{id: "instedgeold-c", createdBy: "did:plc:limitc", community: true, age: "61 minutes"},
			},
		},
		{
			name: "local-claiming communities without credentials do not count",
			rows: []creationLimitRow{
				{id: "instf-a", createdBy: "did:plc:limita", community: true, age: "10 minutes"},
				{id: "instf-b", createdBy: "did:plc:limitb", age: "20 minutes"},
				{id: "instf-forged", createdBy: "did:plc:limitforger", community: true, uncredentialed: true, age: "10 minutes"},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testkit.DB(t)
			repo := NewCommunityRepository(db, credentialciphertest.Fixed())
			ctx := context.Background()
			seedCreationLimitRows(t, ctx, db, repo, tc.rows)

			account := newProvisioningAccount("inst-new", newCreator, creationLimitThisHost)
			err := repo.ReserveProvisioningAccount(ctx, account, communities.CreationLimits{PerAccountPerWeek: 1000, InstancePerHour: 3})
			if tc.wantCode != "" {
				assertCreationLimitRefusal(t, ctx, repo, err, account, tc.wantCode, tc.wantLimit)
				return
			}
			assertReservationSaved(t, ctx, repo, err, account)
		})
	}
}

// TestCommunityRepository_ReserveProvisioningAccount_DuplicateHandle checks a
// reservation under the limits still refuses a handle already being
// provisioned.
func TestCommunityRepository_ReserveProvisioningAccount_DuplicateHandle(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	repo := NewCommunityRepository(db, credentialciphertest.Fixed())
	ctx := context.Background()
	seedCreationLimitRows(t, ctx, db, repo, []creationLimitRow{
		{id: "dup", createdBy: "did:plc:limitfirst", age: "5 minutes"},
	})

	account := newProvisioningAccount("dup", "did:plc:limitsecond", creationLimitThisHost)
	err := repo.ReserveProvisioningAccount(ctx, account, communities.CreationLimits{PerAccountPerWeek: 1000, InstancePerHour: 1000})
	if !errors.Is(err, communities.ErrProvisioningAccountExists) {
		t.Errorf("ReserveProvisioningAccount for a held handle error = %v, want %v", err, communities.ErrProvisioningAccountExists)
	}
}

// TestCommunityRepository_ReserveProvisioningAccount_Concurrent checks that
// concurrent reservations cannot overshoot either limit: with a limit of one
// and six callers (more than the test pool's connections), exactly one
// reservation succeeds and the rest are refused with the limit's code.
func TestCommunityRepository_ReserveProvisioningAccount_Concurrent(t *testing.T) {
	t.Parallel()
	const reservations = 6

	tests := []struct {
		name string
		// sameCreator makes every reservation come from one creator; otherwise
		// each comes from a different creator.
		sameCreator bool
		limits      communities.CreationLimits
		wantCode    communities.CreationLimitCode
	}{
		{
			name:        "one creator against the account limit",
			sameCreator: true,
			limits:      communities.CreationLimits{PerAccountPerWeek: 1, InstancePerHour: 1000},
			wantCode:    communities.CreationLimitAccountWeekly,
		},
		{
			name:     "many creators against the instance limit",
			limits:   communities.CreationLimits{PerAccountPerWeek: 1000, InstancePerHour: 1},
			wantCode: communities.CreationLimitInstanceHourly,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testkit.DB(t)
			repo := NewCommunityRepository(db, credentialciphertest.Fixed())
			ctx := context.Background()

			start := make(chan struct{})
			errs := make([]error, reservations)
			var wg sync.WaitGroup
			for i := range reservations {
				creator := "did:plc:limitconcurrent"
				if !tc.sameCreator {
					creator = fmt.Sprintf("did:plc:limitconcurrent%d", i)
				}
				account := newProvisioningAccount(fmt.Sprintf("concurrent-%d", i), creator, creationLimitThisHost)
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					errs[i] = repo.ReserveProvisioningAccount(ctx, account, tc.limits)
				}()
			}
			close(start)
			wg.Wait()

			succeeded, refused := 0, 0
			for i, err := range errs {
				var limitErr *communities.CreationLimitError
				switch {
				case err == nil:
					succeeded++
				case errors.As(err, &limitErr) && limitErr.Code == tc.wantCode:
					refused++
				default:
					t.Errorf("reservation %d error = %v, want nil or *CreationLimitError %q", i, err, tc.wantCode)
				}
			}
			if succeeded != 1 || refused != 5 {
				t.Errorf("reservations succeeded/refused = %d/%d, want 1/5", succeeded, refused)
			}

			var stored int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM community_provisioning_accounts`).Scan(&stored); err != nil {
				t.Fatalf("count provisioning rows: %v", err)
			}
			if stored != 1 {
				t.Errorf("provisioning rows stored = %d, want 1", stored)
			}
		})
	}
}
