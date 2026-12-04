-- +goose Up
-- Whether the user sees the first-sign-in flow. Rows that exist before this
-- migration read false through the ADD COLUMN default, a metadata-only change
-- that writes no row; the default then switches to true so rows inserted
-- later are eligible.
ALTER TABLE users ADD COLUMN first_sign_in_eligible BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE users ALTER COLUMN first_sign_in_eligible SET DEFAULT true;

-- When the user completed or skipped the first-sign-in flow. NULL means it
-- may still be shown. Private UI state: no profile view exposes it.
ALTER TABLE users ADD COLUMN first_sign_in_completed_at TIMESTAMPTZ NULL;

-- +goose Down
ALTER TABLE users DROP COLUMN first_sign_in_completed_at;
ALTER TABLE users DROP COLUMN first_sign_in_eligible;
