-- +goose Up
-- title_not_empty and description_not_empty (030) used LENGTH(TRIM(col)), and
-- one-argument TRIM strips only U+0020, so a title of tabs or newlines passed.
-- The SQL definition of blank below is meant to match Go's strings.TrimSpace
-- (the unicode.IsSpace set) used by internal/core/communitysuggestions/suggestion.go,
-- and must change with it. The character list is:
-- U+0009-U+000D, U+0020, U+0085, U+00A0, U+1680, U+2000-U+200A, U+2028,
-- U+2029, U+202F, U+205F, U+3000.
-- Constraint names are unchanged because the repository maps errors by name.
--
-- The constraints are validated against existing rows. No row is deleted or
-- rewritten: a pre-existing row whose title or description is blank under the
-- new set makes this migration fail loudly. Before deploying, run this
-- read-only count in production; it must return 0:
--   SELECT count(*) FROM community_suggestions
--   WHERE LENGTH(btrim(title, E'\u0009\u000A\u000B\u000C\u000D\u0020\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000')) = 0
--      OR LENGTH(btrim(description, E'\u0009\u000A\u000B\u000C\u000D\u0020\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000')) = 0;
ALTER TABLE community_suggestions DROP CONSTRAINT title_not_empty;
ALTER TABLE community_suggestions DROP CONSTRAINT description_not_empty;

ALTER TABLE community_suggestions ADD CONSTRAINT title_not_empty CHECK (
    LENGTH(btrim(title, E'\u0009\u000A\u000B\u000C\u000D\u0020\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000')) > 0
);
ALTER TABLE community_suggestions ADD CONSTRAINT description_not_empty CHECK (
    LENGTH(btrim(description, E'\u0009\u000A\u000B\u000C\u000D\u0020\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000')) > 0
);

-- +goose Down
ALTER TABLE community_suggestions DROP CONSTRAINT title_not_empty;
ALTER TABLE community_suggestions DROP CONSTRAINT description_not_empty;
ALTER TABLE community_suggestions ADD CONSTRAINT title_not_empty CHECK (LENGTH(TRIM(title)) > 0);
ALTER TABLE community_suggestions ADD CONSTRAINT description_not_empty CHECK (LENGTH(TRIM(description)) > 0);
