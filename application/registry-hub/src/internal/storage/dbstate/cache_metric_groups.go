package dbstate

import (
	"context"
)

type CacheMetricGroup struct {
	Identity  string
	Modified  int64
	Committed bool
	Cleanup   bool
}

func (s *Store) CacheMetricGroups(ctx context.Context) ([]CacheMetricGroup, error) {
	const prefix = "cache/objects/"
	keyText := "CAST(key AS TEXT)"
	identity := "substr(key_text, 15, instr(substr(key_text, 15), '/') - 1)"
	markerKey := "CAST(replace(r.key_text, '/representations/', '/complete/') AS BLOB)"
	if s.db.Dialector.Name() == "postgres" {
		keyText = "convert_from(key, 'UTF8')"
		identity = "split_part(key_text, '/', 3)"
		markerKey = "convert_to(replace(r.key_text, '/representations/', '/complete/'), 'UTF8')"
	}
	state := s.metricField("body", "state")
	query := `WITH cache_rows AS (
		SELECT ` + keyText + ` AS key_text, mod_time, body
		FROM registry_hub_state_objects WHERE key >= ? AND key < ?
	), cache_objects AS (
		SELECT ` + identity + ` AS identity, mod_time,
			CASE WHEN key_text LIKE '%/representations/%.json' AND EXISTS (
				SELECT 1 FROM registry_hub_state_objects marker WHERE marker.key = ` + markerKey + `
			) THEN ` + state + ` ELSE '' END AS state
		FROM cache_rows r
	)
	SELECT identity, MAX(mod_time), MAX(CASE WHEN state IN ('complete', 'cleanup_pending') THEN 1 ELSE 0 END),
		MAX(CASE WHEN state = 'cleanup_pending' THEN 1 ELSE 0 END)
	FROM cache_objects WHERE identity <> '' GROUP BY identity`
	rows, err := s.db.WithContext(ctx).Raw(query, []byte(prefix), prefixUpperBound(prefix)).Rows()
	if err != nil {
		return nil, databaseError(ctx, err, false)
	}
	defer rows.Close()
	var groups []CacheMetricGroup
	for rows.Next() {
		var group CacheMetricGroup
		var committed, cleanup int
		if err := rows.Scan(&group.Identity, &group.Modified, &committed, &cleanup); err != nil {
			return nil, databaseError(ctx, err, false)
		}
		group.Committed, group.Cleanup = committed != 0, cleanup != 0
		groups = append(groups, group)
	}
	return groups, databaseError(ctx, rows.Err(), false)
}
