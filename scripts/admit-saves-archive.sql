-- First installation only. Run with psql -1 ON_ERROR_STOP against a fresh archive.
LOCK TABLE public.saves_stream_checkpoints, public.saves_archive_admissions IN EXCLUSIVE MODE;
DO $$
DECLARE relation regclass; populated boolean;
BEGIN
    FOR relation IN SELECT oid FROM pg_class WHERE relnamespace='public'::regnamespace
        AND relkind='r' AND starts_with(relname,'saves_') LOOP
        EXECUTE format('SELECT EXISTS (SELECT FROM %s)', relation) INTO populated;
        IF populated THEN RAISE EXCEPTION 'Not a fresh Saves installation'; END IF;
    END LOOP;
END $$;
INSERT INTO public.saves_stream_checkpoints(origin, archive_id, cursor)
VALUES ('https://coves.social', :'archive_id', 0);
UPDATE public.saves_archive_admissions SET backfill_verified=true
WHERE origin='https://coves.social' AND archive_id=:'archive_id' RETURNING backfill_verified \gset
