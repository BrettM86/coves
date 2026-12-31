//go:build integration

package oauth_test

import (
	"database/sql"
	"testing"

	"Coves/internal/atproto/oauth"
	"Coves/internal/db/postgres"
)

func TestSavesDelayedPARAndRefreshAfterErasure(t *testing.T) {
	oauth.ExerciseSavesErasure(t, func(db *sql.DB, did string) error {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO users(did,handle,pds_url,index_source)
			VALUES ($1,'erased.test','https://example.com','account')`, did); err != nil {
			return err
		}
		return postgres.NewUserRepository(db).Delete(t.Context(), did)
	})
}
