-- +goose Up
-- An automatic nsfw label records the classification result it came from:
-- the classification_results row id, the model that scored it and the policy
-- version. The three are set together, only on a label action the instance
-- took on its own behalf (actor = authority), and unset on every other action.
-- No foreign key: the action outlives the result row. Existing rows keep NULL.
ALTER TABLE moderation_actions
    ADD COLUMN classification_result_id BIGINT,
    ADD COLUMN classification_model_id TEXT,
    ADD COLUMN classification_policy_version TEXT;
ALTER TABLE moderation_actions ADD CONSTRAINT moderation_action_automatic CHECK (
    (classification_result_id IS NULL
        AND classification_model_id IS NULL
        AND classification_policy_version IS NULL)
    OR (classification_result_id IS NOT NULL
        AND classification_model_id IS NOT NULL
        AND classification_policy_version IS NOT NULL
        AND action = 'label'
        AND actor_did = authority_did)
);

-- The label transaction looks up a result's automatic actions by result id
-- to label each result and CID at most once, past idempotency expiry.
CREATE INDEX moderation_actions_classification_result_idx
    ON moderation_actions (classification_result_id)
    WHERE classification_result_id IS NOT NULL;

-- +goose Down
DROP INDEX moderation_actions_classification_result_idx;
ALTER TABLE moderation_actions DROP CONSTRAINT moderation_action_automatic;
ALTER TABLE moderation_actions
    DROP COLUMN classification_result_id,
    DROP COLUMN classification_model_id,
    DROP COLUMN classification_policy_version;
