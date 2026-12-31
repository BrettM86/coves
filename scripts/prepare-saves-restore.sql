-- Offline only, psql -1 ON_ERROR_STOP. Keep active families and replay fences.
UPDATE public.saves_archive_admissions SET backfill_verified=false;
DELETE FROM public.oauth_requests; -- cascades to saves_login_requests
DELETE FROM public.oauth_mobile_codes;
DELETE FROM public.saves_auth_requests;
-- Keep evidence for the abandoned-enrollment sweep, never the pending grant.
WITH retired AS (
    UPDATE public.saves_authorizations SET phase='retired', action='', sealed_subject=NULL,
        client_binding='', redemption_hash='', updated_at=now(), expires_at=least(expires_at,now())
    WHERE phase IN ('pending','exchanging','candidate')
    RETURNING owner_did, state, grant_session_id
)
DELETE FROM public.saves_grant_sessions g USING retired r
WHERE g.did=r.owner_did AND g.session_id IN (r.state,r.grant_session_id);
UPDATE public.saves_login_sessions SET sealed_offer=NULL WHERE sealed_offer IS NOT NULL;

-- The first startup marker must sort after all reconciled verification evidence.
SELECT setval('public.saves_verification_order', greatest(
    (SELECT last_value FROM public.saves_verification_order),
    (SELECT max(verification) FROM public.saves_authorizations),
    (SELECT max(verified) FROM public.saves_stream_recovery)));
