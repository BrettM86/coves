package main

import (
	"context"
	"testing"
	"time"

	"Coves/internal/config"
	"Coves/internal/core/moderation"
	"Coves/internal/core/notifications"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	suppressionWiringInstanceDID = "did:web:suppression-wiring.test"
	suppressionWiringSubjectURI  = "at://did:plc:suppressionauthor/social.coves.community.comment/3ksuppressed"
	suppressionWiringCID         = "bafyreisuppressionwiringsubject"
)

// suppressionWiringTransaction is an automatic label's transaction over one
// indexed comment with no prior labels. retracted holds the (authority, URI,
// CID) triples an instance admin retracted the nsfw label at. Methods an
// automatic label never calls are left to the embedded nil interface.
type suppressionWiringTransaction struct {
	moderation.Transaction
	retracted map[[3]string]bool
	// marked holds the subject URIs already marked nsfw (self-labelled or in
	// an nsfw community).
	marked   map[string]bool
	inserted []moderation.Action
}

func (*suppressionWiringTransaction) LockActor(context.Context, string) error { return nil }
func (*suppressionWiringTransaction) LiveIdempotencyRecord(context.Context, string, string, string, time.Time) (*moderation.IdempotencyRecord, error) {
	return nil, nil
}

func (*suppressionWiringTransaction) SaveIdempotencyRecord(context.Context, moderation.IdempotencyRecord) error {
	return nil
}

func (*suppressionWiringTransaction) LockSubject(context.Context, string) (int64, error) {
	return 0, nil
}

func (*suppressionWiringTransaction) ReadIndexedComment(context.Context, string) (*moderation.IndexedComment, error) {
	return &moderation.IndexedComment{URI: suppressionWiringSubjectURI, CID: suppressionWiringCID, OwnerDID: "did:plc:suppressionauthor"}, nil
}

func (*suppressionWiringTransaction) ActiveRemoval(context.Context, string, string) (*moderation.Action, error) {
	return nil, nil
}

func (transaction *suppressionWiringTransaction) ActiveLabels(context.Context, string, string) ([]moderation.Action, error) {
	return transaction.inserted, nil
}

func (*suppressionWiringTransaction) NotifyModerationOutcome(context.Context, notifications.ModerationChange) error {
	return nil
}

func (*suppressionWiringTransaction) WriteModerationNotification(context.Context, moderation.ModerationNotification) error {
	return nil
}

func (*suppressionWiringTransaction) AutomaticLabelActionExists(context.Context, int64, string) (bool, error) {
	return false, nil
}

func (transaction *suppressionWiringTransaction) InstanceLabelRetractedAt(_ context.Context, authorityDID, uri, cid string) (bool, error) {
	return transaction.retracted[[3]string{authorityDID, uri, cid}], nil
}

func (transaction *suppressionWiringTransaction) SubjectMarkedNSFW(_ context.Context, uri string) (bool, error) {
	return transaction.marked[uri], nil
}

func (transaction *suppressionWiringTransaction) InsertAction(_ context.Context, action moderation.Action) (*moderation.Action, error) {
	action.ID = "suppression-wiring-action"
	transaction.inserted = append(transaction.inserted, action)
	return &action, nil
}

func (*suppressionWiringTransaction) SetLabelDecision(context.Context, string, string, string, string, bool) error {
	return nil
}

func (*suppressionWiringTransaction) SetSubjectVersion(context.Context, string, int64) error {
	return nil
}

type suppressionWiringStore struct {
	moderation.Store
	transaction *suppressionWiringTransaction
}

func (store *suppressionWiringStore) InTransaction(ctx context.Context, fn func(context.Context, moderation.Transaction) error) error {
	return fn(ctx, store.transaction)
}

func (store *suppressionWiringStore) ReadSubject(_ context.Context, uri string) (*moderation.IndexedRecord, error) {
	return &moderation.IndexedRecord{URI: uri, CID: suppressionWiringCID}, nil
}

// TestBuildModerationSuppressesAutoLabelAtRetractedCID: the moderation
// service the application builds leaves a subject unlabelled when an instance
// admin retracted its nsfw label at the classified CID, and labels it when no
// retraction exists at that CID.
func TestBuildModerationSuppressesAutoLabelAtRetractedCID(t *testing.T) {
	for _, test := range []struct {
		name        string
		retracted   map[[3]string]bool
		wantOutcome string
		wantActions int
	}{
		{
			name:        "instance retraction at the classified CID",
			retracted:   map[[3]string]bool{{suppressionWiringInstanceDID, suppressionWiringSubjectURI, suppressionWiringCID}: true},
			wantOutcome: moderation.OutcomeUnchanged, wantActions: 0,
		},
		{
			name:        "no retraction at the classified CID",
			retracted:   map[[3]string]bool{{suppressionWiringInstanceDID, suppressionWiringSubjectURI, "bafyreisuppressionwiringearlier"}: true},
			wantOutcome: moderation.OutcomeApplied, wantActions: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := &config.Config{
				Instance:   config.InstanceConfig{DID: suppressionWiringInstanceDID},
				Moderation: config.ModerationConfig{IdempotencyRetention: time.Hour, MaxLiveIdempotencyKeys: 10},
			}
			store := &suppressionWiringStore{transaction: &suppressionWiringTransaction{retracted: test.retracted}}
			service, _, err := buildModeration(cfg, moderationDependencies{subjectReader: store, store: store})
			require.NoError(t, err)

			result, err := service.AutoLabelContent(t.Context(), moderation.AutoLabelRequest{
				Subject:  moderation.StrongRef{URI: suppressionWiringSubjectURI, CID: suppressionWiringCID},
				ResultID: 41, ModelID: "@cf/cloudflare/clef", PolicyVersion: "v3",
			})
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.Equal(t, test.wantOutcome, result.Outcome)
			assert.Len(t, store.transaction.inserted, test.wantActions, "label actions written")
		})
	}
}

// TestBuildModerationSkipsAutoLabelForAlreadyMarkedSubject: the moderation
// service the application builds leaves a subject already marked nsfw
// unlabelled, and labels one that is not.
func TestBuildModerationSkipsAutoLabelForAlreadyMarkedSubject(t *testing.T) {
	for _, test := range []struct {
		name        string
		marked      map[string]bool
		wantOutcome string
		wantActions int
	}{
		{
			name:        "subject already marked nsfw",
			marked:      map[string]bool{suppressionWiringSubjectURI: true},
			wantOutcome: moderation.OutcomeUnchanged, wantActions: 0,
		},
		{
			name:        "subject not marked",
			marked:      map[string]bool{"at://did:plc:suppressionauthor/social.coves.community.comment/3kother": true},
			wantOutcome: moderation.OutcomeApplied, wantActions: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := &config.Config{
				Instance:   config.InstanceConfig{DID: suppressionWiringInstanceDID},
				Moderation: config.ModerationConfig{IdempotencyRetention: time.Hour, MaxLiveIdempotencyKeys: 10},
			}
			store := &suppressionWiringStore{transaction: &suppressionWiringTransaction{marked: test.marked}}
			service, _, err := buildModeration(cfg, moderationDependencies{subjectReader: store, store: store})
			require.NoError(t, err)

			result, err := service.AutoLabelContent(t.Context(), moderation.AutoLabelRequest{
				Subject:  moderation.StrongRef{URI: suppressionWiringSubjectURI, CID: suppressionWiringCID},
				ResultID: 42, ModelID: "@cf/cloudflare/clef", PolicyVersion: "v3",
			})
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.Equal(t, test.wantOutcome, result.Outcome)
			assert.Len(t, store.transaction.inserted, test.wantActions, "label actions written")
		})
	}
}
