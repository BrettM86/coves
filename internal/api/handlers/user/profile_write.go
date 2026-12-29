package user

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"Coves/internal/atproto/pds"
	"Coves/internal/core/users"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
)

// detachedWriteTimeout bounds a local write that outlives the request.
const detachedWriteTimeout = 5 * time.Second

// detachedWriteContext returns a context for a local write a client disconnect
// must not cancel: it keeps ctx's values, drops its cancellation and deadline,
// and expires after detachedWriteTimeout.
func detachedWriteContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), detachedWriteTimeout)
}

// profileChanges are the fields a profile write sets on the standing
// social.coves.actor.profile record. nil leaves a field as it is.
type profileChanges struct {
	DisplayName *string
	Description *string
	Avatar      map[string]interface{}
	Banner      map[string]interface{}
}

// newPDSClient builds the PDS client for a request: the custom factory when one
// was provided (e.g. E2E tests with password auth), otherwise OAuth with DPoP.
func newPDSClient(ctx context.Context, factory PDSClientFactory, oauthClient *oauth.ClientApp, session *oauth.ClientSessionData) (pds.CommitClient, error) {
	if factory != nil {
		return factory(ctx, session)
	}
	if oauthClient == nil {
		return nil, fmt.Errorf("OAuth client not configured")
	}
	return pds.NewFromOAuthSession(ctx, oauthClient, session)
}

// standingProfileRecord interprets the result of reading the user's profile
// record: a missing record is (nil, nil), any other failure is returned.
func standingProfileRecord(existing *pds.RecordResponse, err error) (*pds.RecordResponse, error) {
	if errors.Is(err, pds.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return existing, nil
}

// mergeProfileRecord builds the record to write from the standing record and
// the requested changes. Every key of the standing record the changes do not
// touch is kept, and the returned swap CID guards the write so concurrent
// editors cannot silently overwrite each other. A changed description drops
// descriptionFacets, whose byte offsets no longer apply.
func mergeProfileRecord(existing *pds.RecordResponse, changes profileChanges) (map[string]interface{}, string) {
	profile := map[string]interface{}{
		"$type": CovesProfileCollection,
	}
	swapRecord := ""
	if existing != nil {
		for key, value := range existing.Value {
			profile[key] = value
		}
		profile["$type"] = CovesProfileCollection
		swapRecord = existing.CID
	}

	if changes.DisplayName != nil {
		profile["displayName"] = *changes.DisplayName
	}
	if changes.Description != nil {
		existingDescription, hadDescription := profile["description"].(string)
		if !hadDescription || existingDescription != *changes.Description {
			delete(profile, "descriptionFacets")
		}
		profile["description"] = *changes.Description
	}
	if changes.Avatar != nil {
		profile["avatar"] = changes.Avatar
	}
	if changes.Banner != nil {
		profile["banner"] = changes.Banner
	}
	return profile, swapRecord
}

// ProfileWriteOwner binds the account and application snapshot before the
// external write. Only this indexer is installed by the server.
type ProfileWriteOwner interface {
	ProfileIndexer
	PrepareProfile(context.Context, string, users.ProfileCommit) (context.Context, users.ProfileProgress, error)
	IndexProfileWrite(context.Context, string, string, string, string, map[string]any, users.UpdateProfileInput) error
}

// Only the remote save decides the response. A missing precondition leaves
// indexing to Jetstream; never recapture it after the PDS responds.
func commitProfileRecord(
	ctx context.Context,
	w http.ResponseWriter,
	pdsClient pds.CommitClient,
	indexer ProfileIndexer,
	revGate ProfileRevGate,
	userDID, hostURL string,
	profile map[string]interface{},
	swapRecord string,
) (*pds.RecordCommit, bool) {
	owner, guarded := indexer.(ProfileWriteOwner)
	prepared := ctx
	if guarded {
		lookup, cancel := context.WithTimeout(ctx, detachedWriteTimeout)
		var prepareErr error
		prepared, _, prepareErr = owner.PrepareProfile(lookup, userDID, users.ProfileCommit{})
		cancel()
		if prepareErr != nil {
			slog.Warn("profile preflight failed; leaving indexing to Jetstream")
			indexer = nil
		}
	}
	commit, err := pdsClient.PutRecordWithCommit(ctx, CovesProfileCollection, "self", profile, swapRecord)
	if err != nil {
		if !errors.Is(err, pds.ErrNoCommit) || commit == nil || commit.URI == "" || commit.CID == "" {
			slog.Error("failed to put profile record to PDS",
				slog.String("did", userDID),
				slog.String("pds_url", hostURL),
				slog.String("error", err.Error()),
			)
			putProfileMapper.Write(w, err)
			return nil, false
		}
	}

	if indexer == nil {
		return commit, true
	}
	indexCtx, cancel := detachedWriteContext(prepared)
	defer cancel()
	input := profileIndexInput(profile)
	if guarded {
		if commit.URI != "at://"+userDID+"/"+CovesProfileCollection+"/self" {
			return commit, true
		}
		err = owner.IndexProfileWrite(indexCtx, userDID, hostURL, commit.CommitRev, commit.CID, profile, input)
	} else {
		// Standalone indexers have no shared account or profile store.
		_, err = indexer.UpdateProfile(indexCtx, userDID, input)
		if err == nil && revGate != nil && commit.CommitRev != "" {
			err = revGate.Advance(indexCtx, commit.URI, commit.CommitRev)
		}
	}
	if err != nil && !errors.Is(err, users.ErrProfileAlreadyApplied) {
		slog.Warn("profile write-through failed; leaving indexing to Jetstream")
	}
	return commit, true
}
