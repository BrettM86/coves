//go:build integration

package jetstream

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"regexp"
	"testing"
	"time"

	"Coves/internal/core/classification"
	"Coves/internal/core/users"
	"Coves/internal/crypto/credentialcipher/credentialciphertest"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The age limit applies only to records by bridged authors: an author whose
// indexed users row has a trusted bridge PDS and a handle under that bridge's
// domain (BridgeTrust.TrustsActor). createdAt is author-asserted, so a native
// author's old record is queued whatever its createdAt. Bridged is
// default-deny: no BridgeTrust wired, an author not indexed, an allowlisted
// PDS with an off-domain handle, or a failed author lookup all count as
// native, and the record is queued (B2, B3).

// clsAgeAuthor is how the post author and the commenter are indexed.
type clsAgeAuthor int

const (
	// clsAgeBridged is indexed on the trusted bridge PDS with a handle under
	// its domain.
	clsAgeBridged clsAgeAuthor = iota
	// clsAgeNative is indexed on a native PDS.
	clsAgeNative
	// clsAgeOffDomain is indexed on the trusted bridge PDS with a handle off
	// its domain: the PDS URL is self-asserted, so this is not bridged.
	clsAgeOffDomain
	// clsAgeUnindexed has no users row.
	clsAgeUnindexed
	// clsAgeLookupFails is indexed as bridged, but reading the users row
	// fails.
	clsAgeLookupFails
)

// clsAgeIdentity is the users row of did for author, or ok false when the
// author has no row.
func clsAgeIdentity(author clsAgeAuthor, label string) (handle, pdsURL string, ok bool) {
	switch author {
	case clsAgeBridged, clsAgeLookupFails:
		return label + ".bridge.test", bridgedTestPDS, true
	case clsAgeNative:
		return label + ".test", bridgedTestNativePDS, true
	case clsAgeOffDomain:
		return label + ".test", bridgedTestPDS, true
	default:
		return "", "", false
	}
}

// clsAgeEvaluation is the evaluation newClsFixtureOn enqueues under.
var clsAgeEvaluation = classification.Evaluation{
	PolicyVersion: "v1",
	TextModelID:   "@cf/cloudflare/clef-flash",
	ImageModelID:  "@cf/cloudflare/clef",
}

// errClsUsersLookup is the failure a failing author lookup returns.
var errClsUsersLookup = errors.New("users lookup failed")

// newClsAuthorAgeFixture is the classification fixture with a 7-day
// text-only limit on the fixed clock, the post author (accAuthor) and the
// commenter (clsCommenter) indexed as author says, and both consumers
// trusting the test bridge PDS when trusted. The post consumer reads its
// author through the real user service, or through a failing one for
// clsAgeLookupFails; the comment consumer reads its users rows through a
// database whose users reads for clsCommenter fail on the server for
// clsAgeLookupFails.
func newClsAuthorAgeFixture(t *testing.T, author clsAgeAuthor, trusted bool) *clsFixture {
	t.Helper()
	var repo *postgres.ClassificationRepository
	f := newClsFixtureOn(t, clsAgePostConsumer(author, trusted), func(r *postgres.ClassificationRepository) *postgres.ClassificationRepository {
		repo = r.WithAgeLimits(classification.AgeLimits{TextMaxAgeDays: 7, ImageMaxAgeDays: 0},
			func() time.Time { return clsAgeNow })
		return repo
	})
	if handle, pdsURL, ok := clsAgeIdentity(author, "acccommenter"); ok {
		insertBridgedUserOnPDS(t, f.db, clsCommenter, handle, pdsURL)
	}
	commentDB := f.db
	if author == clsAgeLookupFails {
		commentDB = clsUsersLookupFailingDB(t, f.db, clsCommenter)
	}
	options := []CommentEventConsumerOption{WithCommentClassificationEnqueuer(repo, clsAgeEvaluation)}
	if trusted {
		options = append(options, WithCommentBridgeTrust(bridgeTrustForTests()))
	}
	f.comments = NewCommentEventConsumer(postgres.NewCommentRepository(commentDB), commentDB, options...)
	return f
}

// clsAgePostConsumer builds the post consumer fixture for author.
func clsAgePostConsumer(author clsAgeAuthor, trusted bool) func(*testing.T, *sql.DB, ...PostEventConsumerOption) accFixture {
	return func(t *testing.T, db *sql.DB, opts ...PostEventConsumerOption) accFixture {
		t.Helper()
		insertBridgedCommunity(t, db, accCommunity, "acccommunity.test", accAuthor)
		if handle, pdsURL, ok := clsAgeIdentity(author, "accauthor"); ok {
			insertBridgedUserOnPDS(t, db, accAuthor, handle, pdsURL)
		}
		userService := users.NewUserService(postgres.NewUserRepository(db), nil, "", nil, "")
		if author == clsAgeLookupFails {
			failing := newMockUserService()
			failing.shouldFailGet = true
			failing.getError = errClsUsersLookup
			userService = failing
		}
		admissions := postgres.NewAdmissionRepository(db, fixtures.ModerationOutcomeGates(t))
		wired := []PostEventConsumerOption{
			WithAdmissions(admissions),
			WithDeletedAccounts(postgres.NewDeletedAccountRepository(db)),
		}
		if trusted {
			wired = append(wired, WithPostBridgeTrust(bridgeTrustForTests()))
		}
		return accFixture{
			consumer: NewPostEventConsumer(
				postgres.NewPostRepository(db),
				postgres.NewCommunityRepository(db, credentialciphertest.Fixed()),
				userService,
				db,
				append(wired, opts...)...,
			),
			admissions: admissions,
			db:         db,
		}
	}
}

// clsUsersRead matches a statement reading the users table.
var clsUsersRead = regexp.MustCompile(`(?is)\b(from|join)\s+users\b`)

// clsUsersLookupFailingDB opens a second pool on base's database in which a
// query that reads the users table with failDID among its arguments is sent
// to the server as a division by zero instead, so it fails there (aborting a
// transaction it runs in) while every other statement runs as written.
func clsUsersLookupFailingDB(t *testing.T, base *sql.DB, failDID string) *sql.DB {
	t.Helper()
	var name string
	require.NoError(t, base.QueryRowContext(t.Context(), `SELECT current_database()`).Scan(&name))
	connector, err := pq.NewConnector(testkit.Endpoints().Postgres.URL(name))
	require.NoError(t, err)
	db := sql.OpenDB(clsFaultConnector{base: connector, failDID: failDID})
	db.SetMaxOpenConns(4)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

type clsFaultConnector struct {
	base    driver.Connector
	failDID string
}

func (c clsFaultConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return clsFaultConn{Conn: conn, failDID: c.failDID}, nil
}

func (c clsFaultConnector) Driver() driver.Driver { return c.base.Driver() }

// clsFaultConn forwards to the pq connection, rewriting a failing users read.
type clsFaultConn struct {
	driver.Conn
	failDID string
}

func (c clsFaultConn) rewrite(query string, args []driver.NamedValue) (string, []driver.NamedValue) {
	if !clsUsersRead.MatchString(query) {
		return query, args
	}
	for _, arg := range args {
		if s, ok := arg.Value.(string); ok && s == c.failDID {
			return `SELECT 1/0`, nil
		}
	}
	return query, args
}

func (c clsFaultConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	queryer, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	query, args = c.rewrite(query, args)
	return queryer.QueryContext(ctx, query, args)
}

func (c clsFaultConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	execer, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	query, args = c.rewrite(query, args)
	return execer.ExecContext(ctx, query, args)
}

func (c clsFaultConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if beginner, ok := c.Conn.(driver.ConnBeginTx); ok {
		return beginner.BeginTx(ctx, opts)
	}
	return c.Conn.Begin() //nolint:staticcheck // fallback for a driver without BeginTx
}

func (c clsFaultConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if preparer, ok := c.Conn.(driver.ConnPrepareContext); ok {
		return preparer.PrepareContext(ctx, query)
	}
	return c.Prepare(query)
}

// clsAgeOldPost creates an old text post by accAuthor at rkey and returns its
// URI and CID.
func clsAgeOldPost(t *testing.T, f *clsFixture, rkey string) (string, string) {
	t.Helper()
	cid := "bafy" + rkey
	uri := f.commit(t, "create", rkey, cid, clsCreatedAt(clsRecord("Old ferry timetable", "The ferry left at nine"), clsAgeOld))
	return uri, cid
}

// clsAgeOldComment creates a recent post and an old text comment on it by
// clsCommenter, and returns the comment's URI and CID.
func clsAgeOldComment(t *testing.T, f *clsFixture, rkey string) (string, string) {
	t.Helper()
	postCID, commentCID := "bafy"+rkey+"post", "bafy"+rkey+"c"
	postURI := f.commit(t, "create", rkey, postCID, clsCreatedAt(clsRecord("Pier", "The pier was repainted"), clsAgeRecent))
	commentURI := f.comment(t, "create", rkey+"c", commentCID,
		clsCreatedAt(clsCommentRecord("Blue this time", postURI, postCID), clsAgeOld))
	var stored string
	require.NoError(t, f.db.QueryRowContext(t.Context(), `SELECT cid FROM comments WHERE uri = $1`, commentURI).Scan(&stored),
		"fixture: the comment is indexed")
	require.Equal(t, commentCID, stored, "fixture: the comment is indexed")
	return commentURI, commentCID
}

// TestClassificationEnqueueAgeLimit_OnlyBridgedAuthors: with a BridgeTrust
// wired, an old text post or comment is recorded closed too_old only when its
// author is indexed on the trusted bridge PDS with a handle under its domain;
// a native author, an off-domain handle on the bridge PDS, an author not
// indexed and a failed author lookup are all queued (B2, folds 1, 2, 5).
// Without a BridgeTrust even a bridge-indexed author is queued (B3).
func TestClassificationEnqueueAgeLimit_OnlyBridgedAuthors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		author     clsAgeAuthor
		trusted    bool
		wantStatus string
		wantReason sql.NullString
	}{
		{"bridged author", clsAgeBridged, true, classification.StatusClosed, clsTooOld},
		{"native author", clsAgeNative, true, classification.StatusQueued, sql.NullString{}},
		{"bridge PDS with an off-domain handle", clsAgeOffDomain, true, classification.StatusQueued, sql.NullString{}},
		{"author not indexed", clsAgeUnindexed, true, classification.StatusQueued, sql.NullString{}},
		{"author lookup fails", clsAgeLookupFails, true, classification.StatusQueued, sql.NullString{}},
		{"no bridge trust wired", clsAgeBridged, false, classification.StatusQueued, sql.NullString{}},
	}
	for _, tc := range cases {
		t.Run("post by "+tc.name, func(t *testing.T) {
			t.Parallel()
			f := newClsAuthorAgeFixture(t, tc.author, tc.trusted)

			uri, cid := clsAgeOldPost(t, f, "clsagebrpost")

			require.Equal(t, 1, f.jobCount(t, uri), "the create records one job")
			assertAgeJob(t, f, uri, cid, tc.wantStatus, tc.wantReason)
		})
		t.Run("comment by "+tc.name, func(t *testing.T) {
			t.Parallel()
			f := newClsAuthorAgeFixture(t, tc.author, tc.trusted)

			uri, cid := clsAgeOldComment(t, f, "clsagebrcmt")

			require.Equal(t, 1, f.jobCount(t, uri), "the create records one job")
			assertAgeJob(t, f, uri, cid, tc.wantStatus, tc.wantReason)
		})
	}
}

// TestClassificationEnqueueAgeLimit_NativeEditOfASkippedPost: a native
// author's old text post whose only job is closed too_old (skipped before the
// limit was narrowed to bridged authors) is queued at its new CID when its
// content is edited (B2, fold 3).
func TestClassificationEnqueueAgeLimit_NativeEditOfASkippedPost(t *testing.T) {
	t.Parallel()
	f := newClsAuthorAgeFixture(t, clsAgeNative, true)
	const cidA, cidB = "bafyclsagenatedita", "bafyclsagenateditb"
	uri := f.commit(t, "create", "clsagenatedit", cidA, clsCreatedAt(clsRecord("Lighthouse", "The lamp was replaced"), clsAgeOld))
	_, err := f.db.ExecContext(t.Context(), `
		UPDATE classification_jobs SET status = $2, close_reason = $3
		WHERE subject_uri = $1`, uri, classification.StatusClosed, classification.CloseReasonTooOld)
	require.NoError(t, err)
	require.Equal(t, 1, f.jobCount(t, uri), "fixture: the post has one job")
	assertAgeJob(t, f, uri, cidA, classification.StatusClosed, clsTooOld)

	f.commit(t, "update", "clsagenatedit", cidB, clsCreatedAt(clsRecord("Lighthouse", "The lamp was replaced twice"), clsAgeOld))

	var storedCID string
	require.NoError(t, f.db.QueryRowContext(t.Context(), `SELECT cid FROM posts WHERE uri = $1`, uri).Scan(&storedCID))
	require.Equal(t, cidB, storedCID, "fixture: the edit applies")
	assert.Equal(t, 2, f.jobCount(t, uri))
	assertAgeJob(t, f, uri, cidA, classification.StatusClosed, clsTooOld)
	assertAgeJob(t, f, uri, cidB, classification.StatusQueued, sql.NullString{})
}
