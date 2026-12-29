//go:build integration

package jetstream

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"Coves/internal/atproto/identity"
	"Coves/internal/core/users"
	"Coves/internal/db/postgres"
	"Coves/tests/testkit"

	cbor "github.com/ipfs/go-ipld-cbor"
	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const orderedURI = "at://" + debouncedUserDID + "/social.coves.actor.profile/self"

type profileLookup struct {
	independentDocument
	reads           atomic.Int32
	skipBeforePause int32
	pause           func(context.Context)
}

func (r *profileLookup) ResolveDeclaredIdentity(ctx context.Context, did string) (*identity.DeclaredIdentity, error) {
	if r.reads.Add(1) == 1+r.skipBeforePause && r.pause != nil {
		r.pause(ctx)
	}
	return r.independentDocument.ResolveDeclaredIdentity(ctx, did)
}

type orderedProfiles struct {
	db   *sql.DB
	repo users.UserRepository
	ctx  context.Context
}

func orderedStore(t *testing.T) orderedProfiles {
	db := testkit.DB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	return orderedProfiles{db, postgres.NewUserRepository(db), ctx}
}

func (s orderedProfiles) feed(fresh *profileLookup, opts ...users.UserServiceOption) *UserEventConsumer {
	if fresh == nil {
		fresh = &profileLookup{independentDocument: freshBridgeAnswers()}
	}
	service := users.NewUserService(s.repo, fresh, "", nil, "", append(opts, users.WithUncachedIdentityResolver(fresh))...)
	return NewUserEventConsumer(service, fresh, WithUserRevGate(NewRevGate(s.db)), WithUserUncachedIdentityResolver(fresh), WithUserBridgeTrust(NewBridgeTrust([]string{trustedBridgePDS})))
}

func (s orderedProfiles) seed(t *testing.T, source users.IndexSource) {
	t.Helper()
	_, err := s.repo.Create(s.ctx, &users.User{DID: debouncedUserDID, Handle: bridgedHandle, PDSURL: trustedBridgePDS, IndexSource: source})
	require.NoError(t, err)
}

func (s orderedProfiles) row(t *testing.T) *users.User {
	t.Helper()
	u, err := s.repo.GetByDID(s.ctx, debouncedUserDID)
	require.NoError(t, err)
	return u
}

func (s orderedProfiles) bound(t *testing.T, want string) {
	t.Helper()
	var rev string
	require.NoError(t, s.db.QueryRowContext(s.ctx, `SELECT COALESCE((SELECT rev FROM jetstream_record_revs WHERE record_uri=$1),'')`, orderedURI).Scan(&rev))
	assert.Equal(t, want, rev, "canonical profile progress")
}

func (s orderedProfiles) empty(t *testing.T) {
	t.Helper()
	row := s.row(t)
	assert.Equal(t, [8]string{}, [8]string{row.DisplayName, row.Description, row.AvatarCID, row.BannerCID, row.Origin, row.OriginUsername, row.OriginURL, row.OriginSoftware})
	for _, ref := range readProfileBlobRows(t, s.db, orderedURI) {
		assert.False(t, ref.active)
	}
}

// Compute a real DAG-CBOR CID for the text-only records also served by getRecord.
func orderedEvent(t *testing.T, rev, name string) *JetstreamEvent {
	t.Helper()
	event := originProfileEvent("update")
	event.Commit.Rev = rev
	event.TimeUS = time.Now().Add(time.Minute).UnixMicro()
	if name == "" {
		event.Commit.Operation = "delete"
		event.Commit.Record = nil
		return event
	}
	event.Commit.Record["$type"] = CovesProfileCollection
	event.Commit.Record["displayName"] = name
	if name == "B" {
		event.Commit.Record["origin"] = "example.org"
		event.Commit.Record["originUrl"] = "https://example.org/u/Alice_B"
	}
	setProfileCID(t, event)
	return event
}

func setProfileCID(t *testing.T, event *JetstreamEvent) {
	t.Helper()
	node, err := cbor.WrapObject(event.Commit.Record, multihash.SHA2_256, -1)
	require.NoError(t, err)
	event.Commit.CID = node.Cid().String()
}

func TestOrderedProfileOriginBotDisplayFlag(t *testing.T) {
	for _, clearing := range []string{"omission", "delete"} {
		t.Run(clearing, func(t *testing.T) {
			s := orderedStore(t)
			s.seed(t, users.IndexSourceAccount)
			revisions := increasingTIDs(t, 2)
			bot := orderedEvent(t, revisions[0], "Bridge bot")
			bot.Commit.Record["originBot"] = true
			setProfileCID(t, bot)
			require.NoError(t, s.feed(nil).HandleEvent(s.ctx, bot))

			assertDisplayFlag := func(want bool) {
				t.Helper()
				assert.Equal(t, want, s.row(t).Aggregator, "GetByDID bot display flag")
				batch, err := s.repo.GetByDIDs(s.ctx, []string{debouncedUserDID})
				require.NoError(t, err)
				require.Contains(t, batch, debouncedUserDID)
				assert.Equal(t, want, batch[debouncedUserDID].Aggregator, "batch bot display flag")
				var registered bool
				require.NoError(t, s.db.QueryRowContext(s.ctx,
					`SELECT EXISTS(SELECT 1 FROM aggregators WHERE did=$1)`, debouncedUserDID).Scan(&registered))
				assert.False(t, registered, "an origin bot is not a registered aggregator service")
			}
			assertDisplayFlag(true)

			name := "Person again"
			if clearing == "delete" {
				name = ""
			}
			require.NoError(t, s.feed(nil).HandleEvent(s.ctx, orderedEvent(t, revisions[1], name)))
			assertDisplayFlag(false)
		})
	}
}

func TestOrderedProfileUntrustedOriginBotCannotSetDisplayFlag(t *testing.T) {
	s := orderedStore(t)
	s.seed(t, users.IndexSourceAccount)
	fresh := freshBridgeAnswers()
	fresh.document.PDSURL = untrustedPDS
	fresh.identities[debouncedUserDID].PDSURL = untrustedPDS
	event := orderedEvent(t, testkit.TID(), "Untrusted bot claim")
	event.Commit.Record["originBot"] = true
	setProfileCID(t, event)
	require.NoError(t, s.feed(&profileLookup{independentDocument: fresh}).HandleEvent(s.ctx, event))
	row := s.row(t)
	assert.Equal(t, "Untrusted bot claim", row.DisplayName, "ordinary profile fields still update")
	assert.False(t, row.Aggregator, "an untrusted PDS cannot assert the bot display flag")
	batch, err := s.repo.GetByDIDs(s.ctx, []string{debouncedUserDID})
	require.NoError(t, err)
	require.Contains(t, batch, debouncedUserDID)
	assert.False(t, batch[debouncedUserDID].Aggregator)
	var registered bool
	require.NoError(t, s.db.QueryRowContext(s.ctx,
		`SELECT EXISTS(SELECT 1 FROM aggregators WHERE did=$1)`, debouncedUserDID).Scan(&registered))
	assert.False(t, registered)
}

func currentProfile(event *JetstreamEvent, pause func(context.Context)) *http.Client {
	return currentProfileAt(trustedBridgePDS, event, pause)
}

func currentProfileAt(endpoint string, event *JetstreamEvent, pause func(context.Context)) *http.Client {
	return &http.Client{Transport: didVerificationTransport(func(req *http.Request) (*http.Response, error) {
		q := req.URL.Query()
		if req.URL.Scheme+"://"+req.URL.Host != endpoint || req.URL.Path != "/xrpc/com.atproto.repo.getRecord" || q.Get("repo") != debouncedUserDID || q.Get("collection") != CovesProfileCollection || q.Get("rkey") != "self" || q.Has("cid") {
			return nil, fmt.Errorf("not a current profile request: %s", req.URL.Path)
		}
		if pause != nil {
			pause(req.Context())
		}
		if event == nil {
			return didVerificationResponse(400, `{"error":"RecordNotFound"}`), nil
		}
		body, err := json.Marshal(map[string]any{"uri": orderedURI, "cid": event.Commit.CID, "value": event.Commit.Record})
		return didVerificationResponse(200, string(body)), err
	})}
}

func TestOrderedProfileUnknownDelete(t *testing.T) {
	s := orderedStore(t)
	rev := increasingTIDs(t, 3)
	fresh := &profileLookup{independentDocument: freshBridgeAnswers()}
	for _, invalid := range []string{"other", "Self", "did", "revision", "collection", "operation"} {
		event := orderedEvent(t, rev[2], "")
		switch invalid {
		case "did":
			event.Did = "did:plc:bad/path"
		case "revision":
			event.Commit.Rev = "zzzzzzzzzzzzz"
		case "collection":
			event.Commit.Collection = "app.bsky.actor.profile"
		case "operation":
			event.Commit.Operation = "replace"
		default:
			event.Commit.RKey = invalid
		}
		_ = s.feed(fresh).HandleEvent(s.ctx, event)
	}
	var invalidRows int
	require.NoError(t, s.db.QueryRowContext(s.ctx, `SELECT count(*) FROM jetstream_record_revs WHERE record_uri LIKE 'at://'||$1||'/%' OR record_uri LIKE 'at://did:plc:bad/path/%'`, debouncedUserDID).Scan(&invalidRows))
	require.Zero(t, invalidRows)
	noFetch := &http.Client{Transport: didVerificationTransport(func(*http.Request) (*http.Response, error) {
		t.Error("unknown delete requested profile confirmation")
		return didVerificationResponse(http.StatusServiceUnavailable, ""), nil
	})}
	for range 2 {
		event := orderedEvent(t, rev[1], "")
		require.NoError(t, s.feed(fresh, users.WithProfileBackfill(noFetch)).HandleEvent(s.ctx, event))
	}
	var gates, accounts, identities, claims int
	require.NoError(t, s.db.QueryRowContext(s.ctx, `SELECT (SELECT count(*) FROM jetstream_record_revs WHERE record_uri LIKE 'at://'||$1||'/%'),(SELECT count(*) FROM users WHERE did=$1),(SELECT count(*) FROM account_identities WHERE did=$1),(SELECT count(*) FROM account_discoveries WHERE did=$1)`, debouncedUserDID).Scan(&gates, &accounts, &identities, &claims))
	assert.Equal(t, 1, gates)
	assert.Zero(t, accounts+identities+claims)
	assert.Empty(t, readProfileBlobRows(t, s.db, orderedURI))
	s.bound(t, rev[1])
	stale := orderedEvent(t, rev[0], "A")
	stale.Commit.Operation = "create"
	require.NoError(t, s.feed(fresh).HandleEvent(s.ctx, stale))
	require.Zero(t, fresh.reads.Load(), "no discovery for unknown delete or defeated create")
	require.Zero(t, fresh.calls)
	// A lease released before HandleEvent returns is still discovery.
	var claimed bool
	require.NoError(t, s.db.QueryRowContext(s.ctx, `SELECT is_called FROM account_discoveries_claim_seq`).Scan(&claimed))
	require.False(t, claimed)
	require.NoError(t, s.feed(nil).userService.IndexHydratedAuthor(s.ctx, debouncedUserDID, bridgedHandle, trustedBridgePDS))
	require.Equal(t, users.IndexSourceAuthorHydration, s.row(t).IndexSource)
	for _, op := range []string{"create", "update"} {
		stale.Commit.Operation = op
		require.NoError(t, s.feed(fresh).HandleEvent(s.ctx, stale))
	}
	_, err := users.InitializeProfile(s.ctx, currentProfile(stale, nil), s.repo, debouncedUserDID, trustedBridgePDS, false)
	require.NoError(t, err)
	require.NoError(t, s.feed(fresh).HandleEvent(s.ctx, orderedEvent(t, "", "A")))
	assert.Zero(t, fresh.reads.Load())
	assert.Equal(t, users.IndexSourceAuthorHydration, s.row(t).IndexSource)
	s.empty(t)
	s.bound(t, rev[1])
	replacement := orderedEvent(t, rev[2], "B")
	require.NoError(t, s.feed(nil).HandleEvent(s.ctx, replacement))
	row := s.row(t)
	assert.Equal(t, users.IndexSourceAccount, row.IndexSource)
	assert.Equal(t, "B", row.DisplayName)
	assert.Equal(t, "example.org", row.Origin)
	s.bound(t, rev[2])
}

func TestOrderedProfileKnownDelete(t *testing.T) {
	s := orderedStore(t)
	rev := increasingTIDs(t, 2)
	seed, err := s.repo.CreateAccountWithTerms(s.ctx, &users.User{DID: debouncedUserDID, Handle: bridgedHandle, PDSURL: trustedBridgePDS}, "v1", time.Now().UTC().Truncate(time.Second), false)
	require.NoError(t, err)
	event := orderedEvent(t, rev[0], "A")
	event.Commit.Record["description"] = "prior"
	event.Commit.Record["avatar"] = profileBlob(profileAvatarA)
	event.Commit.Record["banner"] = profileBlob(profileBannerB)
	require.NoError(t, s.feed(nil).HandleEvent(s.ctx, event))
	require.Len(t, readProfileBlobRows(t, s.db, orderedURI), 2)
	require.Equal(t, "lemmy.world", s.row(t).Origin)
	require.NoError(t, s.feed(nil).HandleEvent(s.ctx, orderedEvent(t, rev[1], "")))
	s.empty(t)
	for _, copyEvent := range []*JetstreamEvent{event, orderedEvent(t, "", "A")} {
		require.NoError(t, s.feed(nil).HandleEvent(s.ctx, copyEvent))
		s.empty(t)
	}
	row := s.row(t)
	assert.Equal(t, "v1", row.TermsVersion)
	require.NotNil(t, row.TermsAcceptedAt)
	assert.True(t, seed.TermsAcceptedAt.Equal(*row.TermsAcceptedAt))
	assert.Equal(t, bridgedHandle, row.Handle)
	assert.Equal(t, trustedBridgePDS, row.PDSURL)
	s.bound(t, rev[1])
}

func TestOrderedProfileRollback(t *testing.T) {
	for _, source := range []users.IndexSource{"unknown", users.IndexSourceAuthorHydration} {
		t.Run(string(source), func(t *testing.T) {
			s := orderedStore(t)
			if source != "unknown" {
				s.seed(t, source)
			}
			event := orderedEvent(t, testkit.TID(), "A")
			event.Commit.Record["avatar"] = profileBlob(profileAvatarA)
			_, err := s.db.ExecContext(s.ctx, `CREATE FUNCTION abort_profile() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'profile claim rejected'; END $$;
    CREATE CONSTRAINT TRIGGER abort_profile AFTER INSERT OR UPDATE ON jetstream_record_revs DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION abort_profile()`)
			require.NoError(t, err)
			require.ErrorContains(t, s.feed(nil).HandleEvent(s.ctx, event), "profile claim rejected")
			s.bound(t, "")
			assert.Empty(t, readProfileBlobRows(t, s.db, orderedURI))
			if source == "unknown" {
				_, err = s.repo.GetByDID(s.ctx, debouncedUserDID)
				assert.ErrorIs(t, err, users.ErrUserNotFound)
			} else {
				assert.Equal(t, source, s.row(t).IndexSource)
				s.empty(t)
			}
			_, err = s.db.ExecContext(s.ctx, `DROP TRIGGER abort_profile ON jetstream_record_revs`)
			require.NoError(t, err)
			require.NoError(t, s.feed(nil).HandleEvent(s.ctx, event))
			s.bound(t, event.Commit.Rev)
			row := s.row(t)
			assert.Equal(t, users.IndexSourceAccount, row.IndexSource)
			assert.Equal(t, "A", row.DisplayName)
			assert.Equal(t, profileAvatarA, row.AvatarCID)
			refs := readProfileBlobRows(t, s.db, orderedURI)
			require.Len(t, refs, 1)
			assert.True(t, refs[0].active)
		})
	}
}

// Pause only the remote answer. The other consumer uses its own service and
// PostgreSQL transactions. A timeout is a failure, never a scheduling signal.
func pausedProfile(t *testing.T, run func(func(context.Context)) error) func() error {
	t.Helper()
	started, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	t.Cleanup(resume)
	done := make(chan error, 1)
	pause := sync.OnceFunc(func() { close(started) })
	go func() {
		done <- run(func(ctx context.Context) {
			pause()
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("delivery ended before evidence: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("lookup never reached barrier")
	}
	return func() error { resume(); return <-done }
}
