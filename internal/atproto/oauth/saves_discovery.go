package oauth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"

	"Coves/internal/core/saves"
	"Coves/internal/db/postgres/savesindex"
)

// SavesGrantWork is background work for one enrollment on one origin, bound
// to the grant selected for it when it was scheduled.
type SavesGrantWork = saves.GrantWork

// SavesResourceRequest sends one request with a private grant's DPoP
// authorization.
type SavesResourceRequest func(*http.Request) (*http.Response, error)

// ErrSavesResourceDenied is a final resource denial after OAuth retries,
// not evidence that the owner withdrew the enrollment.
var ErrSavesResourceDenied = fmt.Errorf("%w: provider denied resource", ErrSavesNotAuthorized)

// ErrSavesPilotOff signals local exclusion, not withdrawal or a failed provider attempt.
var ErrSavesPilotOff = errors.Join(ErrSavesNotAuthorized, saves.ErrScopeRetry)

// SavesDiscoveryWake is nil when private access is disabled.
func (h *OAuthHandler) SavesDiscoveryWake() <-chan struct{} {
	if h.saves == nil {
		return nil
	}
	return h.saves.discoveryWake
}

// SavesSpaceEntry is one discovered personal saves Space in an origin's
// catalogue.
type SavesSpaceEntry struct {
	OwnerDID syntax.DID
	Space    string
}

// SavesDiscoveryWork selects, for each enrollment on this origin due for
// discovery, one currently usable grant.
func (h *OAuthHandler) SavesDiscoveryWork(ctx context.Context) ([]SavesGrantWork, error) {
	if h.saves == nil {
		return nil, nil
	}
	grants, err := h.saves.store.discoveryCandidates(ctx, h.instanceOrigin())
	if err != nil {
		return nil, err
	}
	if h.saves.mode() == savesOff {
		return nil, nil
	}
	var work []SavesGrantWork
	seen := make(map[syntax.DID]bool)
	for _, a := range grants {
		if seen[a.OwnerDID] || !h.usableSavesGrant(a) || a.incarnation == "" {
			continue
		}
		seen[a.OwnerDID] = true
		work = append(work, grantWork(a))
	}
	return work, nil
}

func grantWork(a SavesAuthorization) SavesGrantWork {
	return SavesGrantWork{OwnerDID: a.OwnerDID, Origin: a.Origin, Incarnation: a.incarnation, Generation: a.Generation, GrantSessionID: a.GrantSessionID}
}

// WithSavesGrant runs operation with work's own private grant and refuses
// stale work with ErrSavesNotAuthorized.
func (h *OAuthHandler) WithSavesGrant(ctx context.Context, w SavesGrantWork, operation func(ctx context.Context, host string, send SavesResourceRequest) error) error {
	err := h.withSavesResource(ctx, w, "discovery", "", operation)
	// A missing grant alone is not a withdrawal. Only a durable fence may
	// route the stream to its transactional no-op, never a provider outage.
	if errors.Is(err, errSavesGrantGone) || errors.Is(err, ErrSessionNotFound) {
		if s := h.streamStore(); s != nil {
			fenced, lookupErr := savesindex.Fenced(ctx, s.db, w)
			if lookupErr != nil {
				return errors.Join(err, lookupErr)
			}
			if fenced {
				return errors.Join(err, saves.ErrFenced)
			}
			return errors.Join(err, saves.ErrScopeRetry)
		}
	}
	return err
}

// WithSavesDiscovery binds explicit Save lookups to the requesting login.
// Background scans use WithSavesGrant without an ordinary session.
func (h *OAuthHandler) WithSavesDiscovery(ctx context.Context, w SavesGrantWork, session string, operation func(context.Context, string, SavesResourceRequest) error) error {
	return h.withSavesResource(ctx, w, "save-discovery", session, operation)
}

// VerifiedArchiveID requires the operator's admission of the current archive.
// Vanilla status cannot distinguish relay-only operation from backfill.
func (s *PostgresSavesAuthorizationStore) VerifiedArchiveID(ctx context.Context, origin string) string {
	var id string
	if origin == "" || s.db.QueryRowContext(ctx, `SELECT archive_id FROM saves_archive_admissions
		JOIN saves_stream_checkpoints USING(origin,archive_id) WHERE origin=$1 AND backfill_verified`, origin).Scan(&id) != nil {
		return ""
	}
	return id
}

func (h *OAuthHandler) WithSavesInventory(ctx context.Context, w SavesGrantWork, operation func(context.Context, string, SavesResourceRequest) error) error {
	s := h.streamStore()
	if s == nil || w.Origin != h.instanceOrigin() || s.VerifiedArchiveID(ctx, w.Origin) == "" {
		return ErrSavesNotAuthorized
	}
	return h.withSavesResource(ctx, w, "inventory", "", operation)
}

func (h *OAuthHandler) withSavesResource(ctx context.Context, w SavesGrantWork, purpose, requestingSession string, operation func(ctx context.Context, host string, send SavesResourceRequest) error) error {
	if w.Origin != h.instanceOrigin() || w.Incarnation == "" {
		return ErrSavesNotAuthorized
	}
	if h.saves.mode() == savesOff {
		return ErrSavesPilotOff
	}
	a, release, err := h.saves.store.lockDispatch(ctx, w.OwnerDID, w.GrantSessionID)
	if err != nil {
		return err
	}
	release()
	if grantWork(a) == w && h.pausedStreamGrant(a) {
		return errors.Join(ErrSavesReconnect, saves.ErrScopeRetry)
	}
	if grantWork(a) != w || !h.usableSavesGrant(a) {
		return ErrSavesNotAuthorized
	}
	app := h.savesClientApp(h.saves.store)
	return coordinatedSessionOperation(ctx, app, w.OwnerDID, w.GrantSessionID, func(coordinated context.Context, session *oauth.ClientSession) error {
		data := session.Data
		if !hasSavesCredentials(data) || data.AccountDID != w.OwnerDID || data.SessionID != w.GrantSessionID || !h.grantScopeSatisfied(data) {
			return ErrSavesNotAuthorized
		}
		host := strings.TrimRight(data.HostURL, "/")
		endpoint, err := url.Parse(host)
		if err != nil || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
			return ErrSavesNotAuthorized
		}
		session.Client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		if purpose == "provision" || purpose == "bookmark" || purpose == "save-discovery" {
			transport, ok := session.Client.Transport.(*sessionOperationTransport)
			if !ok || requestingSession == "" {
				return ErrSavesNotAuthorized
			}
			transport.checkDispatch = func(current SavesAuthorization) error {
				// The private grant is already locked. SavesReadGrant would
				// lock it again; only the ordinary session needs a fresh read.
				if current.SessionID != requestingSession || grantWork(current) != w {
					return ErrSavesNotAuthorized
				}
				// lockDispatch may hold the last request-pool connection.
				return h.checkSavesSession(coordinated, w.OwnerDID, requestingSession)
			}
		}
		return operation(ctx, host, func(req *http.Request) (*http.Response, error) {
			method, ok := strings.CutPrefix(req.URL.EscapedPath(), endpoint.EscapedPath()+"/xrpc/")
			if req.URL.Scheme != endpoint.Scheme || req.URL.Host != endpoint.Host || req.Host != endpoint.Host || req.URL.User != nil || req.URL.Opaque != "" ||
				!ok {
				return nil, ErrSavesNotAuthorized
			}
			switch purpose {
			case "bookmark":
				clean, err := bookmarkRequest(ctx, host, method, w.OwnerDID, req)
				if err != nil {
					return nil, err
				}
				req = clean
			case "provision":
				post, err := provisionRequest(ctx, host, req)
				if err != nil {
					return nil, err
				}
				req = post
			default:
				query, err := url.ParseQuery(req.URL.RawQuery)
				if err != nil || req.Method != http.MethodGet || !allowedSavesRead(purpose, method, w, query) {
					return nil, ErrSavesNotAuthorized
				}
			}
			client := *session.Client
			_, nonce := session.GetHostAccessData()
			resource := &savesResourceTransport{base: client.Transport, nonce: nonce}
			client.Transport = resource
			resp, err := session.DoWithAuth(&client, req, syntax.NSID(method))
			// Indigo consumes challenges. A failed refresh cannot change the
			// resource outcome, but a rejected grant must still be invalidated.
			if purpose == "bookmark" && err != nil && resource.challenge != nil && !errors.Is(err, ErrRefreshRejected) {
				return nil, resource.challenge
			}
			if err == nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
				_ = resp.Body.Close()
				return nil, ErrSavesResourceDenied
			}
			return resp, err
		})
	})
}

func allowedSavesRead(purpose, method string, w SavesGrantWork, q url.Values) bool {
	if purpose == "inventory" && method == "com.atproto.server.getSession" {
		return len(q) == 0
	}
	if len(q["space"]) != 1 || q.Get("space") != saves.SpaceURI(w.OwnerDID) {
		return false
	}
	if purpose == "inventory" && method == "com.atproto.space.listRecords" {
		if len(q["cursor"]) > 1 {
			return false
		}
		q.Del("cursor")
		if q.Has("excludeValues") {
			if len(q["excludeValues"]) != 1 || q.Get("excludeValues") != "true" {
				return false
			}
			q.Del("excludeValues")
		}
		return q.Encode() == (url.Values{"space": {saves.SpaceURI(w.OwnerDID)}, "repo": {w.OwnerDID.String()}, "collection": {"social.coves.feed.bookmark"}, "limit": {"100"}}).Encode()
	}
	return len(q) == 1 && (method == "com.atproto.space.getSpace" || purpose == "delegation" && method == "com.atproto.space.getDelegationToken")
}

// Indigo's DoWithAuth consumes challenged 401s, even on its third and last
// attempt. Stop there rather than rotating again for an impossible retry.
// Only this resource call uses the wrapper; refreshes use session.Client.
type savesResourceTransport struct {
	base       http.RoundTripper
	challenges int
	nonce      string
	challenge  error
}

func (t *savesResourceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Only another resource attempt can supersede a definite refusal.
	t.challenge = nil
	resp, err := t.base.RoundTrip(req) // coves:allow-bare-client: delegates to the coordinated, SSRF-guarded session transport
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		t.challenges++
		// Match Indigo's DoWithAuth: a nonce update takes precedence over
		// token refresh and still persists the nonce on the last attempt.
		challenge := resp.Header.Get("WWW-Authenticate")
		t.challenge = saves.ErrScopeRetry
		if nonce := resp.Header.Get("DPoP-Nonce"); nonce != "" && strings.Contains(challenge, `error="use_dpop_nonce"`) {
			if nonce == t.nonce {
				t.challenge = ErrSavesResourceDenied
			}
			t.nonce = nonce
		} else if t.challenges == 3 && strings.Contains(challenge, `error="invalid_token"`) {
			// Let DoWithAuth return the final 401 like a plain denial.
			resp.Header.Del("WWW-Authenticate")
		}
	}
	return resp, err
}

// RecordSavesSpace adds the discovered Space to the catalogue while work's
// enrollment is still current.
func (h *OAuthHandler) RecordSavesSpace(ctx context.Context, w SavesGrantWork, space string) error {
	if h.saves == nil || w.Origin != h.instanceOrigin() || space != saves.SpaceURI(w.OwnerDID) {
		return ErrSavesNotAuthorized
	}
	return h.saves.store.recordSavesSpace(ctx, w, h.usableSavesGrant)
}

func (s *PostgresSavesAuthorizationStore) recordSavesSpace(ctx context.Context, w SavesGrantWork, usable func(SavesAuthorization) bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin saves discovery: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Match withdrawal lock order. Never hold these across the provider call.
	var incarnation string
	err = tx.QueryRowContext(ctx, `SELECT incarnation FROM saves_enrollment_fences WHERE owner_did=$1 AND origin=$2 AND generation=$3 FOR SHARE`, w.OwnerDID.String(), w.Origin, w.Generation).Scan(&incarnation)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSavesNotAuthorized
	}
	if err != nil {
		return fmt.Errorf("lock discovery enrollment: %w", err)
	}
	if incarnation != w.Incarnation {
		return ErrSavesNotAuthorized
	}
	a, err := s.lockActiveGrant(ctx, tx, w.OwnerDID, w.GrantSessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSavesNotAuthorized
	}
	if err != nil {
		return fmt.Errorf("lock discovery grant: %w", err)
	}
	if grantWork(a) != w || !usable(a) {
		return ErrSavesNotAuthorized
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO saves_catalogue(owner_did,origin,incarnation,generation) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`, w.OwnerDID.String(), w.Origin, w.Incarnation, w.Generation)
	if err != nil {
		return fmt.Errorf("record saves membership: %w", err)
	}
	return tx.Commit()
}

// SavesCatalogue lists the origin's active catalogue entries.
// Membership alone confers no authorization to use or delegate a grant.
func (s *PostgresSavesAuthorizationStore) SavesCatalogue(ctx context.Context, origin string) ([]SavesSpaceEntry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT owner_did FROM saves_catalogue JOIN saves_enrollment_fences USING(owner_did,origin,incarnation,generation) WHERE origin=$1 ORDER BY owner_did`, origin)
	if err != nil {
		return nil, fmt.Errorf("list saves catalogue: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var entries []SavesSpaceEntry
	for rows.Next() {
		var owner string
		if err := rows.Scan(&owner); err != nil {
			return nil, fmt.Errorf("read saves membership: %w", err)
		}
		did, err := syntax.ParseDID(owner)
		if err != nil {
			return nil, errors.New("invalid saves catalogue owner")
		}
		entries = append(entries, SavesSpaceEntry{OwnerDID: did, Space: saves.SpaceURI(did)})
	}
	return entries, rows.Err()
}
