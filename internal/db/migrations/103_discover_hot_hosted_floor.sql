-- +goose Up
-- Discover Hot hosted floor: each candidate's hosted flags are frozen at
-- snapshot build, and each checkpoint carries the emissions since the last
-- hosted post. Rows written before this migration read as not hosted and 0.
ALTER TABLE discover_hot_candidates
    ADD COLUMN hosted BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN hosted_floor_eligible BOOLEAN NOT NULL DEFAULT false,
    ADD CONSTRAINT ck_discover_hot_candidate_floor_eligible_hosted
        CHECK (NOT hosted_floor_eligible OR hosted);

-- The counter's upper bound (interval - 1) is enforced by the selector's
-- clamp, not by this CHECK.
ALTER TABLE discover_hot_checkpoints
    ADD COLUMN posts_since_hosted INTEGER NOT NULL DEFAULT 0
        CONSTRAINT ck_discover_hot_checkpoint_posts_since_hosted
        CHECK (posts_since_hosted >= 0);

-- +goose Down
ALTER TABLE discover_hot_checkpoints DROP COLUMN IF EXISTS posts_since_hosted;
ALTER TABLE discover_hot_candidates
    DROP CONSTRAINT IF EXISTS ck_discover_hot_candidate_floor_eligible_hosted,
    DROP COLUMN IF EXISTS hosted_floor_eligible,
    DROP COLUMN IF EXISTS hosted;
