package saves

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

const provisionComment = "at://did:web:comments.example/social.coves.community.comment/reply"

func provisionFixture(t *testing.T) (Provisioner, *pageSource) {
	t.Helper()
	source := &pageSource{current: pageGrant(), progress: Progress{Authorized: true}}
	discovery := &Discovery{Catalogue: source, Lookup: func(context.Context, GrantWork) (string, error) {
		t.Fatal("unexpected Space lookup")
		return "", nil
	}}
	return Provisioner{Access: source, Discovery: func(session string) *Discovery {
		require.Equal(t, "web", session)
		return discovery
	}, Visible: func(context.Context, string, string) (bool, error) { return true, nil }, Create: func(context.Context, GrantWork, string) error {
		t.Fatal("unexpected Space creation")
		return nil
	}}, source
}

func TestProvisionCaller(t *testing.T) {
	for _, tc := range []struct {
		name, session string
		setup         func(*pageSource)
		want          error
	}{
		{"another session has consent", "plain", nil, errDeniedPage},
		{"switched account", "web", func(s *pageSource) { s.current.OwnerDID = "did:web:other.example" }, errDeniedPage},
		{"withdrawn", "web", func(s *pageSource) { s.loggedOut = true }, errDeniedPage},
		{"restart awaiting validation", "web", func(s *pageSource) { s.grantErr = ErrScopeRetry }, ErrScopeRetry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, s := provisionFixture(t)
			if tc.setup != nil {
				tc.setup(s)
			}
			got, err := p.Prepare(t.Context(), pageGrant().OwnerDID, tc.session, pageSubject)
			require.ErrorIs(t, err, tc.want)
			require.Zero(t, got)
		})
	}
}

func TestProvisionGrantChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*pageSource)
		found  string
	}{
		{"origin", func(s *pageSource) { s.current.Origin = "https://other.example" }, ""},
		{"generation", func(s *pageSource) { s.current.Generation++ }, ""},
		{"incarnation", func(s *pageSource) { s.current.Incarnation = "new" }, ""},
		{"renewed consent", func(s *pageSource) { s.current.GrantSessionID = "replacement" }, ""},
		{"session ended with another grant active", func(s *pageSource) { s.loggedOut = true }, pageSpace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, s := provisionFixture(t)
			p.Discovery("web").Lookup = func(context.Context, GrantWork) (string, error) { tc.change(s); return tc.found, nil }
			got, err := p.Prepare(t.Context(), pageGrant().OwnerDID, "web", pageSubject)
			require.Error(t, err)
			require.Zero(t, got)
		})
	}
}

func TestProvisionLateGrantChanges(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace bool
		want    error
	}{
		{"session ended during reopen", false, errDeniedPage},
		{"grant replaced during denied create", true, ErrScopeRetry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, s := provisionFixture(t)
			created := false
			p.Discovery("web").Lookup = func(context.Context, GrantWork) (string, error) {
				if !created {
					return "", nil
				}
				require.False(t, tc.replace)
				s.loggedOut = true
				return pageSpace, nil
			}
			p.Create = func(context.Context, GrantWork, string) error {
				created = true
				if tc.replace {
					s.current.GrantSessionID = "replacement"
					return errDeniedPage
				}
				return nil
			}
			got, err := p.Prepare(t.Context(), pageGrant().OwnerDID, "web", pageSubject)
			require.True(t, created)
			require.ErrorIs(t, err, tc.want)
			require.Zero(t, got)
		})
	}
}

func TestProvisionStopsBeforeReopen(t *testing.T) {
	for _, tc := range []struct {
		name      string
		createErr error
		change    func(*pageSource)
		want      error
	}{
		{"dispatch unavailable or rate limited", ErrScopeRetry, nil, ErrScopeRetry},
		{"logout during acknowledged create", nil, func(s *pageSource) { s.loggedOut = true }, errDeniedPage},
		{"logout during uncertain create", ErrOutcomeUnknown, func(s *pageSource) { s.loggedOut = true }, errDeniedPage},
		{"replacement during uncertain create", ErrOutcomeUnknown, func(s *pageSource) { s.current.Generation++ }, ErrGrantReplaced},
		{"replacement during grant read", ErrOutcomeUnknown, func(s *pageSource) { s.grantErr = ErrGrantReplaced }, ErrGrantReplaced},
		{"store outage during grant read", ErrOutcomeUnknown, func(s *pageSource) { s.grantErr = errors.Join(ErrScopeRetry, context.DeadlineExceeded) }, ErrOutcomeUnknown},
		{"unavailable grant after uncertain create", ErrOutcomeUnknown, func(s *pageSource) { s.grantErr = ErrScopeRetry }, ErrOutcomeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, s := provisionFixture(t)
			lookups := 0
			p.Discovery("web").Lookup = func(context.Context, GrantWork) (string, error) {
				lookups++
				if lookups == 1 {
					return "", nil
				}
				return pageSpace, nil
			}
			p.Create = func(context.Context, GrantWork, string) error {
				if tc.change != nil {
					tc.change(s)
				}
				return tc.createErr
			}
			got, err := p.Prepare(t.Context(), pageGrant().OwnerDID, "web", pageSubject)
			require.ErrorIs(t, err, tc.want)
			require.Zero(t, got)
			require.Empty(t, s.recorded)
			require.Equal(t, 1, lookups, "must not reopen")
		})
	}
}

func TestProvisionEligibility(t *testing.T) {
	for _, tc := range []struct {
		name, subject string
		visible       bool
		failure, want error
	}{
		{"missing key", "at://did:web:posts.example/social.coves.community.postv2", true, nil, ErrInvalidSubject},
		{"fragment", pageSubject + "#part", true, nil, ErrInvalidSubject},
		{"handle", "at://posts.example/social.coves.community.postv2/one", true, nil, ErrInvalidSubject},
		{"legacy", "at://did:web:posts.example/social.coves.community.post/one", true, nil, ErrInvalidSubject},
		{"private post", pageSubject, false, nil, ErrInvalidSubject},
		{"hidden ancestor", provisionComment, false, nil, ErrInvalidSubject},
		{"visibility unavailable", provisionComment, false, errors.New("lookup unavailable"), ErrScopeRetry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := provisionFixture(t)
			p.Visible = func(_ context.Context, subject, viewer string) (bool, error) {
				require.Equal(t, tc.subject, subject)
				require.Equal(t, "did:web:owner.example", viewer)
				return tc.visible, tc.failure
			}
			got, err := p.Prepare(t.Context(), pageGrant().OwnerDID, "web", tc.subject)
			require.ErrorIs(t, err, tc.want)
			require.Zero(t, got)
		})
	}
}

func TestProvisionDestination(t *testing.T) {
	const wrong = "at:space/did:web:other.example/social.coves.feed.saves/self"
	for _, tc := range []struct {
		name, subject, initial, reopened      string
		lookupErr, createErr, reopenErr, want error
		create                                bool
	}{
		{name: "reuse", subject: pageSubject, initial: pageSpace},
		{name: "first or competing create", subject: provisionComment, create: true, reopened: pageSpace},
		{name: "lost response", subject: pageSubject, create: true, createErr: ErrOutcomeUnknown, reopened: pageSpace},
		{name: "lost response and failed reopen", subject: pageSubject, create: true, createErr: ErrOutcomeUnknown, reopenErr: ErrScopeRetry, want: ErrOutcomeUnknown},
		{name: "unsupported", subject: pageSubject, lookupErr: ErrSpacesUnsupported, want: ErrSpacesUnsupported},
		{name: "failed discovery", subject: pageSubject, lookupErr: ErrScopeRetry, want: ErrScopeRetry},
		{name: "wrong winner", subject: pageSubject, create: true, reopened: wrong, want: ErrScopeRetry},
		{name: "denied create", subject: pageSubject, create: true, createErr: errDeniedPage, want: errDeniedPage},
		{name: "still absent after lost response", subject: pageSubject, create: true, createErr: ErrOutcomeUnknown, want: ErrOutcomeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, s := provisionFixture(t)
			w := pageGrant()
			visible, created := false, false
			p.Visible = func(_ context.Context, subject, viewer string) (bool, error) {
				visible = subject == tc.subject && viewer == "did:web:owner.example"
				return visible, nil
			}
			absent := false
			checks := 0
			p.Discovery("web").Lookup = func(ctx context.Context, work GrantWork) (string, error) {
				require.Equal(t, w, work)
				_, bounded := ctx.Deadline()
				require.True(t, bounded)
				if created {
					require.False(t, errors.Is(tc.createErr, errDeniedPage))
					checks++
					require.LessOrEqual(t, checks, 10, "unbounded verification")
					return tc.reopened, tc.reopenErr
				}
				absent = tc.initial == "" && tc.lookupErr == nil
				return tc.initial, tc.lookupErr
			}
			p.Create = func(_ context.Context, work GrantWork, session string) error {
				require.Equal(t, "web", session)
				require.True(t, visible && absent && !created, "only one create after eligibility and absence")
				require.Equal(t, w, work)
				created = true
				return tc.createErr
			}
			got, err := p.Prepare(t.Context(), w.OwnerDID, "web", tc.subject)
			require.Equal(t, tc.create, created)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
				require.Zero(t, got)
				require.Empty(t, s.recorded)
				if tc.createErr == ErrOutcomeUnknown {
					require.Positive(t, checks)
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, w, got)
			require.True(t, visible)
			require.Equal(t, pageSpace, s.recorded)
			if created {
				require.Positive(t, checks)
			}
		})
	}
}
