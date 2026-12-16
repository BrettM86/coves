//go:build integration

package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"strings"
	"testing"

	"Coves/internal/crypto/credentialcipher"
	"Coves/internal/db/migrations"
	"Coves/tests/testkit"

	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	legacyCredentialVersion = byte(0xc3)
	appCredentialVersion    = byte(0x01)
)

func TestMigration046DownRestoresUsableEncryptionKey(t *testing.T) {
	db := testkit.DB(t)
	assert.False(t, credentialReencryptKeyTable(t, db).Valid,
		"migration 046 Up must drop encryption_keys before its Down behavior can be tested")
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
	require.EqualValues(t, 60, testkit.MigrateDownOne(t, db, 60),
		"060 (users bio renamed to description) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 59, testkit.MigrateDownOne(t, db, 59),
		"059 (users origin username index) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 58, testkit.MigrateDownOne(t, db, 58),
		"058 (communities origin display) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 57, testkit.MigrateDownOne(t, db, 57),
		"057 (users profile origin) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 56, testkit.MigrateDownOne(t, db, 56),
		"056 (moderation content snapshots) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 55, testkit.MigrateDownOne(t, db, 55),
		"055 (notification public post withdrawals) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 54, testkit.MigrateDownOne(t, db, 54),
		"054 (upvote history index) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 53, testkit.MigrateDownOne(t, db, 53),
		"053 (notifications) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 52, testkit.MigrateDownOne(t, db, 52),
		"052 (moderation CDN purge targets) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 51, testkit.MigrateDownOne(t, db, 51),
		"051 (moderation action log indexes) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 50, testkit.MigrateDownOne(t, db, 50),
		"050 (moderation state) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 49, testkit.MigrateDownOne(t, db, 49),
		"049 (read-path indexes) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 48, testkit.MigrateDownOne(t, db, 48),
		"048 (Discover Hot snapshot tables) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 47, testkit.MigrateDownOne(t, db, 47),
		"047 (web OAuth binding) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 46, testkit.MigrateDownOne(t, db, 46))

	table := credentialReencryptKeyTable(t, db)
	require.True(t, table.Valid, "migration 046 Down must recreate encryption_keys")

	var keyCount, keyLength int
	require.NoError(t, db.QueryRowContext(context.Background(), `
		SELECT COUNT(*), COALESCE(MAX(octet_length(key_data)), 0)
		FROM encryption_keys
	`).Scan(&keyCount, &keyLength))
	assert.Equal(t, 1, keyCount)
	assert.Equal(t, credentialcipher.KeySize, keyLength)
}

func TestMigration046RejectsLegacyCiphertext(t *testing.T) {
	db := credentialReencryptVersion45Database(t)
	ctx := context.Background()
	did := credentialReencryptInsertCommunity(t, db, "migration-legacy")
	credentialReencryptSeedLegacyCommunity(t, db, did,
		"migration legacy password", nil, nil)

	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	require.NoError(t, err)
	_, err = provider.Up(ctx)
	if assert.Error(t, err, "migration 046 must refuse to drop the only key for legacy ciphertext") {
		assert.Contains(t, strings.ToLower(err.Error()), "re-encrypt")
	}
	assert.True(t, credentialReencryptKeyTable(t, db).Valid,
		"a refused migration must leave encryption_keys available for recovery")
}

func TestMigration046DropsEncryptionKeysAfterLegacyDataRemoved(t *testing.T) {
	db := credentialReencryptVersion45Database(t)
	ctx := context.Background()
	did := credentialReencryptInsertCommunity(t, db, "migration-app-cipher")
	cipher := credentialReencryptCipher(t)
	ciphertext, err := cipher.Encrypt(
		"already encrypted by the application",
		"communities.pds_password_encrypted:"+did,
	)
	require.NoError(t, err)
	require.Equal(t, appCredentialVersion, ciphertext[0])
	_, err = db.ExecContext(ctx,
		`UPDATE communities SET pds_password_encrypted = $2 WHERE did = $1`, did, ciphertext)
	require.NoError(t, err)

	testkit.MigrateUp(t, db)
	assert.False(t, credentialReencryptKeyTable(t, db).Valid)
}

func TestCredentialReencryptRewritesLegacyRowsAndIsIdempotent(t *testing.T) {
	db := credentialReencryptVersion45Database(t)
	ctx := context.Background()
	cipher := credentialReencryptCipher(t)

	communityAllDID := credentialReencryptInsertCommunity(t, db, "community-all")
	communityPasswordDID := credentialReencryptInsertCommunity(t, db, "community-password")
	aggregatorAllDID := credentialReencryptInsertAggregator(t, db, "aggregator-all")
	aggregatorEmptyDID := credentialReencryptInsertAggregator(t, db, "aggregator-empty")

	communityPassword := "community all password"
	communityAccess := "community all access"
	communityRefresh := "community all refresh"
	passwordOnly := "community password only"
	aggregatorAccess := "aggregator all access"
	aggregatorRefresh := "aggregator all refresh"
	aggregatorDPoP := "aggregator all dpop"
	credentialReencryptSeedLegacyCommunity(t, db, communityAllDID,
		communityPassword, &communityAccess, &communityRefresh)
	credentialReencryptSeedLegacyCommunity(t, db, communityPasswordDID,
		passwordOnly, nil, nil)
	credentialReencryptSeedLegacyAggregator(t, db, aggregatorAllDID,
		&aggregatorAccess, &aggregatorRefresh, &aggregatorDPoP)

	// Counts are rows with at least one value rewritten, not credential columns:
	// three values in one row still contribute one to its table's count.
	report, err := ReencryptLegacyCredentials(ctx, db, cipher, false)
	require.NoError(t, err)
	assert.Equal(t, ReencryptReport{CommunitiesRewritten: 2, AggregatorsRewritten: 1}, report)

	communityAll := credentialReencryptCommunityBytes(t, db, communityAllDID)
	credentialReencryptAssertAppCiphertext(t, cipher, communityAll.password,
		"communities.pds_password_encrypted:"+communityAllDID, communityPassword)
	credentialReencryptAssertAppCiphertext(t, cipher, communityAll.access,
		"communities.pds_access_token_encrypted:"+communityAllDID, communityAccess)
	credentialReencryptAssertAppCiphertext(t, cipher, communityAll.refresh,
		"communities.pds_refresh_token_encrypted:"+communityAllDID, communityRefresh)

	communityPasswordOnly := credentialReencryptCommunityBytes(t, db, communityPasswordDID)
	credentialReencryptAssertAppCiphertext(t, cipher, communityPasswordOnly.password,
		"communities.pds_password_encrypted:"+communityPasswordDID, passwordOnly)
	assert.Nil(t, communityPasswordOnly.access)
	assert.Nil(t, communityPasswordOnly.refresh)

	aggregatorAll := credentialReencryptAggregatorBytes(t, db, aggregatorAllDID)
	credentialReencryptAssertAppCiphertext(t, cipher, aggregatorAll.access,
		"aggregators.oauth_access_token_encrypted:"+aggregatorAllDID, aggregatorAccess)
	credentialReencryptAssertAppCiphertext(t, cipher, aggregatorAll.refresh,
		"aggregators.oauth_refresh_token_encrypted:"+aggregatorAllDID, aggregatorRefresh)
	credentialReencryptAssertAppCiphertext(t, cipher, aggregatorAll.dpop,
		"aggregators.oauth_dpop_private_key_encrypted:"+aggregatorAllDID, aggregatorDPoP)

	aggregatorEmpty := credentialReencryptAggregatorBytes(t, db, aggregatorEmptyDID)
	assert.Nil(t, aggregatorEmpty.access)
	assert.Nil(t, aggregatorEmpty.refresh)
	assert.Nil(t, aggregatorEmpty.dpop)

	secondReport, err := ReencryptLegacyCredentials(ctx, db, cipher, false)
	require.NoError(t, err)
	assert.Equal(t, ReencryptReport{}, secondReport)
	assert.Equal(t, communityAll, credentialReencryptCommunityBytes(t, db, communityAllDID))
	assert.Equal(t, communityPasswordOnly, credentialReencryptCommunityBytes(t, db, communityPasswordDID))
	assert.Equal(t, aggregatorAll, credentialReencryptAggregatorBytes(t, db, aggregatorAllDID))
	assert.Equal(t, aggregatorEmpty, credentialReencryptAggregatorBytes(t, db, aggregatorEmptyDID))
}

func TestCredentialReencryptLeavesAppCipherRowsAndRewritesLegacySiblings(t *testing.T) {
	db := credentialReencryptVersion45Database(t)
	ctx := context.Background()
	cipher := credentialReencryptCipher(t)
	appDID := credentialReencryptInsertCommunity(t, db, "mixed-app")
	legacyDID := credentialReencryptInsertCommunity(t, db, "mixed-legacy")

	const appPassword = "password already using application encryption"
	appBytes, err := cipher.Encrypt(appPassword,
		"communities.pds_password_encrypted:"+appDID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx,
		`UPDATE communities SET pds_password_encrypted = $2 WHERE did = $1`, appDID, appBytes)
	require.NoError(t, err)
	const legacyPassword = "password still using pgcrypto"
	credentialReencryptSeedLegacyCommunity(t, db, legacyDID, legacyPassword, nil, nil)

	report, err := ReencryptLegacyCredentials(ctx, db, cipher, false)
	require.NoError(t, err)
	assert.Equal(t, ReencryptReport{CommunitiesRewritten: 1}, report)
	assert.Equal(t, appBytes, credentialReencryptCommunityBytes(t, db, appDID).password,
		"already migrated ciphertext must not be resealed with a new nonce")
	credentialReencryptAssertAppCiphertext(t, cipher,
		credentialReencryptCommunityBytes(t, db, legacyDID).password,
		"communities.pds_password_encrypted:"+legacyDID, legacyPassword)
}

func TestCredentialReencryptRejectsEphemeralKeyWhenLegacyRowsExist(t *testing.T) {
	db := credentialReencryptVersion45Database(t)
	ctx := context.Background()
	cipher := credentialReencryptCipher(t)
	did := credentialReencryptInsertCommunity(t, db, "ephemeral-legacy")
	credentialReencryptSeedLegacyCommunity(t, db, did, "legacy password", nil, nil)
	before := credentialReencryptCommunityBytes(t, db, did)

	report, err := ReencryptLegacyCredentials(ctx, db, cipher, true)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "ENCRYPTION_KEY")
	}
	assert.Equal(t, ReencryptReport{}, report)
	assert.Equal(t, before, credentialReencryptCommunityBytes(t, db, did))
	assert.Equal(t, legacyCredentialVersion,
		credentialReencryptCommunityBytes(t, db, did).password[0])
	assert.True(t, credentialReencryptKeyTable(t, db).Valid)
}

func TestCredentialReencryptAllowsEphemeralKeyWithoutLegacyRows(t *testing.T) {
	db := credentialReencryptVersion45Database(t)
	cipher := credentialReencryptCipher(t)
	did := credentialReencryptInsertCommunity(t, db, "ephemeral-app")
	ciphertext, err := cipher.Encrypt("already migrated",
		"communities.pds_password_encrypted:"+did)
	require.NoError(t, err)
	_, err = db.ExecContext(context.Background(),
		`UPDATE communities SET pds_password_encrypted = $2 WHERE did = $1`, did, ciphertext)
	require.NoError(t, err)

	report, err := ReencryptLegacyCredentials(context.Background(), db, cipher, true)
	require.NoError(t, err)
	assert.Equal(t, ReencryptReport{}, report)
	assert.Equal(t, ciphertext, credentialReencryptCommunityBytes(t, db, did).password)
}

func TestCredentialReencryptRollsBackEveryRowOnCorruptLegacyCiphertext(t *testing.T) {
	db := credentialReencryptVersion45Database(t)
	ctx := context.Background()
	cipher := credentialReencryptCipher(t)
	validDID := credentialReencryptInsertCommunity(t, db, "transaction-valid")
	corruptDID := credentialReencryptInsertAggregator(t, db, "transaction-corrupt")
	credentialReencryptSeedLegacyCommunity(t, db, validDID, "valid sibling password", nil, nil)

	const corruptPlaintext = "plaintext-that-must-not-leak"
	_, err := db.ExecContext(ctx, `
		UPDATE aggregators
		SET oauth_dpop_private_key_encrypted = pgp_sym_encrypt($2, 'some-other-key')
		WHERE did = $1
	`, corruptDID, corruptPlaintext)
	require.NoError(t, err)
	corruptBefore := credentialReencryptAggregatorBytes(t, db, corruptDID)
	credentialReencryptRequireLegacy(t, corruptBefore.dpop)
	validBefore := credentialReencryptCommunityBytes(t, db, validDID)

	report, err := ReencryptLegacyCredentials(ctx, db, cipher, false)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "aggregators")
		assert.Contains(t, err.Error(), corruptDID)
		assert.NotContains(t, err.Error(), corruptPlaintext)
	}
	assert.Equal(t, ReencryptReport{}, report)
	assert.Equal(t, validBefore, credentialReencryptCommunityBytes(t, db, validDID),
		"a later corrupt row must roll back an earlier valid conversion")
	assert.Equal(t, corruptBefore, credentialReencryptAggregatorBytes(t, db, corruptDID))
	assert.Equal(t, legacyCredentialVersion,
		credentialReencryptCommunityBytes(t, db, validDID).password[0])
}

func TestCredentialReencryptIsNoOpWithoutEncryptionKeysTable(t *testing.T) {
	db := testkit.DB(t)
	assert.False(t, credentialReencryptKeyTable(t, db).Valid,
		"the version-46 template must not contain encryption_keys")

	report, err := ReencryptLegacyCredentials(
		context.Background(), db, credentialReencryptCipher(t), false)
	require.NoError(t, err)
	assert.Equal(t, ReencryptReport{}, report)
}

func TestCredentialReencryptHandsOffToMigration046(t *testing.T) {
	db := credentialReencryptVersion45Database(t)
	ctx := context.Background()
	cipher := credentialReencryptCipher(t)
	did := credentialReencryptInsertCommunity(t, db, "handoff")
	const password = "handoff legacy password"
	credentialReencryptSeedLegacyCommunity(t, db, did, password, nil, nil)

	report, err := ReencryptLegacyCredentials(ctx, db, cipher, false)
	require.NoError(t, err)
	require.Equal(t, ReencryptReport{CommunitiesRewritten: 1}, report)
	credentialReencryptAssertAppCiphertext(t, cipher,
		credentialReencryptCommunityBytes(t, db, did).password,
		"communities.pds_password_encrypted:"+did, password)

	testkit.MigrateUp(t, db)
	assert.False(t, credentialReencryptKeyTable(t, db).Valid)
}

func TestCredentialReencryptConvertsCommunityBeforeAggregatorCredentialColumnsExist(t *testing.T) {
	db := testkit.DB(t)
	ctx := context.Background()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	require.NoError(t, err)
	_, err = provider.DownTo(ctx, 24)
	require.NoError(t, err)
	require.True(t, credentialReencryptKeyTable(t, db).Valid)

	var aggregatorCredentialColumnCount int
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM information_schema.columns
		WHERE table_schema = 'public'
			AND table_name = 'aggregators'
			AND column_name IN (
				'oauth_access_token_encrypted',
				'oauth_refresh_token_encrypted',
				'oauth_dpop_private_key_encrypted'
			)
	`).Scan(&aggregatorCredentialColumnCount))
	require.Zero(t, aggregatorCredentialColumnCount)

	did := credentialReencryptInsertCommunity(t, db, "pre-025")
	const password = "legacy password before aggregator encryption"
	credentialReencryptSeedLegacyCommunity(t, db, did, password, nil, nil)
	cipher := credentialReencryptCipher(t)

	report, err := ReencryptLegacyCredentials(ctx, db, cipher, false)
	require.NoError(t, err)
	assert.Equal(t, ReencryptReport{CommunitiesRewritten: 1}, report)
	credentialReencryptAssertAppCiphertext(t, cipher,
		credentialReencryptCommunityBytes(t, db, did).password,
		"communities.pds_password_encrypted:"+did, password)

	testkit.MigrateUp(t, db)
	assert.False(t, credentialReencryptKeyTable(t, db).Valid)
}

func TestCredentialReencryptSkipsUnavailableColumnsAtLowestReachableSchema(t *testing.T) {
	db := testkit.DB(t)
	ctx := context.Background()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	require.NoError(t, err)
	_, err = provider.DownTo(ctx, 15)
	require.NoError(t, err)
	require.True(t, credentialReencryptKeyTable(t, db).Valid)

	var aggregatorCredentialColumnCount int
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM information_schema.columns
		WHERE table_schema = 'public'
			AND table_name = 'aggregators'
			AND column_name IN (
				'oauth_access_token_encrypted',
				'oauth_refresh_token_encrypted',
				'oauth_dpop_private_key_encrypted'
			)
	`).Scan(&aggregatorCredentialColumnCount))
	require.Zero(t, aggregatorCredentialColumnCount)

	report, err := ReencryptLegacyCredentials(ctx, db, credentialReencryptCipher(t), false)
	require.NoError(t, err)
	assert.Equal(t, ReencryptReport{}, report)
}

func TestCredentialReencryptNormalizesZeroLengthCredentialsToNull(t *testing.T) {
	db := credentialReencryptVersion45Database(t)
	ctx := context.Background()
	communityDID := credentialReencryptInsertCommunity(t, db, "zero-length")
	aggregatorDID := credentialReencryptInsertAggregator(t, db, "zero-length")
	_, err := db.ExecContext(ctx,
		`UPDATE communities SET pds_password_encrypted = ''::bytea WHERE did = $1`, communityDID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx,
		`UPDATE aggregators SET oauth_refresh_token_encrypted = ''::bytea WHERE did = $1`, aggregatorDID)
	require.NoError(t, err)
	communityBefore := credentialReencryptCommunityBytes(t, db, communityDID)
	aggregatorBefore := credentialReencryptAggregatorBytes(t, db, aggregatorDID)
	require.NotNil(t, communityBefore.password)
	require.Empty(t, communityBefore.password)
	require.NotNil(t, aggregatorBefore.refresh)
	require.Empty(t, aggregatorBefore.refresh)

	report, err := ReencryptLegacyCredentials(ctx, db, credentialReencryptCipher(t), false)
	require.NoError(t, err)
	assert.Equal(t, ReencryptReport{CommunitiesRewritten: 1, AggregatorsRewritten: 1}, report)
	assert.Nil(t, credentialReencryptCommunityBytes(t, db, communityDID).password)
	assert.Nil(t, credentialReencryptAggregatorBytes(t, db, aggregatorDID).refresh)

	testkit.MigrateUp(t, db)
	assert.False(t, credentialReencryptKeyTable(t, db).Valid)
}

func TestCredentialReencryptRejectsLegacyRowsAfterEncryptionKeysDropped(t *testing.T) {
	db := testkit.DB(t)
	ctx := context.Background()
	require.False(t, credentialReencryptKeyTable(t, db).Valid)
	did := credentialReencryptInsertCommunity(t, db, "orphaned-legacy")
	_, err := db.ExecContext(ctx, `
		UPDATE communities
		SET pds_access_token_encrypted = pgp_sym_encrypt('stale', 'unrelated-key')
		WHERE did = $1
	`, did)
	require.NoError(t, err)
	before := credentialReencryptCommunityBytes(t, db, did)
	credentialReencryptRequireLegacy(t, before.access)

	report, err := ReencryptLegacyCredentials(ctx, db, credentialReencryptCipher(t), false)
	require.Error(t, err)
	assert.Contains(t, strings.ToLower(err.Error()), "encryption_keys")
	assert.Contains(t, strings.ToLower(err.Error()), "communities")
	assert.Equal(t, ReencryptReport{}, report)
	assert.Equal(t, before, credentialReencryptCommunityBytes(t, db, did))
}

func credentialReencryptVersion45Database(t *testing.T) *sql.DB {
	t.Helper()
	db := testkit.DB(t)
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
	require.EqualValues(t, 60, testkit.MigrateDownOne(t, db, 60),
		"060 (users bio renamed to description) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 59, testkit.MigrateDownOne(t, db, 59),
		"059 (users origin username index) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 58, testkit.MigrateDownOne(t, db, 58),
		"058 (communities origin display) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 57, testkit.MigrateDownOne(t, db, 57),
		"057 (users profile origin) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 56, testkit.MigrateDownOne(t, db, 56),
		"056 (moderation content snapshots) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 55, testkit.MigrateDownOne(t, db, 55),
		"055 (notification public post withdrawals) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 54, testkit.MigrateDownOne(t, db, 54),
		"054 (upvote history index) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 53, testkit.MigrateDownOne(t, db, 53),
		"053 (notifications) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 52, testkit.MigrateDownOne(t, db, 52),
		"052 (moderation CDN purge targets) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 51, testkit.MigrateDownOne(t, db, 51),
		"051 (moderation action log indexes) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 50, testkit.MigrateDownOne(t, db, 50),
		"050 (moderation state) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 49, testkit.MigrateDownOne(t, db, 49),
		"049 (read-path indexes) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 48, testkit.MigrateDownOne(t, db, 48),
		"048 (Discover Hot snapshot tables) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 47, testkit.MigrateDownOne(t, db, 47),
		"047 (web OAuth binding) must be rolled back before testing earlier migrations")
	require.EqualValues(t, 46, testkit.MigrateDownOne(t, db, 46))
	return db
}

func credentialReencryptCipher(t *testing.T) *credentialcipher.Cipher {
	t.Helper()
	cipher, err := credentialcipher.New(bytes.Repeat([]byte{0x71}, credentialcipher.KeySize))
	require.NoError(t, err)
	return cipher
}

func credentialReencryptKeyTable(t *testing.T, db *sql.DB) sql.NullString {
	t.Helper()
	var table sql.NullString
	require.NoError(t, db.QueryRowContext(context.Background(),
		`SELECT to_regclass('encryption_keys')`).Scan(&table))
	return table
}

func credentialReencryptInsertCommunity(t *testing.T, db *sql.DB, label string) string {
	t.Helper()
	id := testkit.UniqueID(t)
	did := "did:plc:" + id
	_, err := db.ExecContext(context.Background(), `
		INSERT INTO communities (
			did, handle, name, owner_did, created_by_did, hosted_by_did, created_at
		) VALUES ($1, $2, $3, $1, $1, $1, NOW())
	`, did, "c-"+label+"-"+id+".coves.social", "credential-"+label)
	require.NoError(t, err)
	return did
}

func credentialReencryptInsertAggregator(t *testing.T, db *sql.DB, label string) string {
	t.Helper()
	id := testkit.UniqueID(t)
	did := "did:plc:" + id
	_, err := db.ExecContext(context.Background(), `
		INSERT INTO aggregators (did, display_name, record_uri, record_cid)
		VALUES ($1, $2, $3, $4)
	`, did, "Credential "+label, "at://"+did+"/social.coves.aggregator.service/self", "bafy"+id)
	require.NoError(t, err)
	return did
}

type credentialReencryptCommunityRaw struct {
	password []byte
	access   []byte
	refresh  []byte
}

func credentialReencryptCommunityBytes(t *testing.T, db *sql.DB, did string) credentialReencryptCommunityRaw {
	t.Helper()
	var raw credentialReencryptCommunityRaw
	require.NoError(t, db.QueryRowContext(context.Background(), `
		SELECT pds_password_encrypted, pds_access_token_encrypted, pds_refresh_token_encrypted
		FROM communities
		WHERE did = $1
	`, did).Scan(&raw.password, &raw.access, &raw.refresh))
	return raw
}

type credentialReencryptAggregatorRaw struct {
	access  []byte
	refresh []byte
	dpop    []byte
}

func credentialReencryptAggregatorBytes(t *testing.T, db *sql.DB, did string) credentialReencryptAggregatorRaw {
	t.Helper()
	var raw credentialReencryptAggregatorRaw
	require.NoError(t, db.QueryRowContext(context.Background(), `
		SELECT oauth_access_token_encrypted, oauth_refresh_token_encrypted,
			oauth_dpop_private_key_encrypted
		FROM aggregators
		WHERE did = $1
	`, did).Scan(&raw.access, &raw.refresh, &raw.dpop))
	return raw
}

func credentialReencryptSeedLegacyCommunity(
	t *testing.T,
	db *sql.DB,
	did string,
	password string,
	accessToken *string,
	refreshToken *string,
) {
	t.Helper()
	_, err := db.ExecContext(context.Background(), `
		UPDATE communities SET
			pds_password_encrypted = pgp_sym_encrypt($2, (SELECT encode(key_data, 'hex') FROM encryption_keys WHERE id = 1)),
			pds_access_token_encrypted = CASE WHEN $3::text IS NULL THEN NULL ELSE pgp_sym_encrypt($3::text, (SELECT encode(key_data, 'hex') FROM encryption_keys WHERE id = 1)) END,
			pds_refresh_token_encrypted = CASE WHEN $4::text IS NULL THEN NULL ELSE pgp_sym_encrypt($4::text, (SELECT encode(key_data, 'hex') FROM encryption_keys WHERE id = 1)) END
		WHERE did = $1
	`, did, password, credentialReencryptNullableString(accessToken), credentialReencryptNullableString(refreshToken))
	require.NoError(t, err)
	raw := credentialReencryptCommunityBytes(t, db, did)
	credentialReencryptRequireLegacy(t, raw.password)
	if accessToken == nil {
		require.Nil(t, raw.access)
	} else {
		credentialReencryptRequireLegacy(t, raw.access)
	}
	if refreshToken == nil {
		require.Nil(t, raw.refresh)
	} else {
		credentialReencryptRequireLegacy(t, raw.refresh)
	}
}

func credentialReencryptSeedLegacyAggregator(
	t *testing.T,
	db *sql.DB,
	did string,
	accessToken *string,
	refreshToken *string,
	dpopPrivateKey *string,
) {
	t.Helper()
	_, err := db.ExecContext(context.Background(), `
		UPDATE aggregators SET
			oauth_access_token_encrypted = CASE WHEN $2::text IS NULL THEN NULL ELSE pgp_sym_encrypt($2::text, (SELECT encode(key_data, 'hex') FROM encryption_keys WHERE id = 1)) END,
			oauth_refresh_token_encrypted = CASE WHEN $3::text IS NULL THEN NULL ELSE pgp_sym_encrypt($3::text, (SELECT encode(key_data, 'hex') FROM encryption_keys WHERE id = 1)) END,
			oauth_dpop_private_key_encrypted = CASE WHEN $4::text IS NULL THEN NULL ELSE pgp_sym_encrypt($4::text, (SELECT encode(key_data, 'hex') FROM encryption_keys WHERE id = 1)) END
		WHERE did = $1
	`, did, credentialReencryptNullableString(accessToken), credentialReencryptNullableString(refreshToken),
		credentialReencryptNullableString(dpopPrivateKey))
	require.NoError(t, err)
	raw := credentialReencryptAggregatorBytes(t, db, did)
	for _, credential := range []struct {
		value      *string
		ciphertext []byte
	}{
		{value: accessToken, ciphertext: raw.access},
		{value: refreshToken, ciphertext: raw.refresh},
		{value: dpopPrivateKey, ciphertext: raw.dpop},
	} {
		if credential.value == nil {
			require.Nil(t, credential.ciphertext)
		} else {
			credentialReencryptRequireLegacy(t, credential.ciphertext)
		}
	}
}

func credentialReencryptNullableString(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

func credentialReencryptRequireLegacy(t *testing.T, ciphertext []byte) {
	t.Helper()
	require.NotEmpty(t, ciphertext, "legacy seed unexpectedly stored NULL")
	require.Equal(t, legacyCredentialVersion, ciphertext[0],
		"fixture must prove it seeded pgcrypto data rather than creating a false-green NULL")
}

func credentialReencryptAssertAppCiphertext(
	t *testing.T,
	cipher *credentialcipher.Cipher,
	ciphertext []byte,
	credentialContext string,
	wantPlaintext string,
) {
	t.Helper()
	if assert.NotEmpty(t, ciphertext) {
		assert.Equal(t, appCredentialVersion, ciphertext[0])
	}
	plaintext, err := cipher.Decrypt(ciphertext, credentialContext)
	if assert.NoError(t, err) {
		assert.Equal(t, wantPlaintext, plaintext)
	}
}
