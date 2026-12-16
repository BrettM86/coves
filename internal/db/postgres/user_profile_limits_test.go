//go:build integration

package postgres

import (
	"context"
	"strings"
	"testing"

	"Coves/internal/core/users"
	"Coves/tests/testkit"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// The users profile columns are bounded by the lexicon's byte caps (640 for
// displayName, 2560 for description). The lexicon's grapheme caps cannot be
// expressed in Postgres, so a lexicon-valid value of multi-code-point
// graphemes (flags, ZWJ emoji) must store intact rather than trip a
// code-point CHECK.
func TestUserRepo_UpdateProfile_StoresLexiconValidMultiCodePointText(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	repo := NewUserRepository(db)
	ctx := context.Background()

	id := testkit.UniqueID(t)
	did := "did:plc:limits" + id
	_, err := repo.Create(ctx, &users.User{DID: did, Handle: "limits" + id + ".test", PDSURL: "https://test.pds"})
	require.NoError(t, err)

	displayName := strings.Repeat("🇺🇸", 64)  // 64 graphemes, 128 code points, 512 bytes
	description := strings.Repeat("🇺🇸", 256) // 256 graphemes, 512 code points, 2048 bytes
	updated, err := repo.UpdateProfile(ctx, did, users.UpdateProfileInput{
		DisplayName: &displayName,
		Description: &description,
	})
	require.NoError(t, err)
	require.Equal(t, displayName, updated.DisplayName)
	require.Equal(t, description, updated.Description)
}

func TestUsersProfileColumns_RejectValuesOverTheByteCaps(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	repo := NewUserRepository(db)
	ctx := context.Background()

	id := testkit.UniqueID(t)
	did := "did:plc:bytecap" + id
	_, err := repo.Create(ctx, &users.User{DID: did, Handle: "bytecap" + id + ".test", PDSURL: "https://test.pds"})
	require.NoError(t, err)

	tests := []struct {
		column     string
		value      string
		constraint string
	}{
		{column: "display_name", value: strings.Repeat("a", 641), constraint: "users_display_name_check"},
		{column: "description", value: strings.Repeat("a", 2561), constraint: "users_description_check"},
	}
	for _, tt := range tests {
		_, err := db.ExecContext(ctx, `UPDATE users SET `+tt.column+` = $1 WHERE did = $2`, tt.value, did)
		var pqErr *pq.Error
		require.ErrorAs(t, err, &pqErr, "%s over its byte cap must be rejected", tt.column)
		require.Equal(t, tt.constraint, pqErr.Constraint)
	}
}

// Migration 060 renames bio to description and widens both profile CHECKs to
// the lexicon's byte caps. Down restores the old code-point CHECKs, so it
// truncates values that only the wider CHECKs allowed.
func TestMigration060_PreservesProfileTextAcrossDownAndUp(t *testing.T) {
	t.Parallel()
	db := testkit.DB(t)
	repo := NewUserRepository(db)
	ctx := context.Background()

	id := testkit.UniqueID(t)
	keptDID, longDID := "did:plc:kept"+id, "did:plc:long"+id
	for _, did := range []string{keptDID, longDID} {
		_, err := repo.Create(ctx, &users.User{DID: did, Handle: did[len("did:plc:"):] + ".test", PDSURL: "https://test.pds"})
		require.NoError(t, err)
	}
	_, err := db.ExecContext(ctx, `UPDATE users SET description = 'kept', display_name = 'Kept' WHERE did = $1`, keptDID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE users SET description = $1, display_name = $2 WHERE did = $3`,
		strings.Repeat("🇺🇸", 256), strings.Repeat("🇺🇸", 64), longDID)
	require.NoError(t, err)

	require.EqualValues(t, 125, testkit.MigrateDownOne(t, db, 125), "125 (community bridged stats) must be rolled back first")

	require.EqualValues(t, 124, testkit.MigrateDownOne(t, db, 124), "124 (users search indexes) must be rolled back first")

	require.EqualValues(t, 123, testkit.MigrateDownOne(t, db, 123), "123 (comments search_vector index) must be rolled back first")

	require.EqualValues(t, 122, testkit.MigrateDownOne(t, db, 122), "122 (comments search_vector) must be rolled back first")

	require.EqualValues(t, 121, testkit.MigrateDownOne(t, db, 121), "121 (communities unhosted_at) must be rolled back first")
	require.EqualValues(t, 120, testkit.MigrateDownOne(t, db, 120), "120 (community hosting records) must be rolled back first")
	require.EqualValues(t, 119, testkit.MigrateDownOne(t, db, 119), "119 (community label appeals) must be rolled back first")
	require.EqualValues(t, 118, testkit.MigrateDownOne(t, db, 118), "118 (community content label records) must be rolled back first")
	require.EqualValues(t, 117, testkit.MigrateDownOne(t, db, 117), "117 (comment removal notification facts) must be rolled back first")
	require.EqualValues(t, 116, testkit.MigrateDownOne(t, db, 116), "116 (moderation outcome notifications) must be rolled back first")
	require.EqualValues(t, 115, testkit.MigrateDownOne(t, db, 115), "115 (mobile OAuth codes) must be rolled back first")

	require.EqualValues(t, 114, testkit.MigrateDownOne(t, db, 114), "114 (user verifications) must be rolled back first")
	require.EqualValues(t, 113, testkit.MigrateDownOne(t, db, 113), "113 (signup email tickets) must be rolled back first")
	require.EqualValues(t, 112, testkit.MigrateDownOne(t, db, 112),

		"112 (users first sign-in state) must be rolled back first")

	require.EqualValues(t, 111, testkit.MigrateDownOne(t, db, 111),

		"111 (users coves profile record seen) must be rolled back first")

	require.EqualValues(t, 110, testkit.MigrateDownOne(t, db, 110),
		"110 (signup terms and email budget) must be rolled back first")
	require.EqualValues(t, 109, testkit.MigrateDownOne(t, db, 109), "109 (suggestion blank checks) must be rolled back first")
	require.EqualValues(t, 108, testkit.MigrateDownOne(t, db, 108), "108 (community display-name index) must be rolled back first")
	require.EqualValues(t, 107, testkit.MigrateDownOne(t, db, 107),
		"107 (moderation outcome notifications) must be rolled back first")
	require.EqualValues(t, 106, testkit.MigrateDownOne(t, db, 106), "106 (appeal outcomes) must be rolled back first")
	require.EqualValues(t, 105, testkit.MigrateDownOne(t, db, 105),
		"105 (automatic moderation actions) must be rolled back first")
	require.EqualValues(t, 104, testkit.MigrateDownOne(t, db, 104),
		"104 (admin report appeals) must be rolled back first")
	require.EqualValues(t, 103, testkit.MigrateDownOne(t, db, 103),
		"103 (discover hot hosted floor) must be rolled back first")
	require.EqualValues(t, 102, testkit.MigrateDownOne(t, db, 102),
		"102 (discover hot viewer sessions) must be rolled back first")
	require.EqualValues(t, 101, testkit.MigrateDownOne(t, db, 101),
		"101 (feed seen posts) must be rolled back first")
	require.EqualValues(t, 100, testkit.MigrateDownOne(t, db, 100),

		"100 (classification partial results) must be rolled back first")

	require.EqualValues(t, 99, testkit.MigrateDownOne(t, db, 99),
		"099 (classification deferral backoff) must be rolled back first")
	require.EqualValues(t, 98, testkit.MigrateDownOne(t, db, 98),
		"098 (classification score alerts) must be rolled back first")
	require.EqualValues(t, 97, testkit.MigrateDownOne(t, db, 97),
		"097 (classification verdicts) must be rolled back first")
	require.EqualValues(t, 96, testkit.MigrateDownOne(t, db, 96),
		"096 (classification image batches) must be rolled back first")
	require.EqualValues(t, 95, testkit.MigrateDownOne(t, db, 95),

		"095 (classification queue) must be rolled back first")

	require.EqualValues(t, 94, testkit.MigrateDownOne(t, db, 94),
		"094 (community nsfw flag events) must be rolled back first")
	require.EqualValues(t, 93, testkit.MigrateDownOne(t, db, 93),

		"093 (community report notifications) must be rolled back first")

	require.EqualValues(t, 92, testkit.MigrateDownOne(t, db, 92),
		"092 (community report dismissals) must be rolled back first")
	require.EqualValues(t, 91, testkit.MigrateDownOne(t, db, 91),
		"091 (moderation action role) must be rolled back first")
	require.EqualValues(t, 90, testkit.MigrateDownOne(t, db, 90),

		"090 (community ban actions) must be rolled back first")

	require.EqualValues(t, 89, testkit.MigrateDownOne(t, db, 89),
		"089 (community comment actions) must be rolled back first")
	require.EqualValues(t, 88, testkit.MigrateDownOne(t, db, 88),

		"088 (community post actions) must be rolled back first")

	require.EqualValues(t, 87, testkit.MigrateDownOne(t, db, 87),
		"087 (community post removal reasons) must be rolled back first")
	require.EqualValues(t, 86, testkit.MigrateDownOne(t, db, 86),
		"086 (community role record deletes) must be rolled back first")
	require.EqualValues(t, 85, testkit.MigrateDownOne(t, db, 85),
		"085 (community role invitations) must be rolled back first")
	require.EqualValues(t, 84, testkit.MigrateDownOne(t, db, 84),
		"084 (community write intents) must be rolled back first")
	require.EqualValues(t, 83, testkit.MigrateDownOne(t, db, 83),
		"083 (community subject versions) must be rolled back first")
	require.EqualValues(t, 82, testkit.MigrateDownOne(t, db, 82),
		"082 (community roles) must be rolled back first")
	require.EqualValues(t, 81, testkit.MigrateDownOne(t, db, 81),
		"081 (community subscription favorite) must be rolled back first")
	require.EqualValues(t, 80, testkit.MigrateDownOne(t, db, 80),

		"080 (moderation community record writes) must be rolled back first")

	require.EqualValues(t, 79, testkit.MigrateDownOne(t, db, 79),
		"079 (community provisioning accounts) must be rolled back first")
	require.EqualValues(t, 78, testkit.MigrateDownOne(t, db, 78),

		"078 (untyped gallery $type stamp) must be rolled back first")

	require.EqualValues(t, 77, testkit.MigrateDownOne(t, db, 77),
		"077 (Bluesky profile import dismissal) must be rolled back first")
	require.EqualValues(t, 76, testkit.MigrateDownOne(t, db, 76),
		"076 (account status rechecks) must be rolled back first")
	require.EqualValues(t, 75, testkit.MigrateDownOne(t, db, 75),
		"075 (moderation subject kind) must be rolled back first")
	require.EqualValues(t, 74, testkit.MigrateDownOne(t, db, 74),
		"074 (account status restrictions) must be rolled back first")
	require.EqualValues(t, 73, testkit.MigrateDownOne(t, db, 73),
		"073 (account ban hide reason) must be rolled back first")
	require.EqualValues(t, 72, testkit.MigrateDownOne(t, db, 72),
		"072 (account moderation subjects) must be rolled back first")
	require.EqualValues(t, 71, testkit.MigrateDownOne(t, db, 71),
		"071 (labels) must be rolled back first")
	require.EqualValues(t, 70, testkit.MigrateDownOne(t, db, 70),
		"070 (pending ban-check indexes) must be rolled back first")
	require.EqualValues(t, 69, testkit.MigrateDownOne(t, db, 69),
		"069 (ban hide markers) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 68, testkit.MigrateDownOne(t, db, 68),
		"068 (community ban index) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 67, testkit.MigrateDownOne(t, db, 67),
		"067 (community comment removals) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 66, testkit.MigrateDownOne(t, db, 66))
	require.EqualValues(t, 65, testkit.MigrateDownOne(t, db, 65))
	require.EqualValues(t, 64, testkit.MigrateDownOne(t, db, 64))
	require.EqualValues(t, 63, testkit.MigrateDownOne(t, db, 63))
	require.EqualValues(t, 62, testkit.MigrateDownOne(t, db, 62))
	require.EqualValues(t, 61, testkit.MigrateDownOne(t, db, 61))
	require.EqualValues(t, 60, testkit.MigrateDownOne(t, db, 60))

	var bio, displayName string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT bio, display_name FROM users WHERE did = $1`, keptDID).Scan(&bio, &displayName))
	require.Equal(t, "kept", bio)
	require.Equal(t, "Kept", displayName)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT bio, display_name FROM users WHERE did = $1`, longDID).Scan(&bio, &displayName))
	require.Equal(t, strings.Repeat("🇺🇸", 128), bio, "Down truncates to the old 256-code-point CHECK")
	require.Equal(t, strings.Repeat("🇺🇸", 32), displayName, "Down truncates to the old 64-code-point CHECK")

	testkit.MigrateUp(t, db)

	var description string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT description FROM users WHERE did = $1`, keptDID).Scan(&description))
	require.Equal(t, "kept", description)
}
