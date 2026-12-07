package adminreports

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"Coves/internal/core/communities"
)

const (
	communityAppellantDID  = "did:plc:communityappellant"
	communityAppealPostURI = "at://did:plc:communityappellant/social.coves.community.post/3kappealpost"
	communityAppealCID     = "bafyreigh2akiscaildcqabsyg3dfr6chu3fgpregiymsck7e7aqa4s52zy"
	communityModeratorDID  = "did:plc:communitymoderator"
)

// communityAppealRepositoryFake stores the appeals it is given and numbers
// them from 77. With refuseCalls set, any call fails the test.
type communityAppealRepositoryFake struct {
	t           *testing.T
	refuseCalls bool
	created     []Report
}

func (f *communityAppealRepositoryFake) CreateCommunityAppeal(_ context.Context, report *Report) error {
	if f.refuseCalls {
		f.t.Errorf("the community appeal repository was called for %s", report.TargetURI)
		return errors.New("unexpected community appeal repository call")
	}
	report.ID = int64(77 + len(f.created))
	f.created = append(f.created, *report)
	return nil
}

// unreadableAppealSubject fails the test when it is asked for a subject.
type unreadableAppealSubject struct{ t *testing.T }

func (r unreadableAppealSubject) AppealSubject(_ context.Context, uri string) (*AppealSubject, error) {
	r.t.Errorf("the appeal subject reader was called for %s", uri)
	return nil, errors.New("unexpected appeal subject read")
}

func validCommunityAppeal() AppealRequest {
	return AppealRequest{
		ReporterDID: communityAppellantDID,
		SubjectURI:  communityAppealPostURI,
		SubjectCID:  communityAppealCID,
		Reason:      "the post is not adult content",
	}
}

// B1: a malformed community appeal is refused as ErrInvalidAppeal before the
// subject is read or anything is stored.
func TestSubmitCommunityAppealRefusesInvalidInputBeforeAnyRead(t *testing.T) {
	// One grapheme cluster of 25 bytes: 801 of them are 20,025 bytes but only
	// 801 graphemes.
	const family = "\U0001F468\u200d\U0001F469\u200d\U0001F467\u200d\U0001F466"
	tests := []struct {
		name   string
		mutate func(*AppealRequest)
	}{
		{name: "reason over 2000 graphemes", mutate: func(r *AppealRequest) { r.Reason = strings.Repeat("a", 2001) }},
		{name: "reason over 20000 bytes", mutate: func(r *AppealRequest) { r.Reason = strings.Repeat(family, 801) }},
		{name: "subject without a cid", mutate: func(r *AppealRequest) { r.SubjectCID = "" }},
		{name: "subject not an AT-URI", mutate: func(r *AppealRequest) { r.SubjectURI = "https://example.com/post/3kappealpost" }},
		{name: "subject not a post or comment", mutate: func(r *AppealRequest) {
			r.SubjectURI = "at://did:plc:communityappellant/social.coves.community.profile/self"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &communityAppealRepositoryFake{t: t, refuseCalls: true}
			svc := NewService(&mockRepository{},
				WithAppealSubjectReader(unreadableAppealSubject{t: t}),
				WithCommunityAppealRepository(repo))
			req := validCommunityAppeal()
			tt.mutate(&req)

			report, err := svc.SubmitCommunityAppeal(context.Background(), req)

			if !errors.Is(err, ErrInvalidAppeal) {
				t.Fatalf("expected ErrInvalidAppeal, got report %+v, error %v", report, err)
			}
			if report != nil {
				t.Errorf("a refused appeal returns no report, got %+v", report)
			}
		})
	}
}

// B1: an accepted community appeal is stored and raises no operator alert,
// although the service has an alert channel configured (PRD § 4.7: no
// Telegram alert for a community appeal).
func TestSubmitCommunityAppealRaisesNoAlert(t *testing.T) {
	notifier := &mockNotifier{}
	repo := &communityAppealRepositoryFake{t: t}
	svc := NewService(&mockRepository{},
		WithNotifier(notifier),
		WithAppealSubjectReader(unreadableAppealSubject{t: t}),
		WithCommunityAppealRepository(repo))

	report, err := svc.SubmitCommunityAppeal(context.Background(), validCommunityAppeal())
	if err != nil {
		t.Fatalf("expected the appeal to be accepted, got %v", err)
	}
	if report == nil {
		t.Fatal("expected the stored appeal, got nil")
	}
	if report.ID != 77 {
		t.Errorf("expected the stored appeal's ID 77, got %d", report.ID)
	}
	if report.ReporterDID != communityAppellantDID || report.TargetURI != communityAppealPostURI {
		t.Errorf("expected the appeal by %s on %s, got by %s on %s",
			communityAppellantDID, communityAppealPostURI, report.ReporterDID, report.TargetURI)
	}
	if report.SubjectCID == nil || *report.SubjectCID != communityAppealCID {
		t.Errorf("expected the appealed CID %s, got %v", communityAppealCID, report.SubjectCID)
	}
	if report.Reason != ReasonAppeal || report.Status != StatusOpen {
		t.Errorf("expected an open appeal, got reason %q status %q", report.Reason, report.Status)
	}
	if report.Explanation != "the post is not adult content" {
		t.Errorf("expected the appellant's reason, got %q", report.Explanation)
	}
	if len(repo.created) != 1 {
		t.Errorf("expected one stored appeal, got %d", len(repo.created))
	}
	if alerts := notifier.alerts(); len(alerts) != 0 {
		t.Errorf("a community appeal raises no operator alert, got %d", len(alerts))
	}
}

// denialRepositoryFake fails the test on any call.
type denialRepositoryFake struct{ t *testing.T }

func (f denialRepositoryFake) GetCommunityAppeal(_ context.Context, id int64) (*Report, error) {
	f.t.Errorf("the community appeal %d was read", id)
	return nil, errors.New("unexpected community appeal read")
}

func (f denialRepositoryFake) DenyOpenCommunityAppeal(_ context.Context, id int64, _, _ string, _ time.Time) (bool, error) {
	f.t.Errorf("the community appeal %d was denied", id)
	return false, errors.New("unexpected community appeal denial")
}

// refusingAuthorizer fails the test when community authority is asked.
type refusingAuthorizer struct{ t *testing.T }

func (a refusingAuthorizer) Authorize(_ context.Context, communityDID, callerDID, _ string) (communities.RoleAuthorization, error) {
	a.t.Errorf("authority of %s in %s was asked", callerDID, communityDID)
	return communities.RoleAuthorization{}, errors.New("unexpected authorization")
}

// B1: a malformed community denial is refused as ErrInvalidAppeal before the
// appeal is read or authority is asked.
func TestDenyCommunityAppealRefusesInvalidInputBeforeAnyRead(t *testing.T) {
	tests := []struct {
		name     string
		appealID string
		key      string
	}{
		{name: "empty appealId", appealID: "", key: "deny-key-1"},
		{name: "non-numeric appealId", appealID: "forty-one", key: "deny-key-1"},
		{name: "missing idempotencyKey", appealID: "41", key: ""},
		{name: "idempotencyKey over 128 bytes", appealID: "41", key: strings.Repeat("k", 129)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := NewCommunityAppealDenialService(denialRepositoryFake{t: t}, refusingAuthorizer{t: t})

			report, err := svc.DenyAppeal(context.Background(), DenyCommunityAppealRequest{
				AppealID: tt.appealID, CallerDID: communityModeratorDID, IdempotencyKey: tt.key,
			})

			if !errors.Is(err, ErrInvalidAppeal) {
				t.Fatalf("expected ErrInvalidAppeal, got report %+v, error %v", report, err)
			}
		})
	}
}
