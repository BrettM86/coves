//go:build e2e

// Federation-path contracts: the same collections the direct-PDS ingestion
// contracts prove, proven again against a PDS THE APPVIEW DOES NOT FRONT.
//
// docs/TEST_ARCHITECTURE.md §3.4a is explicit that a direct-PDS write is
// "honest direct-PDS-path testing, not federation (the record still lives on
// the one PDS the stack fronts)". This file is the federation half §3.4a asks for
// instead. Every record below is written into a repo hosted on pds2
// (docker-compose.ci.yml), a host the AppView has no session on and no
// credentials for. pds2's public hostname is pds2.test, so its DID documents
// name https://pds2.test. The only AppView setting that grants pds2 trust is
// TRUSTED_BRIDGE_PDS_HOSTS=https://pds2.test; HANDLE_WELL_KNOWN_HOSTS routes
// .pds2.test handle checks to it. The AppView reaches https://pds2.test over TLS
// because it trusts the CI CA (SSL_CERT_DIR), and that CA trust is not scoped
// to any hostname. Everything the AppView learns
// about those repos it learns from the relay's firehose and from resolving
// their DIDs against the shared PLC.
//
// These contracts live ALONGSIDE the direct-PDS ones rather than replacing
// them, and they carry no ingestion markers of their own: the collections are
// the same, cmd/contract-manifest is already satisfied by
// author_post_contract_test.go, comment_contract_test.go and
// vote_contract_test.go, and a second marker for a collection would claim a
// second inventory entry that does not exist.
//
// # WHAT IS ACTUALLY FEDERATED IN EACH CASE
//
// Which repo a record lives in decides what "hosted remotely" can mean, and it
// is different for each of the three:
//
//	post     lives in the AUTHOR's repo, while its acceptance lives in the
//	         COMMUNITY's. This contract keeps the author local and puts the
//	         community acceptance on pds2.
//	comment  lives in the AUTHOR's repo → a federated comment needs a federated
//	         AUTHOR. The commenter's repo is on pds2; the post being replied to
//	         is local.
//	vote     lives in the VOTER's repo → same shape as comments.
//
// # pds2 IS A TRUSTED BRIDGE HOST
//
// The AppView trusts pds2 as a bridge PDS (TRUSTED_BRIDGE_PDS_HOSTS). Two
// things follow, each with its own contract below:
//
//   - a pds2 identity that writes social.coves.actor.profile becomes a user
//     (TestFederatedIdentityIsIndexed);
//   - a pds2 community is admitted without a hosting record
//     (TestTrustedHostCommunityIndexedWithoutHostingRecord).
//
// A pds2 identity that writes no profile is still not a user: comments and
// votes index without one (no foreign key on their author, migrations 014 and
// 016), and a comment by such an author is served with its handle rendered as
// the DID, which TestCommentFederationIngestion asserts.
//
// # THE FEDERATED COMMUNITY PROFILES' handle FIELD IS INERT
//
// The consumer always resolves a community's handle from its DID and stores
// only the verified result (identity.VerifiedHandle); the record's handle is
// at most a warning when it disagrees. Verification of a .pds2.test handle
// completes in this stack through HANDLE_WELL_KNOWN_HOSTS, so these
// communities are indexed under their verified handle and pds_url. The field
// stays in the fixture because production's service.go still writes it.
//
// (Separated from the package clause by a blank line on purpose: the package
// doc lives in contracts_test.go, and a second one here would compete with it.)

package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"Coves/tests/testkit"

	"github.com/stretchr/testify/require"
)

// federatedCommunity provisions a community whose REPO LIVES ON PDS2 and waits
// for the AppView to index it from the firehose.
//
// The local analogue is indexedCommunity (post_contract_test.go), and the
// difference is the whole point of this file: that one creates the repo on the
// PDS the AppView fronts, holds instance credentials on, and could read
// directly. This one creates it on a host the AppView cannot even authenticate
// to, so the community appearing on social.coves.community.get has exactly one
// possible explanation.
//
// Nothing tells the AppView the account exists — as in the local case, the
// community consumer indexes repos it has never seen. The community is hosted
// by THIS instance (hostedBy communityInstanceDID); only its repo is remote.
// What the file is about is that repo living on pds2, not a second hosting
// instance. The profile record is the pipeline proof.
//
// BridgeTrust admits a pds2 community with no hosting record (pds2 is in
// TRUSTED_BRIDGE_PDS_HOSTS). The server account still writes one first
// (writeHostingRecord), only to mirror the production instance-hosted shape and
// keep the post, comment and vote contracts independent of that exemption.
func federatedCommunity(t *testing.T, p *pipeline, remote *testkit.PDS, prefix, creatorDID string) provisionedCommunity {
	t.Helper()

	community := federatedCommunityRepo(t, remote, prefix)
	writeHostingRecord(t, p, community.DID)
	community.PutRecord(t, communityProfileCollection, "self",
		federatedCommunityProfile(remote, community, creatorDID,
			"remote "+community.Name, "a community whose repo lives on the PDS the AppView does not front"))

	p.Await(t, "the federated community to be indexed from the firehose", func() (bool, error) {
		_, err := p.Community(context.Background(), community.DID)
		return testkit.PendingIfNotFound(err)
	})
	return community
}

// federatedCommunityRepo registers a community account on pds2 with handle
// c-<name>.<pds2 handle domain> and writes nothing into it.
func federatedCommunityRepo(t *testing.T, remote *testkit.PDS, prefix string) provisionedCommunity {
	t.Helper()

	name := testkit.UniqueIDWithPrefix(t, prefix)
	handle := "c-" + name + "." + remote.Endpoint.HandleDomain
	if label := strings.SplitN(handle, ".", 2)[0]; len(label) > testkit.MaxIDLength {
		t.Fatalf("federated community handle label %q is %d characters, over the PDS' %d-character "+
			"cap: shorten the %q prefix", label, len(label), testkit.MaxIDLength, prefix)
	}

	account := remote.CreateAccount(t,
		testkit.WithHandle(handle),
		testkit.WithEmail(name+"@community.remote.test"))
	return provisionedCommunity{Account: account, Name: name}
}

// federatedCommunityProfile is communityProfile's remote twin: the same record
// shape, with the handle on pds2's handle domain. hostedBy is this instance
// (communityInstanceDID): the handle-domain half of verifyHostedByClaim does not
// run in CI (SKIP_DID_WEB_VERIFICATION=true, see community_contract_test.go).
// The AppView admits a pds2 community through BridgeTrust, with or without a
// hosting record: federatedCommunity writes one, and
// TestTrustedHostCommunityIndexedWithoutHostingRecord does not.
func federatedCommunityProfile(remote *testkit.PDS, c provisionedCommunity, creatorDID, displayName, description string) map[string]any {
	return map[string]any{
		"$type":       communityProfileCollection,
		"name":        c.Name,
		"handle":      "c-" + c.Name + "." + remote.Endpoint.HandleDomain,
		"displayName": displayName,
		"description": description,
		"visibility":  "public",
		"createdBy":   creatorDID,
		"hostedBy":    communityInstanceDID,
		"createdAt":   time.Now().UTC().Format(time.RFC3339),
		"federation":  map[string]any{"allowExternalDiscovery": true},
	}
}

// remoteActor registers an account on pds2 and returns a session on it.
//
// Deliberately NOT pipeline.IndexedAccount's remote equivalent, because there
// is no such thing: signup mints accounts on the PDS the AppView fronts, and
// nothing else puts a DID in the index. This actor stays unknown to the
// AppView until it writes a profile, and the comment and vote contracts below
// write none.
func remoteActor(t *testing.T, remote *testkit.PDS, prefix string) *testkit.Account {
	t.Helper()
	label := testkit.UniqueIDWithPrefix(t, prefix)
	return remote.CreateAccount(t,
		testkit.WithHandle(remote.Endpoint.Handle(label)),
		testkit.WithEmail(label+"@remote.test"))
}

// requireRemoteHost fails unless a DID's repo really is on pds2.
//
// The failure it guards against is the one that would make this whole file
// worthless: a "federation" contract that has quietly been writing to the local
// PDS all along would pass every assertion below while proving nothing. The
// check is against the PDS' own describeRepo, so it reflects where the repo
// IS rather than where the test believes it put it.
func requireRemoteHost(t *testing.T, remote *testkit.PDS, did string) {
	t.Helper()
	require.NotEqual(t, testkit.Endpoints().PDS.BaseURL, remote.URL(),
		"the federated PDS and the local PDS are the same host: this contract would prove nothing")

	ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
	defer cancel()
	var described struct {
		DID    string `json:"did"`
		Handle string `json:"handle"`
	}
	err := remote.Anon.Query(ctx, "com.atproto.repo.describeRepo",
		url.Values{"repo": {did}}, &described)
	require.NoErrorf(t, err, "the federated PDS at %s does not host repo %s", remote.URL(), did)
	require.Equal(t, did, described.DID)
}

// TestPostFederationIngestion is the post admission contract on the federation
// path: the author record is local and the accepting community repo is on pds2.
//
// The direct-PDS contract (TestAuthorPostIngestion) proves the consumer chain works
// for a repo on the PDS the AppView fronts. This proves the same chain when the
// AppView has no relationship with the host at all — the record reaches it
// through the relay, and the community it belongs to was itself discovered the
// same way moments earlier.
//
//	create → the post appears, carrying the record's own values, hydrated with
//	         a community whose handle is under the REMOTE instance's domain
//	update → the same URI serves the new values
//	delete → the post is gone, and STAYS gone (Holds, §3.4a)
//
// # ORDERING, RE-AUDITED FOR THE RELAY
//
// TestAuthorPostIngestion's retarget step is bounded by a later write INTO THE
// SAME REPO, because per-repo commit order is the only ordering the path guarantees.
// A relay does not weaken that — it merges two PDS streams into one sequence
// while preserving each repo's own order — so that contract's bound survives
// this topology unchanged. It is not repeated here: this contract asserts only
// positives and a delete, none of which need an ordering bound, and re-proving
// the ownership check against a remote repo would test the same branch twice.
//
// What the relay DOES remove is any hope of cross-repo ordering, which was
// already topology luck within one PDS and is now luck across two. Nothing in
// this file depends on it.
func TestPostFederationIngestion(t *testing.T) {
	p := newPipeline(t)
	remote := testkit.NewFederatedPDS(t)

	// The author is local while the community's attestation is federated, which
	// is the shape a remotely hosted community with local participants takes.
	author := p.IndexedAccount(t, "fpa")
	community := federatedCommunity(t, p, remote, "fp", author.DID)
	requireRemoteHost(t, remote, community.DID)

	rkey := testkit.TID()
	title := "federated " + testkit.UniqueID(t)
	uri := authorPostURI(author.DID, rkey)
	record := author.PutRecord(t, postV2Collection, rkey,
		postV2Record(community.DID, title, "accepted by a community on the other PDS"))
	awaitStatus(t, p, uri, community.DID, "pending",
		"the local author's post to reach the remote community's admission queue")
	acceptRkey := subjectRkey(uri)
	community.PutRecord(t, acceptanceCollection, acceptRkey, acceptanceRecord(uri, record.CID))
	awaitStatus(t, p, uri, community.DID, "accepted",
		"the remote community's acceptance to make the post visible")

	observe := func(description string, accept func(postView) bool) postView {
		t.Helper()
		var observed postView
		p.Await(t, description, func() (bool, error) {
			view, err := p.Post(context.Background(), uri)
			if err != nil {
				return false, err
			}
			if view.NotFound {
				return false, nil
			}
			observed = view
			return accept(view), nil
		})
		return observed
	}

	created := observe("the federated post to be served", func(view postView) bool {
		return view.Record["title"] == title
	})
	require.Equal(t, community.DID, created.Community.DID)
	require.Equal(t, author.DID, created.Author.DID)
	require.Truef(t, strings.HasSuffix(created.Community.Handle, "."+remote.Endpoint.HandleDomain),
		"the post was hydrated with community handle %q, which is not under the federated PDS' "+
			"domain %q — the record indexed, but against the wrong community",
		created.Community.Handle, remote.Endpoint.HandleDomain)

	edited := "edited " + testkit.UniqueID(t)
	editedRecord := author.PutRecord(t, postV2Collection, rkey,
		postV2Record(community.DID, edited, "edited locally and re-accepted remotely"))
	require.NotEqual(t, record.CID, editedRecord.CID,
		"the edit must change the CID for reacceptance to be meaningful")
	awaitStatus(t, p, uri, community.DID, "pending_reacceptance",
		"the edit to invalidate the remote community's old CID pin")
	hidden, err := p.Post(context.Background(), uri)
	require.NoError(t, err)
	require.True(t, hidden.NotFound,
		"edited content must stay hidden until the remote community accepts its new CID")
	community.PutRecord(t, acceptanceCollection, acceptRkey, acceptanceRecord(uri, editedRecord.CID))
	awaitStatus(t, p, uri, community.DID, "accepted",
		"the remote community to re-accept the edited CID")
	updated := observe("the federated post's edit to be served", func(view postView) bool {
		return view.Record["title"] == edited
	})
	require.Equal(t, uri, updated.URI)

	author.DeleteExistingRecord(t, postV2Collection, rkey)
	p.Await(t, "the federated post to disappear after deletion", func() (bool, error) {
		view, err := p.Post(context.Background(), uri)
		if err != nil {
			return false, err
		}
		return view.NotFound, nil
	})
	p.Holds(t, "the deleted federated post to STAY deleted", func() (bool, error) {
		view, err := p.Post(context.Background(), uri)
		if err != nil {
			return false, err
		}
		return view.NotFound, nil
	})
}

// TestCommentFederationIngestion is the comment ingestion contract on the
// federation path: the comment lives in a REMOTE author's own repo.
//
// This is the case a bridge produces constantly — a fediverse commenter whose
// repo the bridge hosts, replying to a post on this instance — and it works
// end to end today, with one visible degradation that this contract states
// rather than hides.
//
//	create → the remote comment is served as a node on the local post
//	author → its handle is served as the DID, because the commenter writes no
//	         profile and so is not a user (see the package doc)
//	update → a content edit reaches the same URI in place
//	delete → the comment becomes a placeholder, and STAYS one (Holds)
//
// The thread endpoint carries a per-route rate limit of 20/minute, so every
// wait here uses withReadCadence, exactly as the direct-PDS comment contract
// does.
func TestCommentFederationIngestion(t *testing.T) {
	p := newPipeline(t)
	remote := testkit.NewFederatedPDS(t)

	local := p.IndexedAccount(t, "fca")
	community := indexedCommunity(t, p, "fc", local.DID)
	post := indexedPost(t, p, community, local, "a local post for a remote commenter")

	commenter := remoteActor(t, remote, "fcr")
	requireRemoteHost(t, remote, commenter.DID)

	rkey := testkit.TID()
	content := "from the other PDS " + testkit.UniqueID(t)
	commenter.PutRecord(t, commentCollection, rkey, commentRecord(post, post, content))
	uri := commentURI(commenter.DID, rkey)

	observe := func(description string, accept func(threadNode) bool) threadNode {
		t.Helper()
		var observed threadNode
		p.Await(t, description, func() (bool, error) {
			thread, err := p.Thread(context.Background(), post.URI, nil)
			if err != nil {
				return false, err
			}
			node, found := thread.find(uri)
			if !found {
				return false, nil
			}
			observed = node
			return accept(node), nil
		}, withReadCadence())
		return observed
	}

	created := observe("the remote author's comment to be served on the local post",
		func(node threadNode) bool { return node.Comment.Record["content"] == content })
	require.Equal(t, commenter.DID, created.Comment.Author.DID)

	// THE DEGRADATION, asserted rather than tolerated silently. The comment
	// indexes because `comments` has no foreign key on its author. The
	// commenter writes no profile, so it has no users row to hydrate a handle
	// from, and the view falls back to the DID.
	require.Equalf(t, commenter.DID, created.Comment.Author.Handle,
		"the remote commenter's handle was served as %q rather than falling back to the DID. "+
			"The commenter wrote no profile, so it should have no users row",
		created.Comment.Author.Handle)

	edited := "edited from the other PDS " + testkit.UniqueID(t)
	commenter.PutRecord(t, commentCollection, rkey, commentRecord(post, post, edited))
	observe("the remote author's edit to reach the thread",
		func(node threadNode) bool { return node.Comment.Record["content"] == edited })

	commenter.DeleteExistingRecord(t, commentCollection, rkey)
	p.FreshReadQuota(t, "federated-comment-delete")
	deletedIsServed := func() (bool, error) {
		thread, err := p.Thread(context.Background(), post.URI, nil)
		if err != nil {
			return false, err
		}
		node, found := thread.find(uri)
		return found && node.Comment.IsDeleted, nil
	}
	p.Await(t, "the deleted remote comment to become a placeholder", deletedIsServed,
		withReadCadence())
	p.Holds(t, "the deleted remote comment to STAY a placeholder", deletedIsServed)
}

// TestVoteFederationIngestion is the vote ingestion contract on the federation
// path: the vote lives in a REMOTE voter's own repo.
//
//	create           → upvotes 1, score 1
//	new-rkey re-tap  → still exactly one vote's worth, and STAYS (Holds)
//	direction change → the up is withdrawn as the down lands (0/1/-1)
//	delete           → back to zero, and STAYS zero (Holds, §3.4a)
//
// # WHY THE RE-TAP AND THE DIRECTION CHANGE ARE HERE AND NOT LEFT TO THE LOCAL
// CONTRACT
//
// Both are the steps that depend on the consumer finding the voter's PREVIOUS
// vote, keyed on (voter_did, subject_uri), and cleaning it up. The voter's
// records now arrive from a different PDS than the subject's, through a relay
// that merges the two streams with no cross-repo ordering guarantee, so "the
// earlier vote is already indexed when the later one arrives" is a weaker
// assumption here than it is locally. Each step waits for the previous one to
// be observable before writing the next, which is what makes the arc
// deterministic rather than a race — and is legitimate per §3.4 rule 4.
//
// Measured on this topology, all four steps behave exactly as they do locally.
// The out-of-order case is NOT re-exercised here: it has its own contract in
// TestVoteBeforeSubjectIsCountedOnceSubjectIndexed, its cause is ordering
// rather than hosting, and the second PDS changes only how easily production
// reaches it.
func TestVoteFederationIngestion(t *testing.T) {
	p := newPipeline(t)
	remote := testkit.NewFederatedPDS(t)

	local := p.IndexedAccount(t, "fva")
	community := indexedCommunity(t, p, "fv", local.DID)
	post := indexedPost(t, p, community, local, "a local post for a remote voter")

	voter := remoteActor(t, remote, "fvr")
	requireRemoteHost(t, remote, voter.DID)

	first := testkit.TID()
	voter.PutRecord(t, voteCollection, first, voteRecord(post, "up"))
	awaitStats(t, p, post.URI, "the remote voter's upvote to be counted",
		func(s postStats) bool { return s == postStats{Upvotes: 1, Score: 1} })

	// The re-tap a real client produces: votes.voteService always writes a
	// fresh TID rather than reusing the rkey, so the consumer has to recognise
	// the voter's earlier vote on the same subject and retire it. Getting this
	// wrong across hosts would show up as a doubled count.
	second := testkit.TID()
	voter.PutRecord(t, voteCollection, second, voteRecord(post, "up"))
	holdStats(t, p, post.URI, "a remote re-tap under a new rkey to STAY one vote",
		postStats{Upvotes: 1, Score: 1})

	third := testkit.TID()
	voter.PutRecord(t, voteCollection, third, voteRecord(post, "down"))
	awaitStats(t, p, post.URI, "the remote voter's direction change to land",
		func(s postStats) bool { return s == postStats{Downvotes: 1, Score: -1} })

	voter.DeleteExistingRecord(t, voteCollection, third)
	awaitStats(t, p, post.URI, "the remote voter's withdrawal to zero the counts",
		func(s postStats) bool { return s == postStats{} })
	holdStats(t, p, post.URI, "the withdrawn remote vote to STAY withdrawn", postStats{})
}

// TestFederationRemoteBlobFetch is the remote-identity-resolution and
// remote-blob-fetching proof docs/TEST_ARCHITECTURE.md §3.4a asks for
// explicitly.
//
// # WHY A BLOB IS THE RIGHT OBSERVABLE FOR IDENTITY RESOLUTION
//
// The AppView resolves remote DIDs constantly, and almost none of it is visible
// from outside: a resolution feeds a database column a contract may not read.
// The image path is the exception. social.coves.community.get serves a
// HYDRATED image URL pointing back at the AppView's own proxy, and fetching it
// makes the AppView, at request time:
//
//  1. resolve the community's DID against the shared PLC,
//  2. read the service endpoint out of the DID document — which is pds2
//     (https://pds2.test),
//  3. fetch com.atproto.sync.getBlob from there, and
//  4. re-encode and serve the bytes.
//
// A 200 with image bytes is therefore a statement about all four. The proxy
// answers 502 when resolution fails or the blob cannot be fetched, so there is
// no path where this passes without the remote round trip having happened.
//
// The blob is uploaded ONLY to pds2 and the contract proves it: the same CID is
// requested from the local PDS and must NOT be there. Without that step a
// passing fetch would be consistent with the proxy having found the blob on the
// PDS it already knows about.
func TestFederationRemoteBlobFetch(t *testing.T) {
	p := newPipeline(t)
	remote := testkit.NewFederatedPDS(t)
	creator := p.IndexedAccount(t, "frb")

	community := federatedCommunityRepo(t, remote, "fb")
	name := community.Name
	requireRemoteHost(t, remote, community.DID)

	avatar := community.UploadBlob(t, testkit.TestPNG(64, 64), "image/png")
	requireBlobAbsentLocally(t, p, community.DID, avatar.CID())

	profile := federatedCommunityProfile(remote, community, creator.DID,
		"remote avatar "+name, "its avatar exists only on the other PDS")
	profile["avatar"] = blobRefValue(avatar)
	writeHostingRecord(t, p, community.DID)
	community.PutRecord(t, communityProfileCollection, "self", profile)

	var served communityView
	p.Await(t, "the federated community's avatar URL to be served", func() (bool, error) {
		view, err := p.Community(context.Background(), community.DID)
		if done, err := testkit.PendingIfNotFound(err); !done || err != nil {
			return done, err
		}
		served = view
		return view.Avatar != "", nil
	})
	require.Containsf(t, served.Avatar, avatar.CID(),
		"the served avatar URL %q does not name the CID uploaded to the remote PDS", served.Avatar)

	// The round trip itself. requireServesImage asserts the URL points at the
	// AppView, answers 200, carries an image content type and has a non-empty
	// body — the four things a 502 from a failed remote fetch would each break.
	requireServesImage(t, p, "federated community avatar", served.Avatar)
}

// requireBlobAbsentLocally proves a blob is not on the PDS the AppView fronts.
//
// This is what makes TestFederationRemoteBlobFetch's success attributable. The
// local PDS is asked for the same (did, cid) the proxy will later fetch, and
// must refuse it — it hosts neither the repo nor the blob. A 200 here would
// mean the blob had somehow been uploaded to both, and every conclusion the
// contract draws about remote fetching would be unfounded.
//
// IT MUST BE A REFUSAL, NOT MERELY A FAILURE. "Any error means absent" is the
// weak form of this check and it would accept the two answers that prove
// nothing: a 5xx (the PDS broke while looking, so nobody knows what it holds)
// and a transport error (nothing was asked at all — a wrong port, a stopped
// container). Only a definite negative answer from a PDS that understood the
// question — atProto spells "not here" as a 400 with RepoNotFound/BlobNotFound,
// and a 404 would do as well — supports the conclusion the contract draws.
func requireBlobAbsentLocally(t *testing.T, p *pipeline, did, cid string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
	defer cancel()

	err := p.PDS.Anon.Query(ctx, "com.atproto.sync.getBlob",
		url.Values{"did": {did}, "cid": {cid}}, nil)
	require.Errorf(t, err,
		"the LOCAL PDS at %s served blob %s for %s. It should host neither, and if it does, "+
			"the remote-fetch contract below proves nothing", p.PDS.URL(), cid, did)

	switch status := testkit.StatusOf(err); status {
	case http.StatusBadRequest, http.StatusNotFound:
		// The PDS looked and said no. That is the whole point of the helper.
	case 0:
		t.Fatalf("the LOCAL PDS at %s could not be reached at all while proving it does not "+
			"host blob %s for %s, so nothing was proven: %v", p.PDS.URL(), cid, did, err)
	default:
		t.Fatalf("the LOCAL PDS at %s answered HTTP %d when asked for blob %s for %s. That is a "+
			"fault, not a refusal — the PDS did not tell us whether it holds the blob, and the "+
			"remote-fetch contract needs it to have said no: %v",
			p.PDS.URL(), status, cid, did, err)
	}
}

// TestFederatedAccountDIDNamesPDS2Host asserts that a pds2 account's DID
// document, as the shared PLC serves it, names https://pds2.test as its
// #atproto_pds endpoint. That is the host the AppView resolves and the value
// TRUSTED_BRIDGE_PDS_HOSTS must match.
func TestFederatedAccountDIDNamesPDS2Host(t *testing.T) {
	remote := testkit.NewFederatedPDS(t)
	actor := remoteActor(t, remote, "fdd")
	requireRemoteHost(t, remote, actor.DID)

	ctx, cancel := context.WithTimeout(context.Background(), contractBudget)
	defer cancel()
	docURL := testkit.Endpoints().PLC.BaseURL + "/" + url.PathEscape(actor.DID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, docURL, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoErrorf(t, err, "GET %s", docURL)
	defer resp.Body.Close()
	require.Equalf(t, http.StatusOK, resp.StatusCode, "GET %s", docURL)

	var document struct {
		Service []struct {
			ID              string `json:"id"`
			Type            string `json:"type"`
			ServiceEndpoint string `json:"serviceEndpoint"`
		} `json:"service"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&document))

	for _, service := range document.Service {
		if !strings.HasSuffix(service.ID, "#atproto_pds") {
			continue
		}
		require.Equal(t, "AtprotoPersonalDataServer", service.Type)
		require.Equalf(t, "https://pds2.test", service.ServiceEndpoint,
			"the DID document of %s names %q as its PDS", actor.DID, service.ServiceEndpoint)
		return
	}
	t.Fatalf("the DID document of %s has no #atproto_pds service: %+v", actor.DID, document.Service)
}

// TestTrustedHostCommunityIndexedWithoutHostingRecord asserts that a community
// whose repo is on pds2 is indexed from its profile alone, with no hosting
// record, under its verified c-<name>.pds2.test handle.
//
// Admission without a hosting record is only possible because BridgeTrust
// trusts the resolved pds2 host (TRUSTED_BRIDGE_PDS_HOSTS). The control for the
// untrusted primary PDS is TestCommunityIndexedOnlyOnceItsHostVouches.
//
// This test asserts only the served handle; no served view exposes pds_url, and
// the e2e tier does not read AppView state from the database. The stored
// pds_url = https://pds2.test is proven indirectly here (pds2 is the only
// trusted host, and admission requires TrustsActor(handle, pdsURL)) and directly
// by task 02's bridgedStats contract on a pds2 community.
func TestTrustedHostCommunityIndexedWithoutHostingRecord(t *testing.T) {
	p := newPipeline(t)
	remote := testkit.NewFederatedPDS(t)
	creator := p.IndexedAccount(t, "fhc")

	community := federatedCommunityRepo(t, remote, "fh")
	requireRemoteHost(t, remote, community.DID)
	community.PutRecord(t, communityProfileCollection, "self",
		federatedCommunityProfile(remote, community, creator.DID,
			"trusted host "+community.Name, "no hosting record: its host is a trusted bridge"))

	var served communityView
	p.Await(t, "the pds2 community to be indexed without a hosting record", func() (bool, error) {
		view, err := p.Community(context.Background(), community.DID)
		if done, err := testkit.PendingIfNotFound(err); !done || err != nil {
			return done, err
		}
		served = view
		return true, nil
	})
	require.Equal(t, "c-"+community.Name+".pds2.test", served.Handle)
}

// TestFederatedIdentityIsIndexed asserts that a pds2 identity writing
// social.coves.actor.profile becomes a user served under its pds2.test handle.
// The user consumer indexes a profile from a DID it has not seen only when the
// identity's resolved PDS host is in TRUSTED_BRIDGE_PDS_HOSTS
// (user_consumer.go's handleProfileCommit).
//
// This test asserts only the served handle; no served view exposes pds_url, and
// the e2e tier does not read AppView state from the database. Admission proves
// the resolved PDS was pds2, the only trusted host, because TrustsActor checks
// the resolved PDS URL before IndexUser stores it. This T2 contract does not
// check the stored users.pds_url.
func TestFederatedIdentityIsIndexed(t *testing.T) {
	p := newPipeline(t)
	remote := testkit.NewFederatedPDS(t)

	actor := remoteActor(t, remote, "fid")
	requireRemoteHost(t, remote, actor.DID)
	label := strings.SplitN(actor.Handle, ".", 2)[0]

	actor.PutRecord(t, profileCollection, "self", map[string]any{
		"$type":       profileCollection,
		"displayName": "remote " + testkit.UniqueID(t),
		"description": "a profile written on the PDS the AppView does not front",
		"createdAt":   time.Now().UTC().Format(time.RFC3339),
	})

	var served ProfileView
	p.Await(t, "the pds2 identity to be indexed as a user", func() (bool, error) {
		view, err := p.Profile(context.Background(), actor.DID)
		if done, err := testkit.PendingIfNotFound(err); !done || err != nil {
			return done, err
		}
		served = view
		return true, nil
	})
	require.Equal(t, label+".pds2.test", served.Handle)
}
