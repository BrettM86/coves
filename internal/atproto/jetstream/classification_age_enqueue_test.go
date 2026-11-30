//go:build integration

package jetstream

import (
	"database/sql"
	"testing"
	"time"

	"Coves/internal/core/classification"
	"Coves/internal/db/postgres"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The enqueue age limit through the post and comment consumers: the consumer
// passes the incoming record's createdAt and whether the worker would send an
// image for it, so with a 7-day text-only limit an old text-only subject is
// recorded closed too_old while an old subject with an image is queued. The
// repository's clock is fixed at clsAgeNow. It stays near the present: the
// create path clamps a future createdAt to the wall clock, so a far-future
// clock would make every record look old.

var clsAgeNow = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

const (
	// clsAgeOld is an old bridged record's createdAt, years before clsAgeNow.
	clsAgeOld = "2020-06-01T00:00:00Z"
	// clsAgeRecent is a day and a half before clsAgeNow.
	clsAgeRecent = "2026-11-29T00:00:00Z"
	// clsAgeBlobCID is a valid blob CID for image embeds.
	clsAgeBlobCID = "bafkreicy44vctf2bgqnn5wwzdern7bc2khwi7ku2r66bozl4x6bsrvuj2q"
)

var clsTooOld = sql.NullString{String: classification.CloseReasonTooOld, Valid: true}

// newClsAgeFixture is the classification fixture whose repository has a
// 7-day text-only limit, no image limit, on the fixed clock.
func newClsAgeFixture(t *testing.T) *clsFixture {
	t.Helper()
	f := newClsFixtureOn(t, newAccFixture, func(repo *postgres.ClassificationRepository) *postgres.ClassificationRepository {
		return repo.WithAgeLimits(classification.AgeLimits{TextMaxAgeDays: 7, ImageMaxAgeDays: 0},
			func() time.Time { return clsAgeNow })
	})
	insertBridgedUser(t, f.db, clsCommenter, clsCommenterHandle)
	return f
}

// clsCreatedAt sets record's createdAt.
func clsCreatedAt(record map[string]interface{}, createdAt string) map[string]interface{} {
	record["createdAt"] = createdAt
	return record
}

// clsExternalThumbRecord is a post linking linkURI with a blob thumbnail.
func clsExternalThumbRecord(title, content, linkURI, thumbCID string) map[string]interface{} {
	record := clsRecord(title, content)
	record["embed"] = map[string]interface{}{
		"$type":    "social.coves.embed.external",
		"external": map[string]interface{}{"uri": linkURI, "title": "Link", "thumb": postBlob(thumbCID)},
	}
	return record
}

// assertAgeJob asserts the single job of (uri, cid) has status and reason.
func assertAgeJob(t *testing.T, f *clsFixture, uri, cid, status string, reason sql.NullString) {
	t.Helper()
	job := f.job(t, uri, cid)
	assert.Equal(t, status, job.Status, "job %s status", cid)
	assert.Equal(t, reason, job.CloseReason, "job %s close reason", cid)
}

// TestClassificationEnqueueAgeLimit_Post: post creates are recorded closed
// too_old when old and text-only (a link without a blob thumbnail counts as
// text-only), and queued when recent or carrying an image (A4).
func TestClassificationEnqueueAgeLimit_Post(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		rkey       string
		record     map[string]interface{}
		wantStatus string
		wantReason sql.NullString
	}{
		{
			name:       "old text post",
			rkey:       "clsageoldtext",
			record:     clsCreatedAt(clsRecord("Old ferry timetable", "The ferry left at nine"), clsAgeOld),
			wantStatus: classification.StatusClosed, wantReason: clsTooOld,
		},
		{
			name:       "recent text post",
			rkey:       "clsagerecenttext",
			record:     clsCreatedAt(clsRecord("New ferry timetable", "The ferry leaves at ten"), clsAgeRecent),
			wantStatus: classification.StatusQueued,
		},
		{
			name:       "old post with a gallery image",
			rkey:       "clsageoldgallery",
			record:     clsCreatedAt(postBlobRecord(accCommunity, postBlobImages(clsAgeBlobCID)), clsAgeOld),
			wantStatus: classification.StatusQueued,
		},
		{
			name: "old link post without a thumbnail",
			rkey: "clsageoldlink",
			record: clsCreatedAt(clsExternalRecord("Harbour news", "The harbour reopened",
				"https://example.com/harbour", "Harbour"), clsAgeOld),
			wantStatus: classification.StatusClosed, wantReason: clsTooOld,
		},
		{
			name: "old link post with a blob thumbnail",
			rkey: "clsageoldthumb",
			record: clsCreatedAt(clsExternalThumbRecord("Harbour photos", "The harbour at dawn",
				"https://example.com/harbour-photos", clsAgeBlobCID), clsAgeOld),
			wantStatus: classification.StatusQueued,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newClsAgeFixture(t)
			cid := "bafy" + tc.rkey
			uri := f.commit(t, "create", tc.rkey, cid, tc.record)

			require.Equal(t, 1, f.jobCount(t, uri), "the create records one job")
			assertAgeJob(t, f, uri, cid, tc.wantStatus, tc.wantReason)
		})
	}

	t.Run("content edit of an old text post", func(t *testing.T) {
		t.Parallel()
		f := newClsAgeFixture(t)
		const cidA, cidB = "bafyclsageedita", "bafyclsageeditb"
		uri := f.commit(t, "create", "clsageedit", cidA, clsCreatedAt(clsRecord("Lighthouse", "The lamp was replaced"), clsAgeOld))
		f.commit(t, "update", "clsageedit", cidB, clsCreatedAt(clsRecord("Lighthouse", "The lamp was replaced twice"), clsAgeOld))

		var storedCID string
		require.NoError(t, f.db.QueryRowContext(t.Context(), `SELECT cid FROM posts WHERE uri = $1`, uri).Scan(&storedCID))
		require.Equal(t, cidB, storedCID, "fixture: the edit applies")
		assert.Equal(t, 2, f.jobCount(t, uri))
		assertAgeJob(t, f, uri, cidA, classification.StatusClosed, clsTooOld)
		assertAgeJob(t, f, uri, cidB, classification.StatusClosed, clsTooOld)
	})

	// The update's own embed decides HasImages: an old text post recorded
	// too_old that gains a gallery image is queued (T3).
	t.Run("edit of an old text post that adds an image", func(t *testing.T) {
		t.Parallel()
		f := newClsAgeFixture(t)
		const cidA, cidB = "bafyclsageaddimga", "bafyclsageaddimgb"
		uri := f.commit(t, "create", "clsageaddimg", cidA, clsCreatedAt(clsRecord("Lighthouse", "The lamp was replaced"), clsAgeOld))
		record := clsCreatedAt(clsRecord("Lighthouse", "The lamp was replaced"), clsAgeOld)
		record["embed"] = postBlobImages(clsAgeBlobCID)
		f.commit(t, "update", "clsageaddimg", cidB, record)

		var storedCID string
		require.NoError(t, f.db.QueryRowContext(t.Context(), `SELECT cid FROM posts WHERE uri = $1`, uri).Scan(&storedCID))
		require.Equal(t, cidB, storedCID, "fixture: the edit applies")
		assert.Equal(t, 2, f.jobCount(t, uri))
		assertAgeJob(t, f, uri, cidA, classification.StatusClosed, clsTooOld)
		assertAgeJob(t, f, uri, cidB, classification.StatusQueued, sql.NullString{})
	})
}

// TestClassificationEnqueueAgeLimit_Comment: comment creates, edits and
// re-creates of an old text-only comment are recorded closed too_old; an old
// comment with an image is queued (A4).
func TestClassificationEnqueueAgeLimit_Comment(t *testing.T) {
	t.Parallel()

	t.Run("old text comment", func(t *testing.T) {
		t.Parallel()
		f := newClsAgeFixture(t)
		const postCID, commentCID = "bafyclsagecmtpost", "bafyclsagecmt"
		postURI := f.commit(t, "create", "clsagecmt", postCID, clsCreatedAt(clsRecord("Pier", "The pier was repainted"), clsAgeRecent))
		commentURI := f.comment(t, "create", "clsagecmtc", commentCID,
			clsCreatedAt(clsCommentRecord("Blue this time", postURI, postCID), clsAgeOld))

		require.Equal(t, 1, f.jobCount(t, commentURI))
		assertAgeJob(t, f, commentURI, commentCID, classification.StatusClosed, clsTooOld)
	})

	t.Run("old comment with an image", func(t *testing.T) {
		t.Parallel()
		f := newClsAgeFixture(t)
		const postCID, commentCID = "bafyclsagecmtimgpost", "bafyclsagecmtimg"
		postURI := f.commit(t, "create", "clsagecmtimg", postCID, clsCreatedAt(clsRecord("Pier", "The pier was repainted"), clsAgeRecent))
		record := clsCreatedAt(clsCommentRecord("Here it is", postURI, postCID), clsAgeOld)
		record["embed"] = commentBlobImages(postBlob(clsAgeBlobCID))
		commentURI := f.comment(t, "create", "clsagecmtimgc", commentCID, record)

		require.Equal(t, 1, f.jobCount(t, commentURI))
		assertAgeJob(t, f, commentURI, commentCID, classification.StatusQueued, sql.NullString{})
	})

	for _, op := range []string{"update", "create"} {
		name := map[string]string{"update": "edit", "create": "re-create"}[op]
		t.Run(name+" of an old text comment with a changed body", func(t *testing.T) {
			t.Parallel()
			f := newClsAgeFixture(t)
			rkey := "clsagecmt" + op
			postCID, cidA, cidB := "bafy"+rkey+"post", "bafy"+rkey+"a", "bafy"+rkey+"b"
			postURI := f.commit(t, "create", rkey, postCID, clsCreatedAt(clsRecord("Pier", "The pier was repainted"), clsAgeRecent))
			commentURI := f.comment(t, "create", rkey+"c", cidA,
				clsCreatedAt(clsCommentRecord("Blue this time", postURI, postCID), clsAgeOld))
			f.comment(t, op, rkey+"c", cidB,
				clsCreatedAt(clsCommentRecord("Green this time", postURI, postCID), clsAgeOld))

			var storedCID string
			require.NoError(t, f.db.QueryRowContext(t.Context(), `SELECT cid FROM comments WHERE uri = $1`, commentURI).Scan(&storedCID))
			require.Equal(t, cidB, storedCID, "fixture: the %s applies", name)
			assert.Equal(t, 2, f.jobCount(t, commentURI))
			assertAgeJob(t, f, commentURI, cidA, classification.StatusClosed, clsTooOld)
			assertAgeJob(t, f, commentURI, cidB, classification.StatusClosed, clsTooOld)
		})
	}
}

// TestClassificationEnqueueAgeLimit_CommentGainsImage: an edit or re-create
// of an old text comment recorded too_old that adds an image embed is queued,
// because the incoming record's embed decides HasImages (T3).
func TestClassificationEnqueueAgeLimit_CommentGainsImage(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"update", "create"} {
		name := map[string]string{"update": "edit", "create": "re-create"}[op]
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newClsAgeFixture(t)
			rkey := "clsageimg" + op
			postCID, cidA, cidB := "bafy"+rkey+"post", "bafy"+rkey+"a", "bafy"+rkey+"b"
			postURI := f.commit(t, "create", rkey, postCID, clsCreatedAt(clsRecord("Pier", "The pier was repainted"), clsAgeRecent))
			commentURI := f.comment(t, "create", rkey+"c", cidA,
				clsCreatedAt(clsCommentRecord("Blue this time", postURI, postCID), clsAgeOld))
			record := clsCreatedAt(clsCommentRecord("Blue this time", postURI, postCID), clsAgeOld)
			record["embed"] = commentBlobImages(postBlob(clsAgeBlobCID))
			f.comment(t, op, rkey+"c", cidB, record)

			var storedCID string
			require.NoError(t, f.db.QueryRowContext(t.Context(), `SELECT cid FROM comments WHERE uri = $1`, commentURI).Scan(&storedCID))
			require.Equal(t, cidB, storedCID, "fixture: the %s applies", name)
			assert.Equal(t, 2, f.jobCount(t, commentURI))
			assertAgeJob(t, f, commentURI, cidA, classification.StatusClosed, clsTooOld)
			assertAgeJob(t, f, commentURI, cidB, classification.StatusQueued, sql.NullString{})
		})
	}
}
