//go:build integration

package oauth

import (
	"encoding/json"
	"net/http"
	"testing"

	"Coves/internal/core/saves"
	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// The dump drill proves exclusion. Replay the surviving ordinary session
// into two empty databases against the same provider, without revoking tokens.
func TestSavesRestoreConsentAndImport(t *testing.T) {
	ctx := t.Context()
	f := newSavesFixture(t)
	installSavesCycleProvider(t, f)
	before := newSavesCycleInstance(t, f, testkit.DB(t))
	phone := before.session(t, savesOwnerDID, "phone")
	phone.Cookie = false
	before.grant(t, phone)
	work := discoveryDue(t, before)
	require.Len(t, work, 1)
	oldWork := work[0]
	require.NoError(t, before.Handler.RecordSavesSpace(ctx, oldWork, discoverySpaceURI))
	pending := before.beginLogin(t, true)
	snapshot, err := before.Ordinary.GetSession(ctx, phone.DID, phone.SessionID)
	require.NoError(t, err)
	require.NoError(t, withdrawalConfirm(t.Context(), before))

	versions := []string{savesVersion}
	for _, archive := range []string{"restore-one", "restore-two"} {
		t.Run(archive, func(t *testing.T) {
			db := testkit.DB(t)
			_, err := db.ExecContext(ctx, `INSERT INTO saves_stream_checkpoints VALUES ($1,$2,0)`, savesOrigin, archive)
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, `UPDATE saves_archive_admissions SET backfill_verified=true WHERE archive_id=$1`, archive)
			require.NoError(t, err)
			in := newSavesCycleInstance(t, f, db)
			require.NoError(t, in.Ordinary.SaveSession(ctx, *snapshot))
			in.Handler = NewOAuthHandler(in.Client, NewMobileAwareStoreWrapper(in.Ordinary), WithSavesAuthorization(SavesAuthorizationConfig{
				Scopes: []string{"atproto", savesScope}, ConsentVersion: "disclosure-" + archive, Store: in.Private,
			}))
			h := in.Handler
			require.NoError(t, h.RevalidateSavesGrants(ctx))
			tokens := f.TokenRequests()
			stale := f.Callback(h, pending.state, nil, pending.cookies)
			require.NotContains(t, stale.Body.String(), "code=")
			require.Equal(t, tokens, f.TokenRequests())
			require.ErrorIs(t, h.CheckSavesPermission(ctx, phone.DID, phone.SessionID), ErrSavesNotAuthorized)
			require.Empty(t, discoveryDue(t, in))
			require.Empty(t, discoveryCatalogue(t, in))

			response := f.serve(h, (*OAuthHandler).HandleAuthorizationDisclosure, http.MethodGet, "/oauth/authorize?purpose=saves", phone, nil)
			require.Equal(t, http.StatusOK, response.Code)
			var disclosure savesDisclosure
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &disclosure))
			require.NotContains(t, versions, disclosure.ConsentVersion)
			// Only fresh approval at sign-in may start the new import. It
			// must not promote the restored ordinary-only session by DID.
			f.mu.Lock()
			f.TokenScope = loginBase + " " + savesNormalizedScope
			f.mu.Unlock()
			fresh := in.finishWeb(t, in.beginLogin(t, false))
			require.NoError(t, h.CheckSavesPermission(ctx, fresh.DID, fresh.SessionID))
			require.ErrorIs(t, h.CheckSavesPermission(ctx, phone.DID, phone.SessionID), ErrSavesNotAuthorized)
			_, err = in.Ordinary.GetSession(ctx, phone.DID, phone.SessionID)
			require.NoError(t, err)
			require.ErrorIs(t, h.RecordSavesSpace(ctx, oldWork, discoverySpaceURI), ErrSavesNotAuthorized)
			due := discoveryDue(t, in)
			require.Len(t, due, 1)
			require.NotEqual(t, oldWork.Incarnation, due[0].Incarnation)
			require.NoError(t, h.RecordSavesSpace(ctx, due[0], discoverySpaceURI))
			change := saves.Change{Cursor: 1, Space: discoverySpaceURI, Writer: savesOwnerDID, Operation: "spaceDeleted"}
			_, err = h.ApplySavesChange(ctx, "prior", due[0], change)
			require.ErrorIs(t, err, ErrSavesNotAuthorized)
			require.NoError(t, h.ScheduleSavesRecovery(ctx))
			jobs, err := h.PendingSavesRecovery(ctx)
			require.NoError(t, err)
			require.Len(t, jobs, 1)
			require.Equal(t, archive, jobs[0].Archive)
			require.Equal(t, due[0].Incarnation, jobs[0].Work.Incarnation)
			require.Zero(t, jobs[0].Through)
			_, err = h.ApplySavesChange(ctx, archive, due[0], change)
			require.NoError(t, err, "the same event from the current archive is valid")
			require.Empty(t, discoveryCatalogue(t, in))
			versions = append(versions, disclosure.ConsentVersion)
		})
	}
}
