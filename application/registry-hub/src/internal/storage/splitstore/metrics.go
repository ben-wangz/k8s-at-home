package splitstore

import (
	"context"
	"strings"
	"time"

	"registry-hub/internal/storage/dbstate"
)

type CacheMetricStats struct {
	Objects, Bytes, Staging, Orphans, CleanupPending int64
}

func (s *Store) MetricGroups(ctx context.Context, family string) ([]dbstate.MetricGroup, error) {
	return s.state.MetricGroups(ctx, family)
}

// CacheMetricTotals joins SQL metadata groups with payload listings; blob bytes never reside in SQL.
func (s *Store) CacheMetricTotals(ctx context.Context, orphanBefore time.Time) (CacheMetricStats, error) {
	const prefix = "cache/objects/"
	type identityStats struct {
		dbstate.CacheMetricGroup
		dataSize int64
		hasData  bool
	}
	groups, err := s.state.CacheMetricGroups(ctx)
	if err != nil {
		return CacheMetricStats{}, err
	}
	byIdentity := make(map[string]identityStats, len(groups))
	for _, group := range groups {
		byIdentity[group.Identity] = identityStats{CacheMetricGroup: group}
	}
	for token := ""; ; {
		entries, next, err := s.payload.List(ctx, prefix, token, 1000)
		if err != nil {
			return CacheMetricStats{}, err
		}
		for _, entry := range entries {
			identity, object, ok := strings.Cut(strings.TrimPrefix(entry.Key, prefix), "/")
			if !ok || identity == "" || !IsPayload(entry.Key) {
				continue
			}
			value := byIdentity[identity]
			value.Modified = max(value.Modified, entry.ModTime)
			if object == "data" {
				value.hasData, value.dataSize = true, entry.Size
			}
			byIdentity[identity] = value
		}
		if next == "" {
			break
		}
		token = next
	}
	var totals CacheMetricStats
	for _, value := range byIdentity {
		switch {
		case value.Committed && value.hasData:
			totals.Objects++
			totals.Bytes += value.dataSize
			if value.Cleanup {
				totals.CleanupPending++
			}
		case !value.Committed:
			if value.Modified != 0 && value.Modified <= orphanBefore.UnixNano() {
				totals.Orphans++
			} else {
				totals.Staging++
			}
		}
	}
	return totals, nil
}
