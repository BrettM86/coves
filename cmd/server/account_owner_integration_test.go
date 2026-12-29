//go:build integration

package main

import (
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/lib/pq/pqerror"
	"github.com/stretchr/testify/require"

	"Coves/tests/testkit"
)

func TestAccountOwnerStartup(t *testing.T) {
	for _, fault := range []string{"clean", "omit", "diverge", "marked", "invent_proof"} {
		t.Run(fault, func(t *testing.T) {
			ctx := t.Context()
			db, cfg := schemaVersionDatabase(t)
			testkit.MigrateDownTo(t, db, 125)
			_, err := db.ExecContext(ctx, `INSERT INTO users(did,handle,pds_url,index_source,terms_version,terms_accepted_at) VALUES
   ('did:plc:native','one.native.test','https://native.test/path','account','v1',now()),
   ('did:plc:candidate','two.bridge.test','https://bridge.test','author_hydration',NULL,NULL),
   ('did:plc:marked','three.bridge.test','https://bridge.test','account',NULL,NULL);
   INSERT INTO deleted_accounts(did) VALUES ('did:plc:marked'),('did:plc:gone');
   INSERT INTO jetstream_record_revs(record_uri,rev) VALUES ('at://did:plc:gone/social.coves.actor.profile/self','3lzzzzzzzzzzz');
   INSERT INTO users(did,handle,pds_url) SELECT 'did:plc:seed'||n,'seed'||n||'.native.test','https://native.test' FROM generate_series(1,5000) n;
   ANALYZE users`)
			require.NoError(t, err)
			// Compare predecessor columns only. Migration 133 adds origin_bot;
			// check its initial value separately after successful startup.
			snapshot := func() string {
				var result string
				require.NoError(t, db.QueryRowContext(ctx, `SELECT jsonb_build_array(
     (SELECT jsonb_agg(to_jsonb(u) - 'origin_bot' ORDER BY did) FROM users u), (SELECT jsonb_agg(d ORDER BY did) FROM deleted_accounts d),
     (SELECT jsonb_agg(r ORDER BY record_uri) FROM jetstream_record_revs r),
     (SELECT jsonb_agg(indexdef ORDER BY indexname) FROM pg_indexes WHERE tablename='users'))::text`).Scan(&result))
				return result
			}
			before := snapshot()
			if fault != "clean" {
				// Corrupt the inserted data, not the transaction. The migration itself must reject it.
				_, err = db.ExecContext(ctx, `CREATE FUNCTION distort_seed() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
     IF NEW.did='did:plc:candidate' THEN
      CASE current_setting('test.seed_fault')
       WHEN 'omit' THEN RETURN NULL;
       WHEN 'diverge' THEN NEW.handle:='other.bridge.test';
       WHEN 'marked' THEN INSERT INTO account_identities(did,handle,pds_url)
        SELECT did,handle,pds_url FROM users WHERE did='did:plc:marked';
       WHEN 'invent_proof' THEN NEW.paired:=true;
      END CASE;
     END IF; RETURN NEW; END $$;
     CREATE FUNCTION attach_fault() RETURNS event_trigger LANGUAGE plpgsql AS $$ BEGIN
      IF EXISTS (SELECT FROM pg_event_trigger_ddl_commands() WHERE objid=to_regclass('public.account_identities')) THEN
       CREATE TRIGGER distort BEFORE INSERT ON account_identities FOR EACH ROW EXECUTE FUNCTION distort_seed();
      END IF; END $$;
     CREATE EVENT TRIGGER seed_fault ON ddl_command_end WHEN TAG IN ('CREATE TABLE') EXECUTE FUNCTION attach_fault()`)
				require.NoError(t, err)
				cfg.URL += "&options=-ctest.seed_fault=" + fault
			}
			start := time.Now()
			err = runMigrations(ctx, cfg, schemaVersionCipher(t), false)
			t.Logf("startup including Goose: %s", time.Since(start))
			if fault != "clean" {
				var failure *pq.Error
				require.ErrorAs(t, err, &failure, "expected account_identities migration assertion")
				require.Equal(t, pqerror.Code("P0001"), failure.Code, "%v", err)
				require.Equal(t, int64(125), schemaVersionHighestApplied(t, db))
				require.False(t, schemaVersionTableExists(t, db, "account_identities"))
			} else {
				require.NoError(t, err)
				var total, unique, matching int
				require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*),count(DISTINCT i.did),count(*) FILTER (WHERE i.handle=u.handle AND i.pds_url=u.pds_url AND NOT i.paired AND i.version IS NOT NULL AND d.did IS NULL)
     FROM account_identities i LEFT JOIN users u USING(did) LEFT JOIN deleted_accounts d USING(did)`).Scan(&total, &unique, &matching))
				require.Equal(t, []int{5002, 5002, 5002}, []int{total, unique, matching})
				var bots int
				require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE origin_bot IS NOT FALSE`).Scan(&bots))
				require.Zero(t, bots)
			}
			require.True(t, before == snapshot(), "predecessor data and user indexes must survive")
		})
	}
}
