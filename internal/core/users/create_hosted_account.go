package users

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"Coves/internal/atproto/identity"

	indigoidentity "github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// CurrentTermsVersion is the terms version a new account must accept.
const CurrentTermsVersion = "2026-11-14"

// The PDS's service-handle rules for the name in front of the service domain.
// The derived PDS image (docker/pds/Dockerfile) raises the stock 18-character
// label cap to 24; against a stock PDS (a rollback), names of 19 to 24
// characters fail at the PDS with "Handle too long".
const (
	hostedHandleMinLength = 3
	hostedHandleMaxLength = 24
)

// accountSetupTimeout bounds the work after the PDS account exists: cache
// purges, the users write and the profile record. It runs detached from
// the request, so a caller that goes away does not leave the account half set
// up.
const accountSetupTimeout = 15 * time.Second

// accountWriteBackoffs are the waits between the attempts of the users write;
// one more attempt than there are waits is made (3 in all).
var accountWriteBackoffs = []time.Duration{50 * time.Millisecond, 200 * time.Millisecond}

// WithOAuthDirectory supplies the OAuth client's identity directory so a new
// account's handle can be purged from its cache.
func WithOAuthDirectory(dir indigoidentity.Directory) UserServiceOption {
	return func(s *userService) {
		s.oauthDirectory = dir
	}
}

// ValidateHostedHandle checks a handle for an account created on this
// instance's PDS under serviceDomain. Failures are *InvalidHandleError.
//
// The handle must be a valid atProto handle ending in "."+serviceDomain, and
// the name in front of the domain must be one label of 3 to 24 characters, not
// on the PDS's reserved-name list and not in the "c-" community namespace.
// Comparison is case-insensitive.
func ValidateHostedHandle(handle, serviceDomain string) error {
	normalized := strings.ToLower(strings.TrimSpace(handle))
	if err := validateHandle(normalized); err != nil {
		return err
	}
	domain := strings.ToLower(strings.Trim(strings.TrimSpace(serviceDomain), "."))
	if domain == "" || !strings.HasSuffix(normalized, "."+domain) {
		return &InvalidHandleError{Handle: normalized, Reason: fmt.Sprintf("handle must end in .%s", domain)}
	}
	name := strings.TrimSuffix(normalized, "."+domain)
	var reason string
	switch {
	case strings.Contains(name, "."):
		reason = fmt.Sprintf("the name before .%s must not contain a dot", domain)
	case len(name) < hostedHandleMinLength:
		reason = fmt.Sprintf("the name before .%s must be at least %d characters", domain, hostedHandleMinLength)
	case len(name) > hostedHandleMaxLength:
		reason = fmt.Sprintf("the name before .%s must be at most %d characters", domain, hostedHandleMaxLength)
	case IsPDSReservedHandleName(name):
		reason = "this name is reserved"
	case strings.HasPrefix(name, communityHandlePrefix):
		reason = `handles starting with "c-" are reserved for communities on this instance`
	default:
		return nil
	}
	return &InvalidHandleError{Handle: normalized, Reason: reason}
}

// createdPDSAccount is the part of a createAccount answer the AppView uses.
// accessJwt stays inside the service: it authorises only the profile record
// write.
type createdPDSAccount struct {
	DID       string `json:"did"`
	Handle    string `json:"handle"`
	AccessJwt string `json:"accessJwt"`
}

// errUnusablePDSAccountAnswer means the PDS answered createAccount with
// success but the AppView could not read the answer or found it missing did,
// handle or accessJwt. The PDS account exists, so the claimed ticket stays
// used.
var errUnusablePDSAccountAnswer = errors.New("PDS createAccount succeeded but its answer is unusable")

// signupTicketReleaseTimeout bounds giving a claimed ticket back after a
// failure that left no account.
const signupTicketReleaseTimeout = 5 * time.Second

// CreateHostedAccount creates an account on this instance's PDS.
//
// In order: the enablement check, the sign-up ticket check (ticket, address
// and code), field validation and the terms check, the ticket claim, the
// invite mint, createAccount, the cache purges, the users write with the
// accepted terms and, when the code proved the address, the email
// verification (retried). Nothing reaches the PDS before the ticket, field and
// terms checks pass and the ticket is claimed.
//
// The claimed ticket stays used once the PDS account exists (including a 200
// answer the AppView cannot use, which returns *AccountSetupIncompleteError
// without a DID), and when the PDS refuses the address as already registered. Any other failure after the
// claim gives the ticket back so the person can try again. Once the PDS
// account exists the call always purges the caches; if the users write still
// fails it returns *AccountSetupIncompleteError rather than success. No
// confirmation email is requested from the PDS.
func (s *userService) CreateHostedAccount(ctx context.Context, req CreateHostedAccountRequest) (*CreateHostedAccountResponse, error) {
	if s.signupTickets == nil || s.pdsAdminPassword == "" || s.instanceDomain == "" {
		return nil, ErrSignupDisabled
	}

	emailVerified, err := s.signupTickets.Check(ctx, req.SignupTicket, req.Email, req.EmailCode)
	if err != nil {
		return nil, err
	}

	handle := strings.ToLower(strings.TrimSpace(req.Handle))
	if err := ValidateHostedHandle(handle, s.instanceDomain); err != nil {
		return nil, err
	}
	if err := s.validateRegisterRequest(RegisterAccountRequest{Handle: handle, Email: req.Email, Password: req.Password}); err != nil {
		return nil, err
	}
	if req.AcceptedTermsVersion != CurrentTermsVersion {
		return nil, ErrInvalidTermsVersion
	}
	if err := s.refuseCommunityName(ctx, handle); err != nil {
		return nil, err
	}

	if err := s.signupTickets.Claim(ctx, req.SignupTicket); err != nil {
		return nil, err
	}

	created, err := s.createClaimedPDSAccount(ctx, handle, req)
	if err != nil {
		if errors.Is(err, ErrAccountDetailsNotAccepted) {
			// The PDS refused the address as already registered; the ticket
			// stays used.
			if emailVerified {
				return nil, ErrEmailAlreadyRegistered
			}
			return nil, err
		}
		if errors.Is(err, errUnusablePDSAccountAnswer) {
			// The PDS created the account; the ticket stays used.
			slog.Error("hosted account created on the PDS but its createAccount answer is unusable",
				slog.String("handle", handle),
				slog.String("error", redactRequestSecrets(err.Error(), req)),
			)
			return nil, &AccountSetupIncompleteError{}
		}
		s.releaseSignupTicket(ctx, req)
		return nil, err
	}

	setupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), accountSetupTimeout)
	defer cancel()

	s.purgeNewAccountCaches(setupCtx, created.DID, created.Handle)
	writeErr := s.writeAccountWithTerms(setupCtx, created, req, emailVerified)
	if writeErr == nil {
		s.writeNewAccountProfileRecord(setupCtx, created)
	}

	if writeErr != nil {
		slog.Error("hosted account created on the PDS but the users write failed",
			slog.String("did", created.DID),
			slog.Int("attempts", len(accountWriteBackoffs)+1),
			slog.String("error", redactRequestSecrets(writeErr.Error(), req)),
		)
		return nil, &AccountSetupIncompleteError{DID: created.DID}
	}
	return &CreateHostedAccountResponse{DID: created.DID, Handle: created.Handle}, nil
}

// createClaimedPDSAccount mints the invite and creates the PDS account for a
// request whose ticket is claimed.
func (s *userService) createClaimedPDSAccount(ctx context.Context, handle string, req CreateHostedAccountRequest) (*createdPDSAccount, error) {
	inviteCode, err := s.mintInviteCode(ctx)
	if err != nil {
		return nil, err
	}
	// createAccount runs detached from the request: the PDS can commit the
	// account after a caller goes away, and the setup must still follow.
	createCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pdsAdminCallTimeout)
	defer cancel()
	return s.createPDSAccount(createCtx, handle, req.Email, req.Password, inviteCode)
}

// releaseSignupTicket gives back a claimed ticket after a failure that is not
// known to have created an account: an invite mint failure, a transport error
// or timeout, a 5xx, or a refusal other than "email already taken". A transport
// error or 5xx can still hide an account the PDS committed; the contract treats
// those as "PDS unavailable" and releases anyway. A 200 answer never releases,
// even when its body is unusable. It runs detached from the request's cancellation, because a caller
// that went away is a common cause of that failure. A release failure is
// logged; the ticket then expires unused.
func (s *userService) releaseSignupTicket(ctx context.Context, req CreateHostedAccountRequest) {
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), signupTicketReleaseTimeout)
	defer cancel()
	if err := s.signupTickets.Release(releaseCtx, req.SignupTicket); err != nil {
		slog.Warn("releasing a sign-up ticket after a failed account creation failed",
			slog.String("error", redactRequestSecrets(err.Error(), req)))
	}
}

// redactRequestSecrets removes the request's email, password, code and ticket
// from text.
func redactRequestSecrets(text string, req CreateHostedAccountRequest) string {
	code := ""
	if req.EmailCode != nil {
		code = *req.EmailCode
	}
	return redactSecrets(text, req.Email, req.Password, code, req.SignupTicket)
}

// createPDSAccount calls com.atproto.server.createAccount on this instance's
// PDS with the minted invite.
func (s *userService) createPDSAccount(ctx context.Context, handle, email, password, inviteCode string) (*createdPDSAccount, error) {
	payload, err := json.Marshal(map[string]string{
		"handle":     handle,
		"email":      email,
		"password":   password,
		"inviteCode": inviteCode,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal createAccount request: %w", err)
	}
	endpoint := strings.TrimSuffix(s.defaultPDS, "/") + "/xrpc/com.atproto.server.createAccount"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("build createAccount request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := s.pdsAdminClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("call PDS createAccount: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	succeeded := resp.StatusCode >= 200 && resp.StatusCode < 300
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if succeeded {
			return nil, fmt.Errorf("%w: read: %w", errUnusablePDSAccountAnswer, err)
		}
		return nil, fmt.Errorf("read PDS createAccount answer: %w", err)
	}
	if !succeeded {
		return nil, accountRefusalError(resp.StatusCode, body, handle, email, password)
	}

	var created createdPDSAccount
	if err := json.Unmarshal(body, &created); err != nil {
		return nil, fmt.Errorf("%w: parse: %w", errUnusablePDSAccountAnswer, err)
	}
	if created.DID == "" || created.Handle == "" || created.AccessJwt == "" {
		return nil, fmt.Errorf("%w: missing did, handle or accessJwt", errUnusablePDSAccountAnswer)
	}
	return &created, nil
}

// purgeNewAccountCaches drops anything cached about the new account's handle
// and DID: the OAuth client's directory can hold a not-found for the handle
// from a lookup made before the account existed, and the AppView resolver a
// stale entry for either.
func (s *userService) purgeNewAccountCaches(ctx context.Context, did, handle string) {
	if s.oauthDirectory != nil {
		if err := s.oauthDirectory.Purge(ctx, syntax.AtIdentifier(handle)); err != nil {
			slog.Warn("purging a new account's handle from the OAuth directory failed",
				slog.String("did", did), slog.String("error", err.Error()))
		}
	}
	if s.identityResolver != nil {
		for _, identifier := range []string{handle, did} {
			if err := s.identityResolver.Purge(ctx, identifier); err != nil {
				slog.Warn("purging a new account from the identity cache failed",
					slog.String("did", did), slog.String("error", err.Error()))
			}
		}
	}
}

// writeAccountWithTerms writes the users row, the accepted terms and, when
// emailVerified, the email verification, making up
// to len(accountWriteBackoffs)+1 attempts. It returns the last error.
func (s *userService) writeAccountWithTerms(ctx context.Context, created *createdPDSAccount, req CreateHostedAccountRequest, emailVerified bool) error {
	user := &User{DID: created.DID, Handle: created.Handle, PDSURL: s.defaultPDS, IndexSource: IndexSourceAccount}
	var first AccountSnapshot
	for attempt := 0; ; attempt++ {
		// Each retry resolves again against a new version, but the signup
		// ticket and terms apply only to the original account lifetime.
		lookup := ctx
		var err error
		var release func()
		if s.uncachedIdentityResolver != nil {
			lookup, release, err = s.BeginDiscovery(ctx, created.DID)
		}
		var before AccountSnapshot
		if err == nil && s.uncachedIdentityResolver != nil {
			before, _ = LookupSnapshot(lookup)
			if first.DID == "" {
				first = before
			} else if first.Lifetime != before.Lifetime {
				release()
				return ErrLifetimeChanged
			}
			var current *identity.Identity
			current, err = s.accountIdentity(lookup, created.DID)
			if err == nil {
				user.Handle, user.PDSURL = current.Handle, current.PDSURL
				if before.Handle != "" {
					err = s.purgeFormerHandle(ctx, before.Handle, user.Handle)
				}
			}
		}
		if err == nil {
			var accepted *User
			accepted, err = s.userRepo.CreateAccountWithTerms(lookup, user, req.AcceptedTermsVersion, time.Now(), emailVerified)
			err = s.recordConflict(lookup, created.DID, user.PDSURL, err)
			if err == nil && before.Handle != "" {
				s.syncRenamedSessions(lookup, before.Handle, accepted)
			}
		}
		if release != nil {
			release()
		}
		if err == nil || errors.Is(err, ErrLifetimeChanged) {
			return err
		}
		if attempt == len(accountWriteBackoffs) {
			return err
		}
		slog.Warn("users write for a new hosted account failed; retrying",
			slog.String("did", created.DID),
			slog.Int("attempt", attempt+1),
			slog.String("error", redactRequestSecrets(err.Error(), req)),
		)
		timer := time.NewTimer(accountWriteBackoffs[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%w (retry abandoned: %w)", err, ctx.Err())
		case <-timer.C:
		}
	}
}

// writeNewAccountProfileRecord writes the new account's Coves profile record
// through the PDS admin transport, authorised with the account's accessJwt,
// and marks it seen when the record exists afterwards. It is best effort:
// WriteCovesProfileRecord logs a failure by DID, and the account exists
// either way.
func (s *userService) writeNewAccountProfileRecord(ctx context.Context, created *createdPDSAccount) {
	client := &accountProfileRecordClient{
		httpClient: s.pdsAdminClient,
		host:       s.defaultPDS,
		did:        created.DID,
		accessJwt:  created.AccessJwt,
	}
	if _, err := WriteCovesProfileRecord(ctx, client, created.DID, time.Now()); err != nil {
		return
	}
	repo, ok := s.userRepo.(CovesProfileRecordRepository)
	if !ok {
		slog.Warn("the Coves profile record was written but the user repository cannot mark it seen",
			slog.String("did", created.DID))
		return
	}
	if err := repo.MarkCovesProfileRecordSeen(ctx, created.DID, time.Now()); err != nil {
		slog.Warn("marking a new account's Coves profile record seen failed", slog.String("did", created.DID))
	}
}

// refuseCommunityName returns HandleNotAvailableError when handle is on this
// instance's domain and a community here holds the name in front of it (see
// WithCommunityNameCheck). Handles on other domains, and services built
// without the check, pass.
func (s *userService) refuseCommunityName(ctx context.Context, handle string) error {
	if s.communityNameTaken == nil {
		return nil
	}
	handle = strings.ToLower(strings.TrimSpace(handle))
	domain := strings.ToLower(strings.Trim(strings.TrimSpace(s.instanceDomain), "."))
	name, onInstance := strings.CutSuffix(handle, "."+domain)
	if domain == "" || !onInstance {
		return nil
	}
	taken, err := s.communityNameTaken(ctx, name)
	if err != nil {
		return fmt.Errorf("check community names: %w", err)
	}
	if taken {
		return &HandleNotAvailableError{Handle: handle}
	}
	return nil
}
