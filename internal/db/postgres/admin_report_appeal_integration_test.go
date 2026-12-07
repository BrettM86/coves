//go:build integration

package postgres_test

import (
	"database/sql"
	"errors"
	"sync"
	"testing"

	"Coves/internal/core/adminreports"
	"Coves/internal/core/moderation"
	"Coves/internal/db/postgres"
	"Coves/tests/fixtures"
	"Coves/tests/testkit"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Appeals of an instance nsfw label against real SQL: the subject reader, the
// in-transaction re-verification of CreateAppeal, and the two uniqueness
// rules (one open appeal per URI, one appeal per URI and CID).

// appealEditedCID is the CID a subject carries after its author edits it.
const appealEditedCID = "bafkreicy44vctf2bgqnn5wwzdern7bc2khwi7ku2r66bozl4x6bsrvuj2q"

const appealLabelAdmin = "did:plc:appeallabeladmin"

// appealFixture is the admin report repository (also the subject reader), the
// appeal service built over it, and the moderation service that labels.
type appealFixture struct {
	db         *sql.DB
	repo       adminreports.Repository
	reader     adminreports.AppealSubjectReader
	service    adminreports.Service
	moderation moderation.Service
}

func newAppealFixture(t *testing.T) appealFixture {
	t.Helper()
	db := testkit.DB(t)
	repo := postgres.NewAdminReportRepository(db, fixtures.ModerationOutcomeGates(t))
	reader, ok := repo.(adminreports.AppealSubjectReader)
	require.True(t, ok, "the admin report repository is the appeal subject reader")
	return appealFixture{
		db: db, repo: repo, reader: reader,
		service:    adminreports.NewService(repo, adminreports.WithAppealSubjectReader(reader)),
		moderation: newPostgresModerationService(t, db),
	}
}

// labelledComment is an indexed comment carrying an active instance nsfw label.
func (f appealFixture) labelledComment(t *testing.T) (subject moderation.StrongRef, authorDID, labelActionID string) {
	t.Helper()
	subject, authorDID, _ = indexedModerationComment(t, f.db, true, "")
	return subject, authorDID, labelPost(t, f.moderation, appealLabelAdmin, subject, "v0", "appeal-label").Action.ID
}

func (f appealFixture) submit(t *testing.T, reporterDID string, subject moderation.StrongRef) (*adminreports.Report, error) {
	t.Helper()
	return f.service.SubmitAppeal(t.Context(), adminreports.AppealRequest{
		ReporterDID: reporterDID, SubjectURI: subject.URI, SubjectCID: subject.CID, Reason: "the image is a painting",
	})
}

func (f appealFixture) retract(t *testing.T, subject moderation.StrongRef, actionID, version string) {
	t.Helper()
	result, err := f.moderation.RetractContentLabel(t.Context(), appealLabelAdmin, moderation.RetractContentLabelRequest{
		ActionID: actionID, ReviewedSubject: &subject, ExpectedVersion: version, IdempotencyKey: "appeal-retract-" + version,
	})
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, moderation.OutcomeApplied, result.Outcome)
}

// reindexComment is the comment consumer storing an edit of the comment.
func reindexComment(t *testing.T, db *sql.DB, uri, cid string) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `UPDATE comments SET cid = $2 WHERE uri = $1`, uri, cid)
	require.NoError(t, err)
}

func appealRows(t *testing.T, db *sql.DB, uri string) int {
	t.Helper()
	var count int
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM admin_reports WHERE target_uri = $1`, uri).Scan(&count))
	return count
}

// insertAppealLabelDecision writes an active nsfw label decision by authority
// in the given scope, as a decision inherited from another labeler would be.
func insertAppealLabelDecision(t *testing.T, db *sql.DB, subject moderation.StrongRef, communityDID, authority, scopeKind, scopeCommunity string) {
	t.Helper()
	id := testkit.TID()
	_, err := db.ExecContext(t.Context(), `
		INSERT INTO moderation_actions
			(id, actor_did, authority_did, scope_kind, scope_community_did, subject_uri, subject_collection,
			 subject_community_did, observed_cid, action, label_value, origin, created_at)
		VALUES ($1, $2, $2, $3, NULLIF($4, ''), $5, $6, $7, $8, 'label', 'nsfw', 'inherited', NOW())
	`, id, authority, scopeKind, scopeCommunity, subject.URI, moderation.PostV2Collection, communityDID, subject.CID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO moderation_decisions
			(authority_did, scope_kind, scope_community_did, subject_uri, kind, value, active_action_id, active)
		VALUES ($1, $2, NULLIF($3, ''), $4, 'label', 'nsfw', $5, true)
	`, authority, scopeKind, scopeCommunity, subject.URI, id)
	require.NoError(t, err)
}

// B7: a comment author's appeal of an instance nsfw label is stored with the
// appealed version and action.
func TestAdminReportAppeal_StoresTheAppealOfALabelledComment(t *testing.T) {
	f := newAppealFixture(t)
	subject, authorDID, labelActionID := f.labelledComment(t)

	report, err := f.submit(t, authorDID, subject)
	require.NoError(t, err)
	require.NotNil(t, report)
	assert.NotZero(t, report.ID)

	var reporter, targetURI, targetType, reason, explanation, status, subjectCID, appealedActionID string
	require.NoError(t, f.db.QueryRowContext(t.Context(), `
		SELECT reporter_did, target_uri, target_type, reason, explanation, status, subject_cid, appealed_action_id
		FROM admin_reports WHERE id = $1`, report.ID,
	).Scan(&reporter, &targetURI, &targetType, &reason, &explanation, &status, &subjectCID, &appealedActionID))
	assert.Equal(t, authorDID, reporter)
	assert.Equal(t, subject.URI, targetURI)
	assert.Equal(t, "comment", targetType)
	assert.Equal(t, "appeal", reason)
	assert.Equal(t, "the image is a painting", explanation)
	assert.Equal(t, "open", status)
	assert.Equal(t, "bafyreigj3fwnwjuzr35k2kuzmb5dixxczrzjhqkr5srlqplsh6gq3bj3si", subjectCID)
	assert.Equal(t, labelActionID, appealedActionID)
}

// B8: the subject reader names the record's author (never the repository of a
// legacy community post) and only an active nsfw label decision by this
// instance at instance scope.
func TestAdminReportAppeal_SubjectReaderFacts(t *testing.T) {
	type subjectCase struct {
		subject moderation.StrongRef
		want    adminreports.AppealSubject
	}
	for _, test := range []struct {
		name  string
		setup func(t *testing.T, f appealFixture) subjectCase
	}{
		{name: "legacy community post names its author and its label", setup: func(t *testing.T, f appealFixture) subjectCase {
			communityDID, authorDID := moderationPostActors(t, f.db)
			subject := indexedModerationPost(t, f.db, moderation.LegacyPostCollection, communityDID, authorDID, "legacy appeal", "")
			label := labelPost(t, f.moderation, appealLabelAdmin, subject, "v0", "legacy-label")
			return subjectCase{subject, adminreports.AppealSubject{
				URI: subject.URI, CID: moderationPostCID,
				AuthorDID: authorDID, TargetType: adminreports.TargetTypePost, ActiveLabelActionID: label.Action.ID,
			}}
		}},
		{name: "comment names its commenter and its label", setup: func(t *testing.T, f appealFixture) subjectCase {
			subject, authorDID, labelActionID := f.labelledComment(t)
			return subjectCase{subject, adminreports.AppealSubject{
				URI: subject.URI, CID: moderationCommentCID,
				AuthorDID: authorDID, TargetType: adminreports.TargetTypeComment, ActiveLabelActionID: labelActionID,
			}}
		}},
		{name: "self-label only is no active label", setup: func(t *testing.T, f appealFixture) subjectCase {
			communityDID, authorDID := moderationPostActors(t, f.db)
			subject := indexedModerationPost(t, f.db, moderation.PostV2Collection, communityDID, authorDID, "self labelled", "")
			_, err := f.db.ExecContext(t.Context(), `UPDATE posts SET content_labels = '{"values":[{"val":"nsfw"}]}'::jsonb WHERE uri = $1`, subject.URI)
			require.NoError(t, err)
			return subjectCase{subject, adminreports.AppealSubject{
				URI: subject.URI, CID: moderationPostCID,
				AuthorDID: authorDID, TargetType: adminreports.TargetTypePost,
			}}
		}},
		{name: "community-scope label only is no active label", setup: func(t *testing.T, f appealFixture) subjectCase {
			communityDID, authorDID := moderationPostActors(t, f.db)
			subject := indexedModerationPost(t, f.db, moderation.PostV2Collection, communityDID, authorDID, "community labelled", "")
			insertAppealLabelDecision(t, f.db, subject, communityDID, fixtures.InstanceDID(), moderation.ScopeCommunity, communityDID)
			return subjectCase{subject, adminreports.AppealSubject{
				URI: subject.URI, CID: moderationPostCID,
				AuthorDID: authorDID, TargetType: adminreports.TargetTypePost,
			}}
		}},
		{name: "label from another authority is no active label", setup: func(t *testing.T, f appealFixture) subjectCase {
			communityDID, authorDID := moderationPostActors(t, f.db)
			subject := indexedModerationPost(t, f.db, moderation.PostV2Collection, communityDID, authorDID, "foreign labelled", "")
			insertAppealLabelDecision(t, f.db, subject, communityDID, "did:plc:appealforeignlabeler", moderation.ScopeInstance, "")
			return subjectCase{subject, adminreports.AppealSubject{
				URI: subject.URI, CID: moderationPostCID,
				AuthorDID: authorDID, TargetType: adminreports.TargetTypePost,
			}}
		}},
		{name: "retracted instance label is no active label", setup: func(t *testing.T, f appealFixture) subjectCase {
			subject, authorDID, labelActionID := f.labelledComment(t)
			f.retract(t, subject, labelActionID, "v1")
			return subjectCase{subject, adminreports.AppealSubject{
				URI: subject.URI, CID: moderationCommentCID,
				AuthorDID: authorDID, TargetType: adminreports.TargetTypeComment,
			}}
		}},
		{name: "instance removal without a label is no active label", setup: func(t *testing.T, f appealFixture) subjectCase {
			communityDID, authorDID := moderationPostActors(t, f.db)
			subject := indexedModerationPost(t, f.db, moderation.PostV2Collection, communityDID, authorDID, "removed", "")
			removeIndexedModerationPost(t, f.moderation, subject)
			return subjectCase{subject, adminreports.AppealSubject{
				URI: subject.URI, CID: moderationPostCID,
				AuthorDID: authorDID, TargetType: adminreports.TargetTypePost,
			}}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAppealFixture(t)
			c := test.setup(t, f)
			got, err := f.reader.AppealSubject(t.Context(), c.subject.URI)
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, c.want, *got)
		})
	}

	t.Run("unindexed subject is not indexed", func(t *testing.T) {
		f := newAppealFixture(t)
		got, err := f.reader.AppealSubject(t.Context(), "at://did:plc:appealnobody/social.coves.community.comment/3lqqqqqqqqqq2")
		assert.ErrorIs(t, err, adminreports.ErrSubjectNotIndexed)
		assert.Nil(t, got)
	})
}

// B9: one open appeal per URI and one appeal per URI and CID, in any status.
func TestAdminReportAppeal_Uniqueness(t *testing.T) {
	for _, test := range []struct {
		name        string
		firstStatus adminreports.Status
		editedCID   string
		wantErr     error
		wantRows    int
	}{
		{name: "second appeal while the first is open", firstStatus: adminreports.StatusOpen, wantErr: adminreports.ErrAppealAlreadyOpen, wantRows: 1},
		{name: "same version after the first is resolved", firstStatus: adminreports.StatusResolved, wantErr: adminreports.ErrAlreadyAppealed, wantRows: 1},
		{name: "edited version after the first is resolved", firstStatus: adminreports.StatusResolved, editedCID: appealEditedCID, wantRows: 2},
		{name: "edited version while the first is open", firstStatus: adminreports.StatusOpen, editedCID: appealEditedCID, wantErr: adminreports.ErrAppealAlreadyOpen, wantRows: 1},
		{name: "edited version while the first is under review", firstStatus: adminreports.StatusReviewing, editedCID: appealEditedCID, wantErr: adminreports.ErrAppealAlreadyOpen, wantRows: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAppealFixture(t)
			subject, authorDID, _ := f.labelledComment(t)
			first, err := f.submit(t, authorDID, subject)
			require.NoError(t, err)
			require.NotNil(t, first)
			if test.firstStatus != adminreports.StatusOpen {
				require.NoError(t, f.repo.UpdateStatus(t.Context(), first.ID, string(test.firstStatus), "did:plc:appealreviewer", "reviewed"))
			}
			if test.editedCID != "" {
				reindexComment(t, f.db, subject.URI, test.editedCID)
				subject.CID = test.editedCID
			}

			second, err := f.submit(t, authorDID, subject)
			if test.wantErr == nil {
				require.NoError(t, err)
				assert.NotNil(t, second)
			} else {
				assert.ErrorIs(t, err, test.wantErr)
				assert.Nil(t, second)
			}
			assert.Equal(t, test.wantRows, appealRows(t, f.db, subject.URI))
		})
	}

	t.Run("two concurrent appeals store one", func(t *testing.T) {
		f := newAppealFixture(t)
		subject, authorDID, _ := f.labelledComment(t)
		start := make(chan struct{})
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, errs[i] = f.service.SubmitAppeal(t.Context(), adminreports.AppealRequest{
					ReporterDID: authorDID, SubjectURI: subject.URI, SubjectCID: subject.CID, Reason: "the image is a painting",
				})
			}()
		}
		close(start)
		wg.Wait()

		accepted, refused := 0, 0
		for _, err := range errs {
			switch {
			case err == nil:
				accepted++
			case errors.Is(err, adminreports.ErrAppealAlreadyOpen):
				refused++
			default:
				t.Errorf("unexpected appeal error: %v", err)
			}
		}
		assert.Equal(t, 1, accepted, "exactly one concurrent appeal is accepted")
		assert.Equal(t, 1, refused, "the other is refused as already open")
		assert.Equal(t, 1, appealRows(t, f.db, subject.URI))
	})

	t.Run("schema refuses appeal columns that do not match the reason", func(t *testing.T) {
		for _, row := range []struct {
			name, reason string
		}{
			{name: "non-appeal row with a subject CID", reason: "spam"},
			{name: "appeal row without an appealed action", reason: "appeal"},
		} {
			t.Run(row.name, func(t *testing.T) {
				db := testkit.DB(t)
				_, err := db.ExecContext(t.Context(), `
					INSERT INTO admin_reports (reporter_did, target_uri, target_type, reason, status, subject_cid)
					VALUES ('did:plc:appealschema', 'at://did:plc:appealschema/social.coves.community.comment/3lqqqqqqqqqq2',
					        'comment', $1, 'open', 'bafyreigj3fwnwjuzr35k2kuzmb5dixxczrzjhqkr5srlqplsh6gq3bj3si')`, row.reason)
				var pqErr *pq.Error
				require.True(t, errors.As(err, &pqErr), "the insert is refused by Postgres: %v", err)
				assert.Equal(t, "23514", string(pqErr.Code), "a check violation, got %s: %s", pqErr.Code, pqErr.Message)
			})
		}
	})
}

// B10: CreateAppeal re-verifies in its transaction what the service read.
func TestAdminReportAppeal_CreateReverifiesTheSubject(t *testing.T) {
	for _, test := range []struct {
		name    string
		between func(t *testing.T, f appealFixture, subject moderation.StrongRef, authorDID, labelActionID string)
		wantErr error
	}{
		{
			name: "label retracted after the read", wantErr: adminreports.ErrNoActiveLabel,
			between: func(t *testing.T, f appealFixture, subject moderation.StrongRef, _, labelActionID string) {
				f.retract(t, subject, labelActionID, "v1")
			},
		},
		{
			name: "label superseded by a new label after the read", wantErr: adminreports.ErrNoActiveLabel,
			between: func(t *testing.T, f appealFixture, subject moderation.StrongRef, _, labelActionID string) {
				f.retract(t, subject, labelActionID, "v1")
				labelPost(t, f.moderation, appealLabelAdmin, subject, "v2", "appeal-relabel")
			},
		},
		{
			name: "subject edited after the read", wantErr: adminreports.ErrSubjectChanged,
			between: func(t *testing.T, f appealFixture, subject moderation.StrongRef, _, _ string) {
				reindexComment(t, f.db, subject.URI, appealEditedCID)
			},
		},
		{
			name: "reporter erased", wantErr: adminreports.ErrReporterErased,
			between: func(t *testing.T, f appealFixture, _ moderation.StrongRef, authorDID, _ string) {
				_, err := f.db.ExecContext(t.Context(), `INSERT INTO deleted_accounts (did, deleted_at) VALUES ($1, NOW())`, authorDID)
				require.NoError(t, err)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAppealFixture(t)
			subject, authorDID, labelActionID := f.labelledComment(t)
			test.between(t, f, subject, authorDID, labelActionID)
			subjectCID := subject.CID
			err := f.repo.CreateAppeal(t.Context(), &adminreports.Report{
				ReporterDID: authorDID, TargetURI: subject.URI, TargetType: adminreports.TargetTypeComment,
				Reason: adminreports.ReasonAppeal, Explanation: "the image is a painting", Status: adminreports.StatusOpen,
				SubjectCID: &subjectCID, AppealedActionID: &labelActionID,
			})
			assert.ErrorIs(t, err, test.wantErr)
			assert.Equal(t, 0, appealRows(t, f.db, subject.URI), "nothing is stored")
		})
	}
}
