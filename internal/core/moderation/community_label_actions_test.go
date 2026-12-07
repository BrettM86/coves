package moderation_test

import (
	"context"
	"testing"

	"Coves/internal/core/moderation"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// A Bluesky post: an AT-URI, but not a Coves post or comment.
	labelForeignPostURI = "at://did:plc:rosterauthor/app.bsky.feed.post/3kpostalpha1"
	labelStartVersion   = 3
	// A CID of commentAlphaURI other than the indexed one.
	labelCommentEditedCID = "bafyreiacommentalphaeditedaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

// newCommunityLabelFixture is the comment fixture with both label subjects
// markable in rosteralpha: postAlphaURI accepted at postAlphaCID and
// commentAlphaURI visible at commentAlphaCID, each at labelStartVersion with
// no mark, and postAlphaURI's community resolvable through a label decision.
func newCommunityLabelFixture(t *testing.T) *communityCommentFixture {
	t.Helper()
	f := newCommunityCommentFixture(t)
	f.seedAcceptedPost("accepted", postAlphaCID, postAlphaCID)
	f.seedVisibleComment()
	f.store.seedLabelSubject(postAlphaURI, "nsfw", moderation.CommunityLabelSubjectState{
		CommunityDID: rosterCommunity, Indexed: true, AdmissionStatus: "accepted",
		CID: postAlphaCID, Version: labelStartVersion,
	})
	f.store.seedLabelSubject(commentAlphaURI, "nsfw", moderation.CommunityLabelSubjectState{
		CommunityDID: rosterCommunity, Comment: true, Indexed: true,
		CID: commentAlphaCID, Version: labelStartVersion,
	})
	f.contentLabels.set(postAlphaURI, "nsfw", rosterCommunity)
	return f
}

func (f *communityCommentFixture) labelContent(actorDID, subjectURI, cid, value string, expectedVersion int64, key string) (*moderation.CommunityActionResult, error) {
	return f.service.LabelContent(context.Background(), moderation.CommunityLabelContentRequest{
		ActorDID: actorDID, SubjectURI: subjectURI, SubjectCID: cid, LabelValue: value,
		ExpectedVersion: expectedVersion, IdempotencyKey: key,
	})
}

func (f *communityCommentFixture) retractContentLabel(actorDID, subjectURI, value string, expectedVersion int64, key string) (*moderation.CommunityActionResult, error) {
	return f.service.RetractContentLabel(context.Background(), moderation.CommunityRetractContentLabelRequest{
		ActorDID: actorDID, SubjectURI: subjectURI, LabelValue: value,
		ExpectedVersion: expectedVersion, IdempotencyKey: key,
	})
}

// assertNothingReadAfterRefusal: no action transaction opened, no label
// subject state read, no community repo opened, nothing written.
func (f *communityCommentFixture) assertNothingReadAfterRefusal(t *testing.T) {
	t.Helper()
	assert.Empty(t, f.store.locksSnapshot(), "no action transaction may open")
	assert.Empty(t, f.store.labelReadsSnapshot(), "the label subject state may not be read")
	assert.Empty(t, f.factory.openedSnapshot(), "the community repo may not be opened")
	f.assertPostNothingWritten(t)
}

// B1: a label value other than nsfw is UnsupportedLabel; an empty
// idempotency key, a negative expectedVersion or a subject that is not a post
// or comment AT-URI is InvalidRequest. Each is refused before any resolver,
// authorizer or store read, for both procedures.
func TestCommunityLabelActions_RequestValidation(t *testing.T) {
	cases := []struct {
		name    string
		retract bool
		subject string
		value   string
		version int64
		key     string
		want    error
	}{
		{name: "label with an unsupported value", subject: postAlphaURI, value: "gore", version: labelStartVersion, key: "label-1", want: moderation.ErrUnsupportedLabel},
		{name: "retract with an unsupported value", retract: true, subject: postAlphaURI, value: "gore", version: labelStartVersion, key: "retract-1", want: moderation.ErrUnsupportedLabel},
		{name: "label with an empty idempotency key", subject: postAlphaURI, value: "nsfw", version: labelStartVersion, want: moderation.ErrInvalidRequest},
		{name: "retract with an empty idempotency key", retract: true, subject: commentAlphaURI, value: "nsfw", version: labelStartVersion, want: moderation.ErrInvalidRequest},
		{name: "label with a negative expectedVersion", subject: commentAlphaURI, value: "nsfw", version: -1, key: "label-1", want: moderation.ErrInvalidRequest},
		{name: "retract with a negative expectedVersion", retract: true, subject: postAlphaURI, value: "nsfw", version: -1, key: "retract-1", want: moderation.ErrInvalidRequest},
		{name: "label of a record that is not a post or comment", subject: labelForeignPostURI, value: "nsfw", version: labelStartVersion, key: "label-1", want: moderation.ErrInvalidRequest},
		{name: "retract of a community removal record", retract: true, subject: postAlphaRemovalURI, value: "nsfw", version: labelStartVersion, key: "retract-1", want: moderation.ErrInvalidRequest},
		{name: "label of a subject that is not an AT-URI", subject: "https://coves.social/post/3kpostalpha1", value: "nsfw", version: labelStartVersion, key: "label-1", want: moderation.ErrInvalidRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newCommunityLabelFixture(t)
			// A non-post subject must not be resolved through any index either.
			f.resolver.communities[labelForeignPostURI] = rosterCommunity
			f.comments.communities[labelForeignPostURI] = rosterCommunity
			f.contentLabels.set(postAlphaRemovalURI, "nsfw", rosterCommunity)

			var err error
			if tc.retract {
				_, err = f.retractContentLabel(rosterModerator, tc.subject, tc.value, tc.version, tc.key)
			} else {
				_, err = f.labelContent(rosterModerator, tc.subject, postAlphaCID, tc.value, tc.version, tc.key)
			}

			require.ErrorIs(t, err, tc.want)
			assert.Empty(t, f.resolver.lookupsSnapshot(), "no post may be resolved for an invalid request")
			assert.Empty(t, f.comments.lookupsSnapshot(), "no comment may be resolved for an invalid request")
			assert.Empty(t, f.contentLabels.lookupsSnapshot(), "no label decision may be read for an invalid request")
			assert.Empty(t, f.authorizes.callsSnapshot(), "no authorization for an invalid request")
			f.assertNothingReadAfterRefusal(t)
		})
	}
}

// B1: a caller the authorizer refuses is Forbidden: no action transaction,
// no label subject state read and no community repo opened after the
// refusal, for both procedures.
func TestCommunityLabelActions_AuthorizationRefusedBeforeAnyRead(t *testing.T) {
	cases := []struct {
		name    string
		retract bool
	}{
		{name: "label by a caller holding no role"},
		{name: "retract by a caller holding no role", retract: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newCommunityLabelFixture(t)

			var err error
			if tc.retract {
				_, err = f.retractContentLabel(rosterOutsider, postAlphaURI, "nsfw", labelStartVersion, "retract-1")
			} else {
				_, err = f.labelContent(rosterOutsider, postAlphaURI, postAlphaCID, "nsfw", labelStartVersion, "label-1")
			}

			require.ErrorIs(t, err, moderation.ErrForbidden)
			assert.Equal(t, []string{rosterCommunity}, f.authorizes.callsSnapshot(), "the refusal is the authorizer's, for the post's community")
			f.assertNothingReadAfterRefusal(t)
		})
	}
}

// markablePostState is an accepted, indexed, unremoved post in rosteralpha at
// postAlphaCID with no mark.
func markablePostState() moderation.CommunityLabelSubjectState {
	return moderation.CommunityLabelSubjectState{
		CommunityDID: rosterCommunity, Indexed: true, AdmissionStatus: "accepted",
		CID: postAlphaCID, Version: labelStartVersion,
	}
}

// markableCommentState is an indexed, unremoved comment in rosteralpha at
// commentAlphaCID with no mark; comments have no admission.
func markableCommentState() moderation.CommunityLabelSubjectState {
	return moderation.CommunityLabelSubjectState{
		CommunityDID: rosterCommunity, Comment: true, Indexed: true,
		CID: commentAlphaCID, Version: labelStartVersion,
	}
}

// B2: the label rules, in precedence: not indexed → PostNotFound or
// CommentNotFound; an active mark → already applied; removed by the
// community (including admission "removed") or the instance → SubjectRemoved;
// a post admission other than accepted, pending or pending_reacceptance →
// PostNotFound; a reviewed CID other than the indexed one → ContentChanged.
func TestCheckCommunityLabel(t *testing.T) {
	cases := []struct {
		name               string
		state              func(*moderation.CommunityLabelSubjectState)
		comment            bool
		reviewedCID        string
		wantAlreadyApplied bool
		wantErr            error
	}{
		{name: "accepted post at the reviewed CID", reviewedCID: postAlphaCID},
		{name: "pending post", state: func(s *moderation.CommunityLabelSubjectState) { s.AdmissionStatus = "pending" }, reviewedCID: postAlphaCID},
		{name: "pending_reacceptance post", state: func(s *moderation.CommunityLabelSubjectState) { s.AdmissionStatus = "pending_reacceptance" }, reviewedCID: postAlphaCID},
		{
			name: "unindexed post, even with an active mark", reviewedCID: postAlphaCID,
			state:   func(s *moderation.CommunityLabelSubjectState) { s.Indexed, s.ActiveMark = false, true },
			wantErr: moderation.ErrPostNotFound,
		},
		{
			name: "active mark wins over removal and a changed CID", reviewedCID: postAlphaEditedCID,
			state:              func(s *moderation.CommunityLabelSubjectState) { s.ActiveMark, s.RemovedByCommunity = true, true },
			wantAlreadyApplied: true,
		},
		{
			name: "post removed by the community", reviewedCID: postAlphaCID,
			state:   func(s *moderation.CommunityLabelSubjectState) { s.RemovedByCommunity = true },
			wantErr: moderation.ErrSubjectRemoved,
		},
		{
			name: "post admission removed", reviewedCID: postAlphaCID,
			state:   func(s *moderation.CommunityLabelSubjectState) { s.AdmissionStatus = "removed" },
			wantErr: moderation.ErrSubjectRemoved,
		},
		{
			name: "post removed by the instance wins over a changed CID", reviewedCID: postAlphaEditedCID,
			state:   func(s *moderation.CommunityLabelSubjectState) { s.RemovedByInstance = true },
			wantErr: moderation.ErrSubjectRemoved,
		},
		{
			name: "rejected post", reviewedCID: postAlphaCID,
			state:   func(s *moderation.CommunityLabelSubjectState) { s.AdmissionStatus = "rejected" },
			wantErr: moderation.ErrPostNotFound,
		},
		{
			name: "post with no admission row wins over a changed CID", reviewedCID: postAlphaEditedCID,
			state:   func(s *moderation.CommunityLabelSubjectState) { s.AdmissionStatus = "" },
			wantErr: moderation.ErrPostNotFound,
		},
		{name: "post reviewed at another CID", reviewedCID: postAlphaEditedCID, wantErr: moderation.ErrContentChanged},
		{name: "visible comment, no admission", comment: true, reviewedCID: commentAlphaCID},
		{
			name: "unindexed comment", comment: true, reviewedCID: commentAlphaCID,
			state:   func(s *moderation.CommunityLabelSubjectState) { s.Indexed = false },
			wantErr: moderation.ErrCommentNotFound,
		},
		{
			name: "comment removed by the instance", comment: true, reviewedCID: commentAlphaCID,
			state:   func(s *moderation.CommunityLabelSubjectState) { s.RemovedByInstance = true },
			wantErr: moderation.ErrSubjectRemoved,
		},
		{name: "comment reviewed at another CID", comment: true, reviewedCID: labelCommentEditedCID, wantErr: moderation.ErrContentChanged},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := markablePostState()
			if tc.comment {
				state = markableCommentState()
			}
			if tc.state != nil {
				tc.state(&state)
			}

			alreadyApplied, err := moderation.CheckCommunityLabel(state, tc.reviewedCID)

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantAlreadyApplied, alreadyApplied)
		})
	}
}

// B2: a retract is allowed whenever an active mark stands, whatever the
// subject's indexing, removal or admission; with no active mark it is already
// applied.
func TestCheckCommunityRetractLabel(t *testing.T) {
	cases := []struct {
		name               string
		state              moderation.CommunityLabelSubjectState
		wantAlreadyApplied bool
	}{
		{name: "marked post", state: func() moderation.CommunityLabelSubjectState {
			s := markablePostState()
			s.ActiveMark = true
			return s
		}()},
		{name: "marked post removed by the community", state: func() moderation.CommunityLabelSubjectState {
			s := markablePostState()
			s.ActiveMark, s.RemovedByCommunity, s.AdmissionStatus = true, true, "removed"
			return s
		}()},
		{name: "marked post deleted by its author", state: func() moderation.CommunityLabelSubjectState {
			s := markablePostState()
			s.ActiveMark, s.Indexed = true, false
			return s
		}()},
		{name: "marked comment removed by the instance", state: func() moderation.CommunityLabelSubjectState {
			s := markableCommentState()
			s.ActiveMark, s.RemovedByInstance = true, true
			return s
		}()},
		{name: "unmarked post", state: markablePostState(), wantAlreadyApplied: true},
		{name: "unmarked deleted comment", state: func() moderation.CommunityLabelSubjectState {
			s := markableCommentState()
			s.Indexed = false
			return s
		}(), wantAlreadyApplied: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			alreadyApplied, err := moderation.CheckCommunityRetractLabel(tc.state)

			require.NoError(t, err)
			assert.Equal(t, tc.wantAlreadyApplied, alreadyApplied)
		})
	}
}
