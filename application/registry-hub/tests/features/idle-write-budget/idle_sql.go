package idlewritebudget

import (
	"context"
	"strings"
)

// Sequences count writes and queue state transitions, including repeated changes
// to the same key. They add no DML or changed rows to the sampled database.
const installIdleCounters = `
CREATE EXTENSION IF NOT EXISTS pg_stat_statements;
CREATE SCHEMA IF NOT EXISTS rh_test_idle;
CREATE SEQUENCE IF NOT EXISTS rh_test_idle.batch;
CREATE SEQUENCE IF NOT EXISTS rh_test_idle.legacy;
CREATE SEQUENCE IF NOT EXISTS rh_test_idle.starts;
CREATE SEQUENCE IF NOT EXISTS rh_test_idle.finishes;
CREATE OR REPLACE FUNCTION rh_test_idle.observe() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $fn$
DECLARE
 obj_key text;
 prev_state text;
 next_state text;
BEGIN
 obj_key := convert_from(CASE WHEN TG_OP = 'DELETE' THEN OLD.key ELSE NEW.key END,'UTF8');
 IF obj_key = 'background/v1/queue-checkpoints/batch-v1.json' THEN
   PERFORM nextval('rh_test_idle.batch');
 ELSIF obj_key LIKE 'background/v1/queue-checkpoints/%' THEN
   PERFORM nextval('rh_test_idle.legacy');
 ELSIF obj_key LIKE 'background/v1/jobs/%' THEN
   IF TG_OP <> 'INSERT' THEN prev_state := convert_from(OLD.body,'UTF8')::jsonb->>'state'; END IF;
   IF TG_OP <> 'DELETE' THEN next_state := convert_from(NEW.body,'UTF8')::jsonb->>'state'; END IF;
   IF next_state = 'running' AND prev_state IS DISTINCT FROM 'running' THEN PERFORM nextval('rh_test_idle.starts'); END IF;
   IF prev_state = 'running' AND next_state IS DISTINCT FROM 'running' THEN PERFORM nextval('rh_test_idle.finishes'); END IF;
 END IF;
 RETURN NULL;
END $fn$;
BEGIN;
DROP TRIGGER IF EXISTS rh_test_idle_observe ON registry_hub_state_objects;
CREATE TRIGGER rh_test_idle_observe AFTER INSERT OR UPDATE OR DELETE ON registry_hub_state_objects FOR EACH ROW EXECUTE FUNCTION rh_test_idle.observe();
COMMIT;
`

const removeIdleCounters = `DROP TRIGGER IF EXISTS rh_test_idle_observe ON registry_hub_state_objects; DROP SCHEMA IF EXISTS rh_test_idle CASCADE;`

const idleSnapshotSQL = `
SELECT json_build_object(
 'at', clock_timestamp(), 'statsReset', d.stats_reset, 'startup', pg_postmaster_start_time(),
 'walReset', w.stats_reset, 'statementsReset', (SELECT stats_reset FROM pg_stat_statements_info),
 'rows', d.tup_inserted+d.tup_updated+d.tup_deleted, 'commits', d.xact_commit,
 'wal', w.wal_bytes, 'timed', c.__TIMED__, 'requested', c.__REQUESTED__, 'checkpointReset', c.stats_reset,
 'dml', (SELECT COALESCE(sum(calls),0) FROM pg_stat_statements WHERE dbid=d.datid AND toplevel AND query ~* '^[[:space:]]*(INSERT|UPDATE|DELETE|MERGE)[[:space:]]'),
 'batch', (SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM rh_test_idle.batch),
 'legacy', (SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM rh_test_idle.legacy),
 'starts', (SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM rh_test_idle.starts),
 'finishes', (SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM rh_test_idle.finishes)
) FROM pg_stat_database d CROSS JOIN pg_stat_wal w CROSS JOIN __CHECKPOINTER__ c WHERE d.datname=current_database();`

const idleStateSQL = `
WITH state AS (SELECT convert_from(key,'UTF8') AS key FROM registry_hub_state_objects)
SELECT json_build_object(
 'tasks', count(*) FILTER (WHERE key LIKE 'tasks/state/%'),
 'jobs', count(*) FILTER (WHERE key LIKE 'background/v1/jobs/%' AND key !~ '^background/v1/jobs/[^/]*cleanup[^/]*/'),
 'cleanupPending', (SELECT count(*) FROM registry_hub_state_objects WHERE key >= convert_to('background/v1/jobs/','UTF8') AND key < convert_to('background/v1/jobs0','UTF8') AND split_part(convert_from(key,'UTF8'),'/',4) LIKE '%cleanup%' AND convert_from(body,'UTF8')::jsonb->>'state' IN ('pending','retry_wait','waiting_dependency')),
 'runningJobs', (SELECT count(*) FROM registry_hub_state_objects WHERE key >= convert_to('background/v1/jobs/','UTF8') AND key < convert_to('background/v1/jobs0','UTF8') AND convert_from(body,'UTF8')::jsonb->>'state' = 'running'),
 'sessions', count(*) FILTER (WHERE key LIKE 'system/solidification/sessions/%' OR key LIKE 'uploads/sessions/%' OR key LIKE 'downloads/v1/%/state.json')
) FROM state;`

const xminSQL = `SELECT COALESCE(json_object_agg(convert_from(key,'UTF8'), xmin::text),'{}') FROM registry_hub_state_objects;`

type idleReader struct {
	postgres
	snapshotSQL string
}

func newIdleReader(ctx context.Context, pg postgres) (idleReader, error) {
	version, err := pg.sql(ctx, `SELECT to_regclass('pg_stat_checkpointer') IS NOT NULL;`)
	if err != nil {
		return idleReader{}, err
	}
	fields := []string{"__CHECKPOINTER__", "pg_stat_bgwriter", "__TIMED__", "checkpoints_timed", "__REQUESTED__", "checkpoints_req"}
	if version == "t" {
		fields = []string{"__CHECKPOINTER__", "pg_stat_checkpointer", "__TIMED__", "num_timed", "__REQUESTED__", "num_requested"}
	}
	return idleReader{pg, strings.NewReplacer(fields...).Replace(idleSnapshotSQL)}, nil
}
