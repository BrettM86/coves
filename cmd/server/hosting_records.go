package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"Coves/internal/config"
	"Coves/internal/core/communities"
)

// communityHostingRecordSyncTimeout bounds the startup hosting-record sweep:
// the server login, the hosted-community listing, and one read (plus at most
// one write) per hosted community. It is sized for thousands of communities at
// tens of milliseconds per PDS round trip; the sweep runs off the boot path,
// so a generous budget costs nothing but a goroutine.
const communityHostingRecordSyncTimeout = 15 * time.Minute

// hostedCommunityLister lists the DIDs of every community this server hosts.
type hostedCommunityLister interface {
	HostedCommunityDIDs(ctx context.Context) ([]string, error)
	// UnhostedCommunityDIDs lists the DIDs of hosted communities whose hosting
	// record was deleted; the sweep writes no record for them.
	UnhostedCommunityDIDs(ctx context.Context) ([]string, error)
	// IsCommunityUnhosted reports whether one community's hosting record was
	// deleted. The sweep asks it again just before creating a missing record,
	// since the consumer can unhost a community after the list was read.
	IsCommunityUnhosted(ctx context.Context, communityDID string) (bool, error)
}

// syncCommunityHostingRecords writes a social.coves.community.hosting record
// into the server's own PDS account repo for every hosted community,
// creating missing records and repairing ones whose community differs from
// their key. It skips unhosted communities, whose host deleted their hosting
// record, and never deletes a record.
//
// It never stops the boot. A missing credential, a failed login, a failed
// listing or a failed record read or write logs an ERROR and returns; the
// sweep runs again on the next restart. The password and session tokens are
// never logged.
func syncCommunityHostingRecords(ctx context.Context, pdsCfg config.PDSConfig, login instanceRecordLogin, hosted hostedCommunityLister, now time.Time) {
	if !pdsCfg.HasServerCredentials() {
		slog.Error("SERVER_HANDLE / SERVER_REPO_PASSWORD not set; "+
			"community hosting records are not published to the server's PDS account",
			"pds_url", pdsCfg.URL,
			"server_handle", pdsCfg.ServerHandle,
		)
		return
	}

	client, err := login(ctx, pdsCfg.URL, pdsCfg.ServerHandle, pdsCfg.ServerRepoPassword)
	if err != nil {
		slog.Error("server PDS account login failed; community hosting records not synced until next restart",
			"pds_url", pdsCfg.URL,
			"server_handle", pdsCfg.ServerHandle,
			"error", err,
		)
		return
	}

	communityDIDs, err := hosted.HostedCommunityDIDs(ctx)
	if err != nil {
		slog.Error("listing hosted communities failed; community hosting records not synced until next restart",
			"server_handle", pdsCfg.ServerHandle,
			"error", err,
		)
		return
	}

	unhostedDIDs, err := hosted.UnhostedCommunityDIDs(ctx)
	if err != nil {
		slog.Error("listing unhosted communities failed; community hosting records not synced until next restart",
			"server_handle", pdsCfg.ServerHandle,
			"error", err,
		)
		return
	}
	communityDIDs = withoutDIDs(communityDIDs, unhostedDIDs)

	if err := communities.EnsureHostingRecords(ctx, client, communityDIDs, hosted.IsCommunityUnhosted, now); err != nil {
		slog.Error("community hosting record sync failed for some communities; retried on next restart",
			"pds_url", pdsCfg.URL,
			"server_handle", pdsCfg.ServerHandle,
			"error", err,
		)
		return
	}

	slog.Info("community hosting records synced to the server PDS account",
		"server_handle", pdsCfg.ServerHandle,
		"count", len(communityDIDs),
	)
}

// withoutDIDs returns dids minus every DID in excluded, keeping order.
func withoutDIDs(dids, excluded []string) []string {
	if len(excluded) == 0 {
		return dids
	}
	skip := make(map[string]struct{}, len(excluded))
	for _, did := range excluded {
		skip[did] = struct{}{}
	}
	kept := make([]string, 0, len(dids))
	for _, did := range dids {
		if _, found := skip[did]; !found {
			kept = append(kept, did)
		}
	}
	return kept
}

// startCommunityHostingRecordSync runs sync in its own goroutine, off the
// boot path, under a context bounded by communityHostingRecordSyncTimeout.
// The returned channel closes when sync returns.
func startCommunityHostingRecordSync(ctx context.Context, sync func(context.Context)) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		syncCtx, cancel := context.WithTimeout(ctx, communityHostingRecordSyncTimeout)
		defer cancel()
		sync(syncCtx)
	}()
	return done
}

// startCommunityHostingRecordJob runs the startup hosting-record sweep as a
// background job: on backgroundCtx, so stopping background work ends it, and
// registered with wg, so shutdown's drain waits for it before the database
// closes.
func startCommunityHostingRecordJob(backgroundCtx context.Context, wg *sync.WaitGroup, sweep func(context.Context)) {
	done := startCommunityHostingRecordSync(backgroundCtx, sweep)
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-done
	}()
}
