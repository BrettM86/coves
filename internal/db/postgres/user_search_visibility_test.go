//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"

	"Coves/internal/core/accountstatus"
	"Coves/internal/core/users"
	"Coves/tests/fixtures"
	"Coves/tests/fixtures/accountstatusfixture"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Who people search returns: restricted, erased and community accounts are
// left out (restricted ones except to themselves); every other indexed
// account, blocks included, is a normal row.

// actorSearchVisibilityQuery is the word every visibility fixture account
// matches through its display name.
const actorSearchVisibilityQuery = "osprey"

// actorSearchAuthorityRepository is the people-search repository with the
// instance as the account restriction authority, as production builds it.
func actorSearchAuthorityRepository(db *sql.DB) users.ActorSearchRepository {
	return NewUserSearchRepository(db, userSearchCursorSecret, WithAccountRestrictionAuthority(fixtures.InstanceDID()))
}

// actorSearchExec runs one fixture statement that must succeed.
func actorSearchExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	_, err := db.ExecContext(context.Background(), query, args...)
	require.NoError(t, err)
}

// markActorSearchAccountErased records did as an erased account, leaving its
// users row in place.
func markActorSearchAccountErased(t *testing.T, db *sql.DB, did string) {
	t.Helper()
	actorSearchExec(t, db, `INSERT INTO deleted_accounts (did) VALUES ($1)`, did)
}

// indexActorSearchAccountAsCommunity gives the account's DID a communities
// row, owned by ownerDID.
func indexActorSearchAccountAsCommunity(t *testing.T, db *sql.DB, account actorSearchAccount, ownerDID string) string {
	t.Helper()
	did := actorSearchDID(account.Handle)
	createTestCommunity(t, db, did, account.Handle, ownerDID)
	return did
}

// B14: an instance-banned account and an account with a stored status
// restriction are hidden from everyone but themselves, and only when the
// repository has the restriction authority.
func TestUserSearchRepository_RestrictedAccountsPerViewer(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)

	seedActorSearchAccounts(t, db,
		nativeActorSearchAccount("osprey-control.test", "Osprey"),
		nativeActorSearchAccount("osprey-banned.test", "Osprey"),
		nativeActorSearchAccount("osprey-status.test", "Osprey"),
		nativeActorSearchAccount("unrelated-viewer.test", ""),
	)
	bannedDID := actorSearchDID("osprey-banned.test")
	statusDID := actorSearchDID("osprey-status.test")
	unrelatedDID := actorSearchDID("unrelated-viewer.test")
	seedNotificationAccountBan(t, db, bannedDID)
	accountstatusfixture.Set(t, db, statusDID, accountstatus.Takendown)

	withAuthority := actorSearchAuthorityRepository(db)
	withoutAuthority := NewUserSearchRepository(db, userSearchCursorSecret)

	cases := []struct {
		name   string
		repo   users.ActorSearchRepository
		viewer string
		want   []string
	}{
		{"anonymous", withAuthority, "", []string{"osprey-control.test"}},
		{"unrelated viewer", withAuthority, unrelatedDID, []string{"osprey-control.test"}},
		{"the banned account itself", withAuthority, bannedDID, []string{"osprey-control.test", "osprey-banned.test"}},
		{"the status-restricted account itself", withAuthority, statusDID, []string{"osprey-control.test", "osprey-status.test"}},
		{"anonymous, repository without authority", withoutAuthority, "", []string{"osprey-control.test", "osprey-banned.test", "osprey-status.test"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handles, _ := actorSearchPage(t, tc.repo, users.ActorSearchQuery{Query: actorSearchVisibilityQuery, Limit: 50, ViewerDID: tc.viewer})
			assert.ElementsMatch(t, tc.want, handles)
		})
	}
}

// B15: an erased account whose users row remains, and any DID with a
// communities row (active, instance-removed, unhosted), never appear.
func TestUserSearchRepository_ErasedAndCommunityAccountsAbsent(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)

	erased := nativeActorSearchAccount("osprey-erased.test", "Osprey")
	activeCommunity := nativeActorSearchAccount("osprey-community.test", "Osprey")
	removedCommunity := nativeActorSearchAccount("osprey-removed.test", "Osprey")
	unhostedCommunity := nativeActorSearchAccount("osprey-unhosted.test", "Osprey")
	owner := nativeActorSearchAccount("community-owner.test", "")
	seedActorSearchAccounts(t, db,
		nativeActorSearchAccount("osprey-control.test", "Osprey"),
		erased, activeCommunity, removedCommunity, unhostedCommunity, owner,
	)
	erasedDID := actorSearchDID(erased.Handle)
	markActorSearchAccountErased(t, db, erasedDID)
	ownerDID := actorSearchDID(owner.Handle)
	indexActorSearchAccountAsCommunity(t, db, activeCommunity, ownerDID)
	removedDID := indexActorSearchAccountAsCommunity(t, db, removedCommunity, ownerDID)
	seedCommunityRemoval(t, db, fixtures.InstanceDID(), removedDID)
	unhostedDID := indexActorSearchAccountAsCommunity(t, db, unhostedCommunity, ownerDID)
	actorSearchExec(t, db, `UPDATE communities SET unhosted_at = NOW() WHERE did = $1`, unhostedDID)

	cases := []struct {
		name   string
		repo   users.ActorSearchRepository
		viewer string
	}{
		{"anonymous", actorSearchAuthorityRepository(db), ""},
		{"the erased account itself", actorSearchAuthorityRepository(db), erasedDID},
		{"anonymous, repository without authority", NewUserSearchRepository(db, userSearchCursorSecret), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handles, _ := actorSearchPage(t, tc.repo, users.ActorSearchQuery{Query: actorSearchVisibilityQuery, Limit: 50, ViewerDID: tc.viewer})
			assert.ElementsMatch(t, []string{"osprey-control.test"}, handles)
		})
	}
}

// actorSearchReturnedFields is the part of a returned *users.User that people
// search fills from the store.
type actorSearchReturnedFields struct {
	DID, Handle, PDSURL, DisplayName, AvatarCID       string
	Origin, OriginUsername, OriginURL, OriginSoftware string
	Aggregator                                        bool
}

func actorSearchReturned(rows []*users.User) []actorSearchReturnedFields {
	fields := make([]actorSearchReturnedFields, 0, len(rows))
	for _, row := range rows {
		fields = append(fields, actorSearchReturnedFields{
			DID: row.DID, Handle: row.Handle, PDSURL: row.PDSURL, DisplayName: row.DisplayName, AvatarCID: row.AvatarCID,
			Origin: row.Origin, OriginUsername: row.OriginUsername, OriginURL: row.OriginURL, OriginSoftware: row.OriginSoftware,
			Aggregator: row.Aggregator,
		})
	}
	return fields
}

// B16: bridged, aggregator and both index_source accounts appear, and blocks
// in either direction do not hide an account from the signed-in viewer; each
// row carries its stored values.
func TestUserSearchRepository_IncludedAccountsAndReturnedFields(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)

	native := nativeActorSearchAccount("osprey-native.test", "Osprey Native")
	native.AvatarCID = "bafkreiospreynativeavatar"
	hydrated := nativeActorSearchAccount("osprey-hydrated.test", "Osprey Hydrated")
	hydrated.IndexSource = "author_hydration"
	seedActorSearchAccounts(t, db,
		native,
		bridgedActorSearchAccount("osprey-bridged.test", "lemmy.world", "OspreyFan"),
		nativeActorSearchAccount("osprey-aggregator.test", "Osprey Aggregator"),
		hydrated,
		nativeActorSearchAccount("osprey-blocked.test", "Osprey Blocked"),
		nativeActorSearchAccount("osprey-blocker.test", "Osprey Blocker"),
		nativeActorSearchAccount("viewer-v.test", ""),
	)
	actorSearchExec(t, db, `UPDATE users SET pds_url = 'https://pds.osprey.test'`)
	// declareAggregator lives in package postgres_test; this is its insert.
	aggregatorDID := actorSearchDID("osprey-aggregator.test")
	actorSearchExec(t, db, `INSERT INTO aggregators (did, display_name, record_uri, record_cid) VALUES ($1, $2, $3, $4)`,
		aggregatorDID, "Osprey aggregator", "at://"+aggregatorDID+"/social.coves.aggregator.service/self", "bafyreiospreyaggregator")
	viewerDID := actorSearchDID("viewer-v.test")
	insertUserBlock(t, db, viewerDID, actorSearchDID("osprey-blocked.test"))
	insertUserBlock(t, db, actorSearchDID("osprey-blocker.test"), viewerDID)

	want := []actorSearchReturnedFields{
		{
			DID: "did:plc:as-osprey-native.test", Handle: "osprey-native.test", PDSURL: "https://pds.osprey.test",
			DisplayName: "Osprey Native", AvatarCID: "bafkreiospreynativeavatar",
		},
		{
			DID: "did:plc:as-osprey-bridged.test", Handle: "osprey-bridged.test", PDSURL: "https://pds.osprey.test",
			Origin: "lemmy.world", OriginUsername: "OspreyFan", OriginURL: "https://lemmy.world/u/OspreyFan", OriginSoftware: "lemmy",
		},
		{
			DID: "did:plc:as-osprey-aggregator.test", Handle: "osprey-aggregator.test", PDSURL: "https://pds.osprey.test",
			DisplayName: "Osprey Aggregator", Aggregator: true,
		},
		{
			DID: "did:plc:as-osprey-hydrated.test", Handle: "osprey-hydrated.test", PDSURL: "https://pds.osprey.test",
			DisplayName: "Osprey Hydrated",
		},
		{
			DID: "did:plc:as-osprey-blocked.test", Handle: "osprey-blocked.test", PDSURL: "https://pds.osprey.test",
			DisplayName: "Osprey Blocked",
		},
		{
			DID: "did:plc:as-osprey-blocker.test", Handle: "osprey-blocker.test", PDSURL: "https://pds.osprey.test",
			DisplayName: "Osprey Blocker",
		},
	}

	repo := actorSearchAuthorityRepository(db)
	for _, viewer := range []struct{ name, did string }{{"anonymous", ""}, {"signed-in viewer with blocks", viewerDID}} {
		t.Run(viewer.name, func(t *testing.T) {
			rows, _, err := repo.SearchActors(context.Background(), users.ActorSearchQuery{Query: actorSearchVisibilityQuery, Limit: 50, ViewerDID: viewer.did})
			require.NoError(t, err)
			assert.ElementsMatch(t, want, actorSearchReturned(rows))
		})
	}
}

// B17: exclusions apply before LIMIT. Eighteen accounts match "osprey" by an
// identical display name, so they share tier, native flag and similarity and
// rank by handle; six excluded ones sit between visible ones in that order.
func TestUserSearchRepository_ExclusionsBeforeLimit(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)

	owner := nativeActorSearchAccount("community-owner.test", "")
	seedActorSearchAccount(t, db, owner)
	handles := []string{
		"b17-01.test", "b17-02.test", "b17-03.test", "b17-04.test", "b17-05.test", "b17-06.test",
		"b17-07.test", "b17-08.test", "b17-09.test", "b17-10.test", "b17-11.test", "b17-12.test",
		"b17-13.test", "b17-14.test", "b17-15.test", "b17-16.test", "b17-17.test", "b17-18.test",
	}
	for _, handle := range handles {
		seedActorSearchAccount(t, db, nativeActorSearchAccount(handle, "osprey"))
	}
	seedNotificationAccountBan(t, db, actorSearchDID("b17-02.test"))
	accountstatusfixture.Set(t, db, actorSearchDID("b17-05.test"), accountstatus.Suspended)
	markActorSearchAccountErased(t, db, actorSearchDID("b17-07.test"))
	indexActorSearchAccountAsCommunity(t, db, nativeActorSearchAccount("b17-10.test", "osprey"), actorSearchDID(owner.Handle))
	seedNotificationAccountBan(t, db, actorSearchDID("b17-13.test"))
	accountstatusfixture.Set(t, db, actorSearchDID("b17-16.test"), accountstatus.Takendown)

	pages := actorSearchPages(t, actorSearchAuthorityRepository(db), users.ActorSearchQuery{Query: "osprey", Limit: 5}, 10)
	require.Equal(t, [][]string{
		{"b17-01.test", "b17-03.test", "b17-04.test", "b17-06.test", "b17-08.test"},
		{"b17-09.test", "b17-11.test", "b17-12.test", "b17-14.test", "b17-15.test"},
		{"b17-17.test", "b17-18.test"},
	}, pages)
}
