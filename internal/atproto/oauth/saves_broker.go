package oauth

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"Coves/internal/atproto/spaces"
	"Coves/internal/core/saves"

	"github.com/bluesky-social/indigo/atproto/auth/oauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

type SavesDelegationFetch func(context.Context, string, syntax.DID, SavesResourceRequest) (string, error)

func (h *OAuthHandler) CanSignSavesDelegation() bool {
	return h.client.ClientApp.Config.IsConfidential()
}

func (h *OAuthHandler) savesDelegation(ctx context.Context, w SavesGrantWork, fetch SavesDelegationFetch) (spaces.Proof, error) {
	if !h.CanSignSavesDelegation() {
		return spaces.Proof{}, spaces.ErrUnavailable
	}
	var token string
	err := h.withSavesResource(ctx, w, "delegation", "", func(ctx context.Context, host string, send SavesResourceRequest) error {
		var err error
		token, err = fetch(ctx, host, w.OwnerDID, send)
		return err
	})
	if err != nil || token == "" {
		return spaces.Proof{}, spaces.ErrUnavailable
	}
	attestation, err := h.client.ClientApp.Config.NewAtprotoClientAttestation(w.OwnerDID)
	if err != nil || attestation == "" {
		return spaces.Proof{}, spaces.ErrUnavailable
	}
	return spaces.Proof{GrantID: hashSavesSecret(w.GrantSessionID), DelegationToken: token, ClientAttestation: attestation}, nil
}

func (h *OAuthHandler) SavesBrokerCatalogue(ctx context.Context) ([]string, error) {
	if h.saves == nil {
		return nil, spaces.ErrUnavailable
	}
	members, err := h.saves.store.brokerMembers(ctx, h.instanceOrigin(), "")
	if err != nil {
		return nil, spaces.ErrUnavailable
	}
	if h.saves.mode() == savesOff {
		return []string{}, nil
	}
	list := make([]string, 0, len(members))
	for _, m := range members {
		list = append(list, saves.SpaceURI(m.OwnerDID))
	}
	return list, nil
}

func (h *OAuthHandler) AuthorizeSavesSpace(ctx context.Context, space string, excluded []string, fetch SavesDelegationFetch, send func(spaces.Proof) error) error {
	ref, err := syntax.ParseSpaceRef(space)
	if h.saves == nil || err != nil || space != saves.SpaceURI(ref.SpaceAuthority()) {
		return spaces.ErrUnmanaged
	}
	members, err := h.saves.store.brokerMembers(ctx, h.instanceOrigin(), ref.SpaceAuthority())
	if err != nil {
		return spaces.ErrUnavailable
	}
	if len(members) != 1 {
		return spaces.ErrUnmanaged
	}
	w := members[0]
	grants, err := h.saves.store.ListSavesAuthorizations(ctx, w.OwnerDID)
	if err != nil {
		return spaces.ErrUnavailable
	}
	for _, a := range grants {
		if a.Generation != w.Generation || !h.usableSavesGrant(a) || slices.Contains(excluded, hashSavesSecret(a.GrantSessionID)) {
			continue
		}
		w.GrantSessionID = a.GrantSessionID
		proof, err := h.savesDelegation(ctx, w, fetch)
		if err != nil {
			return err
		}
		return h.saves.store.guardReply(ctx, w, func(current SavesAuthorization, data *oauth.ClientSessionData) error {
			if ctx.Err() != nil || grantWork(current) != w || current.State != a.State || !h.usableSavesGrant(current) ||
				!hasSavesCredentials(data) || data.AccountDID != w.OwnerDID || data.SessionID != w.GrantSessionID || !h.grantScopeSatisfied(data) {
				return spaces.ErrNoGrant
			}
			if h.saves.mode() == savesOff {
				return spaces.ErrNoGrant
			}
			return send(proof)
		})
	}
	return spaces.ErrNoGrant
}

// A catalogue traversal and a single-owner request use the same eligibility
// rule. Grant outages are not withdrawals. A retry is not fresh-sync evidence.
const brokerMembership = ` FROM saves_enrollment_fences f JOIN saves_catalogue c
	USING(owner_did,origin,incarnation,generation) WHERE origin=$1 AND ($2='' OR owner_did=$2)
	AND NOT EXISTS (SELECT FROM saves_broker_recovery r WHERE r.origin=f.origin
	AND r.owner_did=f.owner_did AND r.retry_after>clock_timestamp())`

func (s *PostgresSavesAuthorizationStore) brokerMembers(ctx context.Context, origin string, owner syntax.DID) ([]SavesGrantWork, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT owner_did, incarnation, generation`+brokerMembership, origin, owner.String())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var members []SavesGrantWork
	for rows.Next() {
		w := SavesGrantWork{Origin: origin}
		if err := rows.Scan(&w.OwnerDID, &w.Incarnation, &w.Generation); err != nil {
			return nil, err
		}
		members = append(members, w)
	}
	return members, rows.Err()
}

// Lock in withdrawal order, after all network work. Do not let database/sql
// auto-rollback on request cancellation: the SDK writer may still be draining.
// Pool admission and each query remain cancellable. The callback is synchronous
// and the SDK applies its request deadline to the physical write.
func (s *PostgresSavesAuthorizationStore) guardReply(ctx context.Context, w SavesGrantWork, reply func(SavesAuthorization, *oauth.ClientSessionData) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return spaces.ErrUnavailable
	}
	defer func() { _ = conn.Close() }()
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return spaces.ErrUnavailable
	}
	defer func() { _ = tx.Rollback() }()
	return s.withLockedMember(ctx, tx, w, reply)
}

func (s *PostgresSavesAuthorizationStore) withLockedMember(ctx context.Context, tx *sql.Tx, w SavesGrantWork, reply func(SavesAuthorization, *oauth.ClientSessionData) error) error {
	var member bool
	err := tx.QueryRowContext(ctx, `SELECT true`+brokerMembership+` AND incarnation=$3 AND generation=$4 FOR SHARE OF f,c`, w.Origin, w.OwnerDID.String(), w.Incarnation, w.Generation).Scan(&member)
	if errors.Is(err, sql.ErrNoRows) {
		return spaces.ErrUnmanaged
	}
	if err != nil {
		return spaces.ErrUnavailable
	}
	a, err := s.lockActiveGrant(ctx, tx, w.OwnerDID, w.GrantSessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return spaces.ErrNoGrant
	}
	if err != nil {
		return spaces.ErrUnavailable
	}
	var sealed []byte
	err = tx.QueryRowContext(ctx, `SELECT sealed_session FROM saves_grant_sessions WHERE did=$1 AND session_id=$2 FOR SHARE`, w.OwnerDID.String(), w.GrantSessionID).Scan(&sealed)
	var data oauth.ClientSessionData
	if err != nil {
		return spaces.ErrUnavailable
	}
	if id, shared := strings.CutPrefix(w.GrantSessionID, loginGrantPrefix); shared {
		login, err := s.readLogin(ctx, tx, w.OwnerDID, id, true)
		if err != nil {
			return spaces.ErrUnavailable
		}
		data = *login
		data.SessionID = w.GrantSessionID
	} else if s.open(sealed, savesSessionContext(w.OwnerDID, w.GrantSessionID), &data) != nil {
		return spaces.ErrUnavailable
	}
	// The session lock may have waited past verification or login expiry.
	if err := tx.QueryRowContext(ctx, `SELECT clock_timestamp(), (`+liveSavesSession+`) IS NOT TRUE
		FROM saves_authorizations a WHERE state=$1`, a.State).Scan(&a.observedAt, &a.sessionExpired); err != nil {
		return spaces.ErrUnavailable
	}
	return reply(a, &data)
}
