package oauth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"Coves/internal/core/saves"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// Ordinary sign-in may authorize Saves for that session. Historical
// incremental grants have a separate credential and a smaller scope set.

// SavesPurpose is the only optional authorization purpose.
const SavesPurpose = "saves"

const SavesActionSave = "save"

var (
	ErrSavesNotAuthorized         = errors.New("saves access not authorized")
	ErrSavesAuthorizationNotFound = errors.New("saves authorization not found")
	ErrSavesAuthorizationConflict = errors.New("saves authorization changed concurrently")
)

// SavesPhase is the lifecycle phase of one saves authorization.
type SavesPhase string

const (
	SavesPhasePending SavesPhase = "pending"
	// SavesPhaseExchanging is a pending authorization whose callback has
	// claimed it for the one provider code exchange.
	SavesPhaseExchanging SavesPhase = "exchanging"
	SavesPhaseCandidate  SavesPhase = "candidate"
	SavesPhaseActive     SavesPhase = "active"
	SavesPhaseRetired    SavesPhase = "retired"
)

// SavesAuthorization binds one optional authorization to its start.
type SavesAuthorization struct {
	State          string
	Phase          SavesPhase
	OwnerDID       syntax.DID
	SessionID      string
	Origin         string
	Purpose        string
	ConsentVersion string
	// Generation identifies the owner enrollment on Origin.
	// SessionEpoch is the session-specific withdrawal fence.
	Generation     int64
	SessionEpoch   int64
	Action         string
	Subject        string
	ClientBinding  string
	RedemptionHash string
	GrantSessionID string
	ConsentedAt    time.Time
	ExpiresAt      time.Time
	CheckedAt      time.Time
	FailedChecks   int
	verification   int64
	sessionExpired bool
	currentLoss    bool
	observedAt     time.Time
	incarnation    string
}

// SavesFence is what a start must still find when it is stored and
// activated: the owner's enrollment generation and the session's epoch.
type SavesFence struct {
	Generation   int64
	SessionEpoch int64
	incarnation  string
}

// SavesWithdrawalStore retires saves authorizations by metadata alone, so it
// needs no credential key and works while enrollment is off.
type SavesWithdrawalStore interface {
	// LogoutSession atomically deletes the ordinary session and retires its grants.
	LogoutSession(ctx context.Context, owner syntax.DID, sessionID string) error
}

// SavesAuthorizationStore is the private persistence boundary. It holds the
// saves auth requests (including pending DPoP keys) and grant sessions, and
// is never the ordinary OAuth store. Grant sessions are stored only with
// their candidate (StageSavesCandidate); SaveSession only replaces one still
// held, as on refresh.
type SavesAuthorizationStore interface {
	brokerMembers(context.Context, string, syntax.DID) ([]SavesGrantWork, error)
	guardReply(context.Context, SavesGrantWork, func(SavesAuthorization, *oauth.ClientSessionData) error) error
	discoveryCandidates(context.Context, string) ([]SavesAuthorization, error)
	recordSavesSpace(context.Context, SavesGrantWork, func(SavesAuthorization) bool) error
	verificationMarker(context.Context) (int64, error)
	lockDispatch(context.Context, syntax.DID, string) (SavesAuthorization, func(), error)
	oauth.ClientAuthStore
	SavesWithdrawalStore
	// SaveSavesStart commits the authorization and pending credentials together.
	SaveSavesStart(ctx context.Context, authorization SavesAuthorization, request oauth.AuthRequestData) error
	GetSavesAuthorization(ctx context.Context, state string) (*SavesAuthorization, error)
	// UpdateSavesAuthorization replaces the record for authorization.State
	// only while its stored phase is still from; otherwise it returns
	// ErrSavesAuthorizationConflict. Activation must still be allowed after
	// all blocking writes, immediately before commit.
	UpdateSavesAuthorization(ctx context.Context, from SavesPhase, authorization SavesAuthorization, allowActivation func() bool) error
	StageSavesCandidate(ctx context.Context, candidate SavesAuthorization, grant oauth.ClientSessionData) error
	ListSavesAuthorizations(ctx context.Context, owner syntax.DID) ([]SavesAuthorization, error)
	SavesGrantChecks(ctx context.Context, origin string) ([]SavesAuthorization, error)
	beginSavesCheck(context.Context, SavesAuthorization) (int64, error)
	RecordSavesCheck(ctx context.Context, state string, verification int64) error
}

// SavesAuthorizationConfig enables optional saves authorization. A nil Store
// or empty Scopes leaves it disabled. A Store without the rest still serves
// logout even when new enrollment is off.
type SavesAuthorizationConfig struct {
	PilotFile      string
	Scopes         []string
	ConsentVersion string
	Store          SavesAuthorizationStore
}

const (
	savesRetentionPath  = "/oauth/authorize/retention"
	savesRetireAttempts = 3
)

// savesAuthorization is the enabled configuration held by the handler.
type savesAuthorization struct {
	pilotFile      string
	discoveryWake  chan struct{}
	started        atomic.Int64
	scopes         []string
	consentVersion string
	store          SavesAuthorizationStore
	clientConfig   oauth.ClientConfig
}

// WithSavesAuthorization enables the optional saves flow. It stays disabled,
// and ordinary sign-in is unaffected, when the store (and so its dedicated
// key) or the scopes are missing, or in dev mode, whose loopback client ID
// embeds only the ordinary scopes.
func WithSavesAuthorization(config SavesAuthorizationConfig) OAuthHandlerOption {
	return func(h *OAuthHandler) {
		if config.Store != nil {
			h.savesWithdrawal = config.Store
		}
		// Existing combined logins still need their family and scope checks
		// when new offers and background work are disabled.
		if private, ok := config.Store.(*PostgresSavesAuthorizationStore); ok && private.cipher != nil {
			if wrapped, ok := h.store.(*MobileAwareStoreWrapper); ok {
				if ordinary := wrapped.UnwrapPostgresStore(); ordinary != nil {
					ordinary.ConfigureCombinedLogins(private, h.combinedScopes(config.Scopes), h.instanceOrigin(), config.ConsentVersion)
				}
			}
		}
		if config.Store == nil || len(config.Scopes) == 0 || config.ConsentVersion == "" || !slices.Contains(config.Scopes, "atproto") {
			slog.Warn("private saves authorization disabled: store, scopes or consent version missing")
			return
		}
		if h.client.Config.DevMode {
			slog.Warn("private saves authorization disabled: dev mode loopback client cannot declare the saves scope")
			return
		}
		// A copy, so the ordinary client configuration is never mutated: the
		// same client ID, callback and client key with only the saves scopes.
		clientConfig := *h.client.ClientApp.Config
		clientConfig.Scopes = append([]string(nil), config.Scopes...)
		h.saves = &savesAuthorization{
			pilotFile:      config.PilotFile,
			discoveryWake:  make(chan struct{}, 1),
			scopes:         append([]string(nil), config.Scopes...),
			consentVersion: config.ConsentVersion,
			store:          config.Store,
			clientConfig:   clientConfig,
		}
		ctx, cancel := context.WithTimeout(context.Background(), sessionPersistenceTimeout)
		defer cancel()
		if err := h.saves.markStartup(ctx); err != nil {
			slog.Warn("private grants paused until restart marker is available")
		}
	}
}

// savesClientApp is the ordinary client's transport, resolver and directory
// with the saves configuration and the given private store.
func (h *OAuthHandler) savesClientApp(store oauth.ClientAuthStore) *oauth.ClientApp {
	ordinary := h.client.ClientApp
	return &oauth.ClientApp{
		Client: ordinary.Client, Resolver: ordinary.Resolver, Dir: ordinary.Dir,
		Config: &h.saves.clientConfig, Store: savesGrantStore{ClientAuthStore: store, handler: h},
	}
}

// savesGrantStore vets saves grant sessions refreshed through
// RunSessionOperation.
type savesGrantStore struct {
	oauth.ClientAuthStore
	handler *OAuthHandler
}

// Check the merged session, not the raw refresh response: a provider may
// omit a replacement refresh token and leave the original one valid.
func hasSavesCredentials(data *oauth.ClientSessionData) bool {
	return data != nil && strings.TrimSpace(data.AccessToken) != "" && strings.TrimSpace(data.RefreshToken) != ""
}

func (h *OAuthHandler) grantScopeSatisfied(data *oauth.ClientSessionData) bool {
	required := h.saves.scopes
	if strings.HasPrefix(data.SessionID, loginGrantPrefix) {
		required = h.declaredScopes()
	}
	return savesScopeSatisfied(required, data.Scopes, data.AccountDID)
}

// SaveSession persists a private rotation even if it lost the Space scope:
// the new refresh token may still be the ordinary login's only valid one.
func (s savesGrantStore) SaveSession(ctx context.Context, data oauth.ClientSessionData) error {
	if id, shared := strings.CutPrefix(data.SessionID, loginGrantPrefix); shared {
		allowed := hasSavesCredentials(&data) && s.handler.grantScopeSatisfied(&data)
		data.SessionID = id
		if err := s.handler.store.SaveSession(ctx, data); err != nil {
			return err
		}
		if !allowed {
			return ErrSavesNotAuthorized
		}
		return nil
	}
	return s.ClientAuthStore.SaveSession(ctx, data)
}

// guardRefreshedSession retires every authorization using an unusable grant.
func (s savesGrantStore) guardRefreshedSession(ctx context.Context, data *oauth.ClientSessionData) error {
	saves := s.handler.saves
	if strings.HasPrefix(data.SessionID, loginGrantPrefix) {
		return nil // checked atomically in rotateLogin
	}
	if hasSavesCredentials(data) && savesScopeSatisfied(saves.scopes, data.Scopes, data.AccountDID) {
		return nil
	}
	narrowed := fmt.Errorf("%w: refreshed saves grant is unusable", ErrSavesNotAuthorized)
	records, err := saves.store.ListSavesAuthorizations(ctx, data.AccountDID)
	if err != nil {
		return errors.Join(narrowed, err)
	}
	for _, record := range records {
		if record.GrantSessionID == data.SessionID {
			narrowed = errors.Join(narrowed, s.handler.retireSavesAuthorization(ctx, record))
		}
	}
	return narrowed
}

// declaredScopes is the metadata scope list: the ordinary scopes, then any
// saves scope not already present.
func (h *OAuthHandler) declaredScopes() []string {
	if h.saves == nil {
		return h.combinedScopes(nil)
	}
	return h.combinedScopes(h.saves.scopes)
}

func (h *OAuthHandler) combinedScopes(extra []string) []string {
	scopes := append([]string(nil), h.client.ClientApp.Config.Scopes...)
	for _, scope := range extra {
		if !slices.Contains(scopes, scope) {
			scopes = append(scopes, scope)
		}
	}
	return scopes
}

// instanceOrigin is this instance's scheme://host, the only origin allowed
// to mutate saves state with a cookie session.
func (h *OAuthHandler) instanceOrigin() string {
	parsed, err := url.Parse(h.client.Config.PublicURL)
	if err != nil || parsed.Host == "" {
		return ""
	}
	return parsed.Scheme + "://" + parsed.Host
}

func setPrivateNoStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "private, no-store")
}

func writeSavesJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeSavesError(w http.ResponseWriter, status int, code string) {
	writeSavesJSON(w, status, map[string]string{"error": code})
}

// HandleAuthorizationDisclosure supplies authenticated Settings information.
// GET /oauth/authorize?purpose=saves
func (h *OAuthHandler) HandleAuthorizationDisclosure(w http.ResponseWriter, r *http.Request) {
	setPrivateNoStore(w)
	if h.savesWithdrawal == nil {
		writeSavesError(w, http.StatusNotFound, "not_found")
		return
	}
	did, sessionID, err := h.getSessionIdentifiersFromRequest(r)
	if err != nil {
		writeSavesError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if _, err := h.store.GetSession(r.Context(), did, sessionID); err != nil {
		if !errors.Is(err, ErrSessionNotFound) {
			// An outage is not an ended session: the client should retry,
			// not sign in again.
			logOAuthFailure(r.Context(), "saves_disclosure", err)
			writeSavesError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
			return
		}
		writeSavesError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if r.URL.Query().Get("purpose") != SavesPurpose {
		writeSavesError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if h.saves.mode() != savesOn {
		writeSavesError(w, http.StatusNotFound, "not_found")
		return
	}
	account := did.String()
	if ident, err := h.client.ClientApp.Dir.LookupDID(r.Context(), did); err == nil && !ident.Handle.IsInvalidHandle() {
		account = ident.Handle.String()
	}
	instance := ""
	if parsed, err := url.Parse(h.client.Config.PublicURL); err == nil {
		instance = parsed.Host
	}
	writeSavesJSON(w, http.StatusOK, map[string]string{
		"purpose":         SavesPurpose,
		"consent_version": h.saves.consentVersion,
		"instance":        instance,
		"account":         account,
		"retention_url":   savesRetentionPath,
	})
}

var savesRetentionPage = template.Must(template.New("saves_retention").Parse(`<!DOCTYPE html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Private saves retention (draft) - Coves</title></head>
<body>
<main>
<h1>Private saves: storage and retention (draft {{.Version}})</h1>
<p>Approving Saves at sign-in lets {{.Instance}} sync and store your existing and future saves, even when the app is closed. This draft does not promise an erasure deadline.</p>
<ul>
<li>Your saves live in a private Space on your own account provider (PDS). Your provider and apps you authorize can read them. They are not end-to-end encrypted.</li>
<li>{{.Instance}} keeps a private archive and a database copy so it can show your saves without contacting your provider on every page.</li>
<li>Only sessions with Saves permission can use your saves. If you signed in without it, sign in again and approve it. Each instance needs separate approval.</li>
<li>Logging out removes that session’s credentials. It does not erase your originals or change the deadline for keeping this instance’s copy.</li>
<li>The deadline is the latest expiry of your sign-ins with Saves permission here. Signing in again with permission or renewing a signed-in session with permission can extend it. Background sync cannot.</li>
<li>Revoking access at your provider does not notify this instance to erase its copies. A failed attempt to renew access does not trigger erasure either.</li>
<li>At the deadline, access ends and this instance queues local cleanup without a grace period. Confirmed deletion of your Saves Space or account triggers cleanup sooner.</li>
<li>Residual copies, including backups, may take longer to expire. The retention limit will be published only after it has been tested.</li>
</ul>
</main>
</body>
</html>
`))

// HandleSavesRetention serves the local draft retention details the
// disclosure links to.
// GET /oauth/authorize/retention
func (h *OAuthHandler) HandleSavesRetention(w http.ResponseWriter, r *http.Request) {
	setPrivateNoStore(w)
	if h.saves == nil {
		writeSavesError(w, http.StatusNotFound, "not_found")
		return
	}
	instance := ""
	if parsed, err := url.Parse(h.client.Config.PublicURL); err == nil {
		instance = parsed.Host
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := savesRetentionPage.Execute(w, struct{ Instance, Version string }{instance, h.saves.consentVersion}); err != nil {
		logOAuthFailure(r.Context(), "saves_disclosure", err)
	}
}

func hashSavesSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// A narrowed grant must be retired even if its phase changed during refresh.
func (h *OAuthHandler) retireSavesAuthorization(ctx context.Context, record SavesAuthorization) error {
	for attempt := 0; ; attempt++ {
		if record.Phase == SavesPhaseRetired {
			return nil
		}
		retired := record
		retired.Phase = SavesPhaseRetired
		retired.RedemptionHash = ""
		err := h.saves.store.UpdateSavesAuthorization(ctx, record.Phase, retired, nil)
		if err == nil {
			break
		}
		if !errors.Is(err, ErrSavesAuthorizationConflict) || attempt+1 >= savesRetireAttempts {
			return err
		}
		current, getErr := h.saves.store.GetSavesAuthorization(ctx, record.State)
		if getErr != nil {
			return getErr
		}
		record = *current
	}
	var cleanup error
	if record.Phase == SavesPhasePending {
		cleanup = h.saves.store.DeleteAuthRequestInfo(ctx, record.State)
	}
	if record.GrantSessionID != "" {
		cleanup = errors.Join(cleanup, h.saves.store.DeleteSession(ctx, record.OwnerDID, record.GrantSessionID))
	}
	return cleanup
}

// CheckSavesPermission reports whether the requesting ordinary session may
// use saves on this instance. Only an active grant bound to this very
// session, on this origin, with a live grant holding the saves scopes passes;
// the DID alone, another session's grant or a grant session never do.
// Failures that prevent the check are reported as ErrSavesNotAuthorized too.
func (h *OAuthHandler) CheckSavesPermission(ctx context.Context, did syntax.DID, sessionID string) error {
	err := h.savesPermission(ctx, did, sessionID)
	if err != nil && !errors.Is(err, ErrSavesNotAuthorized) {
		return errors.Join(ErrSavesNotAuthorized, err)
	}
	return err
}

func (h *OAuthHandler) savesPermission(ctx context.Context, did syntax.DID, sessionID string) error {
	_, err := h.lookupSavesGrant(ctx, did, sessionID)
	if errors.Is(err, errSavesGrantGone) {
		return ErrSavesReconnect
	}
	return err
}

func (h *OAuthHandler) checkSavesSession(ctx context.Context, did syntax.DID, sessionID string) error {
	if _, err := h.store.GetSession(ctx, did, sessionID); err != nil {
		if errors.Is(err, ErrSessionNotFound) || errors.Is(err, ErrSessionCorrupt) {
			return errors.Join(ErrSavesNotAuthorized, err)
		}
		return fmt.Errorf("%w: ordinary session unavailable: %w", saves.ErrScopeRetry, err)
	}
	return nil
}

func (h *OAuthHandler) lookupSavesGrant(ctx context.Context, did syntax.DID, sessionID string) (SavesAuthorization, error) {
	if h.saves == nil {
		return SavesAuthorization{}, ErrSavesNotAuthorized
	}
	if err := h.checkSavesSession(ctx, did, sessionID); err != nil {
		return SavesAuthorization{}, err
	}
	records, err := h.saves.store.ListSavesAuthorizations(ctx, did)
	if err != nil {
		return SavesAuthorization{}, errors.Join(saves.ErrScopeRetry, err)
	}
	var selected, paused SavesAuthorization
	var enrollment saves.Enrollment
	var lookupErr error
	var missing bool
	for _, record := range records {
		if record.OwnerDID != did || record.SessionID != sessionID || record.Origin != h.instanceOrigin() || (record.Phase != SavesPhaseActive && !record.currentLoss) {
			continue
		}
		status := saves.GrantExpired
		if h.usableSavesGrant(record) {
			grant, err := h.saves.store.GetSession(ctx, did, record.GrantSessionID)
			if err == nil && hasSavesCredentials(grant) && h.grantScopeSatisfied(grant) {
				status = saves.GrantUsable
				selected = record
			} else if errors.Is(err, ErrSessionNotFound) {
				missing = true
			} else if err != nil {
				lookupErr = errors.Join(lookupErr, err)
			}
		} else if record.Phase == SavesPhaseActive && h.pausedStreamGrant(record) {
			paused = record
		}
		enrollment.Grants = append(enrollment.Grants, saves.Grant{SessionID: record.SessionID, Status: status})
	}
	decision := saves.Assess(enrollment, time.Now())
	if slices.Contains(decision.ViewerSessions, sessionID) {
		// A local cutoff alone leaves dispatched writes uncertain. Never
		// classify a confirmed loss of the requesting grant as a cutoff.
		if h.saves.mode() == savesOff {
			return SavesAuthorization{}, ErrSavesPilotOff
		}
		return selected, nil
	}
	if lookupErr != nil {
		return SavesAuthorization{}, errors.Join(saves.ErrScopeRetry, lookupErr)
	}
	if missing {
		return SavesAuthorization{}, errSavesGrantGone
	}
	if slices.Contains(decision.ReconnectSessions, sessionID) {
		return paused, ErrSavesReconnect
	}
	return SavesAuthorization{}, ErrSavesNotAuthorized
}

// ErrSavesReconnect distinguishes paused access from a disconnected viewer.
var ErrSavesReconnect = fmt.Errorf("%w: reconnect required", ErrSavesNotAuthorized)

// savesScopeSatisfied reports whether granted is exactly the required scope
// set: every required scope is granted and every granted scope was required.
// Resource scopes compare by resource and parameter value sets, so an issuer
// may reorder parameters and expand authority=self to the owner's DID; any
// other difference, narrower or broader, fails.
func savesScopeSatisfied(required, granted []string, owner syntax.DID) bool {
	for _, want := range required {
		if !slices.ContainsFunc(granted, func(have string) bool { return scopeMatches(want, have, owner) }) {
			return false
		}
	}
	for _, have := range granted {
		if !slices.ContainsFunc(required, func(want string) bool { return scopeMatches(want, have, owner) }) {
			return false
		}
	}
	return len(required) > 0
}

func scopeMatches(want, have string, owner syntax.DID) bool {
	wantResource, wantQuery, wantHasQuery := strings.Cut(want, "?")
	haveResource, haveQuery, haveHasQuery := strings.Cut(have, "?")
	if !wantHasQuery || !haveHasQuery {
		return want == have
	}
	if wantResource != haveResource {
		return false
	}
	wantParams, wantErr := url.ParseQuery(wantQuery)
	haveParams, haveErr := url.ParseQuery(haveQuery)
	if wantErr != nil || haveErr != nil || len(wantParams) != len(haveParams) {
		return false
	}
	for key, wantValues := range wantParams {
		haveValues, ok := haveParams[key]
		if !ok {
			return false
		}
		if key == "authority" {
			wantValues = normalizeAuthority(wantValues, owner)
			haveValues = normalizeAuthority(haveValues, owner)
		}
		if !sameValueSet(wantValues, haveValues) {
			return false
		}
	}
	return true
}

func normalizeAuthority(values []string, owner syntax.DID) []string {
	normalized := make([]string, len(values))
	for i, value := range values {
		if value == "self" {
			value = owner.String()
		}
		normalized[i] = value
	}
	return normalized
}

func sameValueSet(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(slices.Compact(a), slices.Compact(b))
}
