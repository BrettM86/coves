-- +goose Up
-- Stop old writers before startup. Never infer joint verification from two
-- projections that could previously be written independently.
CREATE SEQUENCE account_identity_versions;
-- A reinstatement can clear the marker before a successful lookup. Fence
-- even an absent -> erased -> absent transition without retaining evidence.
CREATE TABLE account_reinstatements (
    did text PRIMARY KEY,
    lifetime bigint NOT NULL DEFAULT nextval('account_identity_versions')
);
CREATE TABLE account_identities (
    did text PRIMARY KEY,
    handle text NOT NULL,
    pds_url text NOT NULL,
    paired boolean NOT NULL DEFAULT false,
    version bigint NOT NULL DEFAULT nextval('account_identity_versions')
);

INSERT INTO account_identities (did, handle, pds_url)
SELECT did, handle, pds_url FROM users u
WHERE NOT EXISTS (SELECT FROM deleted_accounts d WHERE d.did = u.did);

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (
        SELECT FROM (SELECT did, handle, pds_url FROM users u
                     WHERE NOT EXISTS (SELECT FROM deleted_accounts d WHERE d.did = u.did)) live
        FULL JOIN account_identities i USING (did)
        WHERE live.did IS NULL OR i.did IS NULL OR i.paired
           OR live.handle IS DISTINCT FROM i.handle OR live.pds_url IS DISTINCT FROM i.pds_url
    ) THEN
        RAISE EXCEPTION 'invalid live account identity seed';
    END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
-- Disposable predecessor fixtures only. Real installations roll forward.
DROP TABLE account_identities;
DROP TABLE account_reinstatements;
DROP SEQUENCE account_identity_versions;
