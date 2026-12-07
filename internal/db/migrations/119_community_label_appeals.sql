-- +goose Up
-- An appeal may contest a community's mark as well as the instance's label.
-- community_did names the community whose mark it contests; NULL is an
-- instance appeal. No foreign key: deleting or removing a community must
-- neither cascade into nor be blocked by its appeals.
ALTER TABLE admin_reports ADD COLUMN community_did TEXT;
ALTER TABLE admin_reports ADD CONSTRAINT admin_report_community_appeal CHECK (
    community_did IS NULL OR reason = 'appeal'
);

-- 104's appeal rules hold per authority: one undecided appeal per (subject,
-- authority), and one appeal per (subject, CID, authority) ever. NULLS NOT
-- DISTINCT makes the instance (NULL) one authority.
DROP INDEX admin_reports_open_appeal_per_subject;
CREATE UNIQUE INDEX admin_reports_open_appeal_per_subject ON admin_reports (target_uri, community_did)
    NULLS NOT DISTINCT
    WHERE reason = 'appeal' AND status IN ('open', 'reviewing');

DROP INDEX admin_reports_appeal_per_version;
CREATE UNIQUE INDEX admin_reports_appeal_per_version ON admin_reports (target_uri, subject_cid, community_did)
    NULLS NOT DISTINCT
    WHERE reason = 'appeal';

-- +goose Down
-- Refuse while any community appeal exists: rolling back would merge it into
-- the instance's uniqueness rules and lose the authority it contests. Lock
-- first so no appeal is filed between the check and the drop.
LOCK TABLE admin_reports IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM admin_reports WHERE community_did IS NOT NULL) THEN
        RAISE EXCEPTION 'admin_reports holds community appeals; rolling back 119 would lose the community they contest';
    END IF;
END
$$;
-- +goose StatementEnd
DROP INDEX admin_reports_appeal_per_version;
CREATE UNIQUE INDEX admin_reports_appeal_per_version ON admin_reports (target_uri, subject_cid)
    WHERE reason = 'appeal';

DROP INDEX admin_reports_open_appeal_per_subject;
CREATE UNIQUE INDEX admin_reports_open_appeal_per_subject ON admin_reports (target_uri)
    WHERE reason = 'appeal' AND status IN ('open', 'reviewing');

ALTER TABLE admin_reports DROP CONSTRAINT admin_report_community_appeal;
ALTER TABLE admin_reports DROP COLUMN community_did;
