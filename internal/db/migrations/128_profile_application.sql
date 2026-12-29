-- +goose Up
-- Absence means no recorded application since cutover. Legacy fields (including
-- explicit empty strings) and revision bounds remain independent evidence.
-- Neither getRecord nor a local edit supplies a repository revision.
CREATE TABLE profile_applications (
    did text PRIMARY KEY REFERENCES users(did) ON DELETE CASCADE,
    source text NOT NULL
);

-- +goose Down
-- Disposable predecessor fixtures only.
DROP TABLE profile_applications;
