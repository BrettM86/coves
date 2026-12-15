//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"

	"Coves/internal/core/users"

	"github.com/stretchr/testify/require"
)

// Shared seeding for the people-search suites (social.coves.actor.searchActors
// and searchActorsTypeahead).

// userSearchCursorSecret signs the cursors of every people-search repository
// the suites build.
const userSearchCursorSecret = "user-search-test-cursor-secret"

// actorSearchAccount describes one users row. DID defaults to
// actorSearchDID(Handle); empty strings are stored as NULL, and IndexSource
// defaults to 'account'.
type actorSearchAccount struct {
	DID            string
	Handle         string
	DisplayName    string
	AvatarCID      string
	Origin         string
	OriginUsername string
	OriginURL      string
	OriginSoftware string
	IndexSource    string
}

// actorSearchDID is the default DID of a people-search fixture account.
func actorSearchDID(handle string) string {
	return "did:plc:as-" + handle
}

// nativeActorSearchAccount is a native (origin NULL) account with an optional
// display name.
func nativeActorSearchAccount(handle, displayName string) actorSearchAccount {
	return actorSearchAccount{Handle: handle, DisplayName: displayName}
}

// bridgedActorSearchAccount is a bridged account with the given fediverse
// origin host and username, stored exactly as given (case included).
func bridgedActorSearchAccount(handle, origin, originUsername string) actorSearchAccount {
	return actorSearchAccount{
		Handle:         handle,
		Origin:         origin,
		OriginUsername: originUsername,
		OriginURL:      "https://" + origin + "/u/" + originUsername,
		OriginSoftware: "lemmy",
	}
}

// seedActorSearchAccount inserts the users row and returns its DID.
func seedActorSearchAccount(t *testing.T, db *sql.DB, account actorSearchAccount) string {
	t.Helper()

	did := account.DID
	if did == "" {
		did = actorSearchDID(account.Handle)
	}
	createTestUser(t, db, account.Handle, did)
	_, err := db.ExecContext(context.Background(), `
		UPDATE users SET
			display_name = NULLIF($2, ''),
			avatar_cid = NULLIF($3, ''),
			origin = NULLIF($4, ''),
			origin_username = NULLIF($5, ''),
			origin_url = NULLIF($6, ''),
			origin_software = NULLIF($7, ''),
			index_source = COALESCE(NULLIF($8, ''), 'account')
		WHERE did = $1
	`, did, account.DisplayName, account.AvatarCID, account.Origin, account.OriginUsername,
		account.OriginURL, account.OriginSoftware, account.IndexSource)
	require.NoErrorf(t, err, "seeding people-search account %s", account.Handle)
	return did
}

// seedActorSearchAccounts inserts every account.
func seedActorSearchAccounts(t *testing.T, db *sql.DB, accounts ...actorSearchAccount) {
	t.Helper()

	for _, account := range accounts {
		seedActorSearchAccount(t, db, account)
	}
}

// actorSearchHandles lists the handles of a result page in order.
func actorSearchHandles(rows []*users.User) []string {
	handles := make([]string, 0, len(rows))
	for _, row := range rows {
		handles = append(handles, row.Handle)
	}
	return handles
}

// actorSearchPage runs one repository call that must succeed and returns the
// page's handles and next cursor.
func actorSearchPage(t *testing.T, repo users.ActorSearchRepository, query users.ActorSearchQuery) ([]string, *string) {
	t.Helper()

	rows, cursor, err := repo.SearchActors(context.Background(), query)
	require.NoErrorf(t, err, "searching people for %q", query.Query)
	return actorSearchHandles(rows), cursor
}

// actorSearchPages follows cursors from the first page until the repository
// returns no cursor, and returns each page's handles. It fails the test after
// maxPages pages.
func actorSearchPages(t *testing.T, repo users.ActorSearchRepository, query users.ActorSearchQuery, maxPages int) [][]string {
	t.Helper()

	var pages [][]string
	query.Cursor = nil
	for {
		require.Lessf(t, len(pages), maxPages, "paging %q must end within %d pages", query.Query, maxPages)
		handles, cursor := actorSearchPage(t, repo, query)
		pages = append(pages, handles)
		if cursor == nil {
			return pages
		}
		query.Cursor = cursor
	}
}
