-- +goose Up
-- Indexed social.coves.community.hosting records: host_did's repo holds a
-- record keyed by community_did, naming that community. A community profile
-- is indexed only when its hostedBy has such a record for it.
CREATE TABLE community_hosting_records (
    host_did TEXT NOT NULL,
    community_did TEXT NOT NULL,
    record_uri TEXT NOT NULL,
    -- NULL for rows seeded below, before the record's commit was seen.
    record_cid TEXT,
    indexed_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (host_did, community_did)
);

CREATE INDEX community_hosting_records_community_did ON community_hosting_records (community_did);

-- The communities this instance holds credentials for are the ones it hosts;
-- the server repo publishes a hosting record for each did:plc among them.
INSERT INTO community_hosting_records (host_did, community_did, record_uri)
SELECT hosted_by_did, did, 'at://' || hosted_by_did || '/social.coves.community.hosting/' || did
FROM communities
WHERE pds_refresh_token_encrypted IS NOT NULL
  AND hosted_by_did IS NOT NULL
  AND did LIKE 'did:plc:%'
ON CONFLICT DO NOTHING;

-- +goose Down
DROP TABLE community_hosting_records;
