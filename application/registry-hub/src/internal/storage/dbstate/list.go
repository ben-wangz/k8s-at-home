package dbstate

import (
	"context"

	"gorm.io/gorm/clause"
	"registry-hub/internal/storage"
)

func (s *Store) List(ctx context.Context, prefix, token string, limit int) ([]storage.Entry, string, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	entries, err := s.ListAfter(ctx, prefix, token, limit+1)
	if err != nil || len(entries) <= limit {
		return entries, "", err
	}
	return entries[:limit], entries[limit-1].Key, nil
}

func (s *Store) ListMetadata(ctx context.Context, prefix, token string, limit int) ([]storage.Entry, string, error) {
	return s.List(ctx, prefix, token, limit)
}

func (s *Store) ListAfter(ctx context.Context, prefix, after string, limit int) ([]storage.Entry, error) {
	return s.list(ctx, prefix, after, false, limit)
}

func (s *Store) ListFrom(ctx context.Context, prefix, from string, limit int) ([]storage.Entry, error) {
	return s.list(ctx, prefix, from, true, limit)
}

func (s *Store) list(ctx context.Context, prefix, start string, inclusive bool, limit int) ([]storage.Entry, error) {
	query := s.db.WithContext(ctx).Select(entryColumns).
		Order(clause.OrderByColumn{Column: clause.Column{Name: "key"}}).Limit(limit)
	if inclusive || start < prefix {
		query = query.Where(clause.Gte{Column: "key", Value: []byte(max(prefix, start))})
	} else if start != "" {
		query = query.Where(clause.Gt{Column: "key", Value: []byte(start)})
	}
	if upper := prefixUpperBound(prefix); upper != nil {
		query = query.Where(clause.Lt{Column: "key", Value: upper})
	}
	var records []record
	if err := query.Find(&records).Error; err != nil {
		return nil, databaseError(ctx, err, false)
	}
	entries := make([]storage.Entry, 0, len(records))
	for _, row := range records {
		entries = append(entries, row.entry())
	}
	return entries, nil
}

func prefixUpperBound(prefix string) []byte {
	upper := []byte(prefix)
	for i := len(upper) - 1; i >= 0; i-- {
		if upper[i] != 255 {
			upper[i]++
			return upper[:i+1]
		}
	}
	return nil
}
