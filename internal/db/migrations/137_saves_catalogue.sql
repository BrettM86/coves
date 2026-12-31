-- +goose Up
-- The Space URI is deterministic; persist only enrollment membership.
-- Generation changes hide a retired row until erasure; account deletion
-- removes the fence and all of its generations immediately.
CREATE TABLE saves_catalogue (
    owner_did TEXT NOT NULL,
    origin TEXT NOT NULL,
    incarnation UUID NOT NULL,
    generation BIGINT NOT NULL,
    PRIMARY KEY (owner_did, origin, incarnation, generation),
    FOREIGN KEY (owner_did, origin) REFERENCES saves_enrollment_fences ON DELETE CASCADE
);

-- +goose Down
DROP TABLE saves_catalogue;
