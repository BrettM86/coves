package jetstream

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/url"
	"strings"
	"time"

	"Coves/internal/core/bridgedvotes"
	"Coves/internal/core/moderation"
)

// maxBridgedCount aliases the shared ceiling both ingestion channels enforce on a
// bridge-asserted count; see bridgedvotes.MaxBridgedCount for the rationale and
// the tidepool constant it chases.
const maxBridgedCount = bridgedvotes.MaxBridgedCount

// BridgeTrust is the provenance gate for bridge-asserted vote aggregates
// (bridgedStats). bridgedStats let a record declare origin-platform vote counts that
// the consumers fold into the displayed counts, denormalized score, and hot-rank.
// Because posts live in community repos and comments live in user repos, ANY native
// repo could otherwise self-assert bridgedStats{upvotes: 10^9} and inflate its own
// ranking at zero cost. BridgeTrust default-denies that: bridgedStats are honoured
// only when the record's author (TrustsActor) has a stored PDS URL that is a
// configured trusted bridge PDS host and a stored verified handle under that host's
// registrable domain. TrustsCommunity applies the same rule to a community.
//
// Why PDS-host allowlist (and not a DID allowlist or live resolution):
//   - Coves already resolves and persists each author's handle and PDS host at index
//     time (users.handle and users.pds_url for a post author or commenter), derived
//     from identity resolution. The gate reuses those stored values, so it needs
//     NO new live PLC/identity lookups on the hot Jetstream path.
//   - A host allowlist is O(number of bridge instances) config, not O(number of
//     bridged actors) — the bridge mints a new DID per federated community/user, so a
//     DID allowlist would be unmaintainable. Trusting the bridge's PDS host(s) trusts
//     exactly the infrastructure the operator controls.
//   - The set is operator config (TRUSTED_BRIDGE_PDS_HOSTS), a comma-separated env
//     var like the MODERATION_ADMINS allowlist.
//
// Trade-off / trust assumption (documented deliberately): a trusted PDS host alone
// is not enough to trust an actor, because users.pds_url and a DID document's
// service endpoint are self-asserted: any repo can name the bridge's PDS. Actor
// trust (TrustsActor, TrustsCommunity) therefore also requires the actor's verified
// handle to sit under the bridge PDS's registrable domain, which only the bridge
// operator can grant. An #identity refresh writes the verified PDS URL to
// users.pds_url whenever it differs from the stored one, so it follows a repo
// that moves. An empty allowlist (no bridge configured) means bridgedStats are
// universally ignored, which is the safe default.
type BridgeTrust struct {
	// hosts holds normalized (scheme+host, lowercased) trusted PDS host keys.
	hosts map[string]struct{}
}

// NewBridgeTrust builds a provenance gate from a list of trusted bridge PDS host URLs
// (typically parsed from the TRUSTED_BRIDGE_PDS_HOSTS env var). Blank/garbage entries
// are dropped. A gate with no usable hosts trusts nothing (default-deny).
func NewBridgeTrust(pdsHosts []string) *BridgeTrust {
	m := make(map[string]struct{}, len(pdsHosts))
	for _, h := range pdsHosts {
		if n := normalizePDSHost(h); n != "" {
			m[n] = struct{}{}
		}
	}
	return &BridgeTrust{hosts: m}
}

// HasBridgeHostname warns about a host-wide PDS ban even before the first
// bridged user is indexed. It must never be used to authorize bridge claims.
func (b *BridgeTrust) HasBridgeHostname(hostname string) bool {
	if b == nil {
		return false
	}
	for endpoint := range b.hosts {
		if moderation.ServerPDSHostname(endpoint) == hostname {
			return true
		}
	}
	return false
}

// TrustsPDS reports whether pdsURL is a configured trusted bridge PDS host.
// Default-deny: a nil gate, an empty allowlist, or an empty/unparseable pdsURL all
// return false so bridgedStats are ignored unless provenance is affirmatively proven.
func (b *BridgeTrust) TrustsPDS(pdsURL string) bool {
	if b == nil || len(b.hosts) == 0 {
		return false
	}
	n := normalizePDSHost(pdsURL)
	if n == "" {
		return false
	}
	_, ok := b.hosts[n]
	return ok
}

// TrustsCommunity reports whether a community with this verified handle and
// PDS is a trusted bridge's community: the PDS is a trusted bridge host and the
// handle is under that PDS's registrable domain.
// A nil gate trusts nothing.
//
// Where the handle comes from: communities.handle is written only after a
// bidirectional check (identity.VerifiedHandle over indigo's LookupDID). The
// caching resolver may serve a verified identity for up to 24 hours, so the
// stored handle is a snapshot, refreshed on #identity events, and it is
// trusted as is at ban time. CreateCommunity writes a handle the instance
// provisioned itself without that check; that is safe only because the
// instance's own PDS must never be listed in TRUSTED_BRIDGE_PDS_HOSTS.
func (b *BridgeTrust) TrustsCommunity(handle, pdsURL string) bool {
	return b.TrustsActor(handle, pdsURL)
}

// TrustsActor reports whether an actor (user or community) with this handle and
// PDS is a trusted bridge's actor: the PDS is a trusted bridge host and the
// handle is under that PDS's registrable domain. A trusted PDS URL with an
// off-domain handle is not trusted, because the PDS URL is self-asserted. The
// caller supplies a handle that was verified bidirectionally, either fresh or
// as stored by the indexer. A nil gate trusts nothing.
func (b *BridgeTrust) TrustsActor(handle, pdsURL string) bool {
	return b.TrustsPDS(pdsURL) && handleUnderPDSRegistrableDomain(handle, pdsURL)
}

// A preflight failure must not abort indexing. Before granting a benefit,
// repeat the check inside the write transaction under the author's subject
// lock. A subsequent move then has to wait until the record commits.
func (b *BridgeTrust) pairedActor(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, did string,
) bool {
	if b == nil {
		return false
	}
	var handle, endpoint string
	err := q.QueryRowContext(ctx, `SELECT handle,pds_url FROM account_identities WHERE did=$1 AND paired`, did).Scan(&handle, &endpoint)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("bridge provenance lookup failed: %v", err)
		}
		return false
	}
	return b.TrustsActor(handle, endpoint)
}

// normalizePDSHost delegates to bridgedvotes.NormalizeHost, the shared trust and
// polling comparison rule. It lowercases scheme+host, removes matching default
// HTTP(S) ports and tolerantly normalizes schemeless stored values.
func normalizePDSHost(raw string) string {
	return bridgedvotes.NormalizeHost(raw)
}

// validatedBridgedStats applies input hygiene to a bridgedStats aggregate and parses
// its asOf timestamp. It returns ok=false — meaning the caller must ignore the WHOLE
// aggregate — when either count is negative, either count exceeds maxBridgedCount, or
// asOf is unparseable. Treating asOf as part of the atomic trio (fix for the create
// path) ensures counts are never applied with a NULL/unknown asOf, which would defeat
// the regression guard. This hygiene runs regardless of provenance; the trust gate is
// a separate, prior check the caller performs first.
func validatedBridgedStats(stats *BridgedStatsFromJetstream, uri string) (up, down int, asOf time.Time, ok bool) {
	if stats.Upvotes < 0 || stats.Downvotes < 0 {
		log.Printf("Warning: ignoring bridgedStats with negative counts for %s (up=%d down=%d)",
			uri, stats.Upvotes, stats.Downvotes)
		return 0, 0, time.Time{}, false
	}
	if stats.Upvotes > maxBridgedCount || stats.Downvotes > maxBridgedCount {
		log.Printf("Warning: ignoring bridgedStats exceeding cap %d for %s (up=%d down=%d)",
			maxBridgedCount, uri, stats.Upvotes, stats.Downvotes)
		return 0, 0, time.Time{}, false
	}
	t, err := parseBridgedAsOf(stats.AsOf, uri)
	if err != nil {
		// parseBridgedAsOf already logs the parse failure.
		return 0, 0, time.Time{}, false
	}
	return stats.Upvotes, stats.Downvotes, t, true
}

// ServerBanDomains projects the configured trust roots into the instance's
// database so read-time filters can recheck origin after identity moves.
func (b *BridgeTrust) ServerBanDomains() map[string]string {
	domains := make(map[string]string, len(b.hosts))
	for endpoint := range b.hosts {
		parsed, err := url.Parse(endpoint)
		if err != nil || parsed.Hostname() == "" {
			continue
		}
		host := parsed.Hostname()
		domain := host
		if strings.Contains(host, ".") {
			domain = extractDomainFromHandle(host)
		}
		if domain != "" {
			domains[endpoint] = domain
		}
	}
	return domains
}
