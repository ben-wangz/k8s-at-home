package dbstate

import (
	"context"
	"fmt"
	"strings"
)

type MetricGroup struct {
	Labels []string
	Count  int64
	Weight int64
}

// MetricGroups reduces durable state in one statement per family. Only fixed field names enter SQL.
func (s *Store) MetricGroups(ctx context.Context, family string) ([]MetricGroup, error) {
	var prefix string
	var fields []string
	switch family {
	case "tasks":
		prefix = "tasks/state/"
		fields = []string{"status", "authority", "kind", "phase", "waitReason", "cancelRequested", "cancelPhase", "recoveryReason", "errorClass"}
	case "intents":
		prefix = "solidification/blobs/intents/"
		fields = []string{"state"}
	case "protection":
		prefix = "system/solidification/sessions/"
		fields = []string{"state", "uncertainRemoteResult", "recoveryReason", "mayContainUnanchored"}
	default:
		return nil, fmt.Errorf("unknown metric family %q", family)
	}
	groupBy := make([]string, len(fields))
	for i, field := range fields {
		groupBy[i] = s.metricField("body", field)
	}
	// Recovery reasons are diagnostic text and should only contribute a boolean dimension.
	for i, field := range fields {
		if field == "recoveryReason" {
			groupBy[i] = "CASE WHEN " + groupBy[i] + " = '' THEN '' ELSE 'present' END"
		}
	}
	weight := "0"
	if family == "tasks" {
		weight = "SUM(CAST(COALESCE(NULLIF(" + s.metricField("body", "retryCount") + ", ''), '0') AS BIGINT))"
	}
	columns := strings.Join(groupBy, ", ")
	query := "SELECT " + columns + ", COUNT(*), " + weight + " FROM registry_hub_state_objects WHERE key >= ? AND key < ?"
	args := []any{[]byte(prefix), prefixUpperBound(prefix)}
	if family == "protection" {
		query += " AND " + s.metricSessionMembership()
		args = append(args, []byte("system/gc/state.json"))
	}
	rows, err := s.db.WithContext(ctx).Raw(query+" GROUP BY "+columns, args...).Rows()
	if err != nil {
		return nil, databaseError(ctx, err, false)
	}
	defer rows.Close()
	var result []MetricGroup
	for rows.Next() {
		group := MetricGroup{Labels: make([]string, len(fields))}
		destinations := make([]any, len(fields), len(fields)+2)
		for i := range group.Labels {
			destinations[i] = &group.Labels[i]
		}
		if err := rows.Scan(append(destinations, &group.Count, &group.Weight)...); err != nil {
			return nil, databaseError(ctx, err, false)
		}
		result = append(result, group)
	}
	return result, databaseError(ctx, rows.Err(), false)
}

func (s *Store) metricField(column, field string) string {
	if s.db.Dialector.Name() == "postgres" {
		return "COALESCE(convert_from(" + column + ", 'UTF8')::jsonb ->> '" + field + "', '')"
	}
	return "COALESCE(CAST(json_extract(CAST(" + column + " AS TEXT), '$." + field + "') AS TEXT), '')"
}

func (s *Store) metricSessionMembership() string {
	var membership string
	if s.db.Dialector.Name() == "postgres" {
		membership = "SELECT jsonb_array_elements_text(convert_from(g.body, 'UTF8')::jsonb -> 'sessionIDs') FROM registry_hub_state_objects g WHERE g.key = ?"
	} else {
		membership = "SELECT member.value FROM registry_hub_state_objects g, json_each(CAST(g.body AS TEXT), '$.sessionIDs') member WHERE g.key = ?"
	}
	return s.metricField("body", "id") + " IN (" + membership + ")"
}
