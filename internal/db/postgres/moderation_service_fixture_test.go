//go:build integration

package postgres

import (
	"database/sql"

	"Coves/internal/core/moderation"
)

// NewIndexedModerationServiceForTest is the moderation service over db's
// indexed posts and comments, with store and config. It is exported so the
// external postgres_test suites and this package's suites build the service
// the same way.
func NewIndexedModerationServiceForTest(db *sql.DB, store moderation.Store, config moderation.Config) moderation.Service {
	return moderation.NewService(
		moderation.NewRepositorySubjectReader(NewPostRepository(db), NewCommentRepository(db)),
		store,
		config,
	)
}
