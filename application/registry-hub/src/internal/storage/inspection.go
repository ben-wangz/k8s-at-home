package storage

import "context"

type stateListingKey struct{}

func WithStateListing(ctx context.Context) context.Context {
	return context.WithValue(ctx, stateListingKey{}, true)
}

func StateListing(ctx context.Context) bool {
	stateOnly, _ := ctx.Value(stateListingKey{}).(bool)
	return stateOnly
}

type Fingerprinter interface {
	Fingerprint(context.Context, string) (Entry, string, error)
}

func Fingerprint(ctx context.Context, store Store, key string) (string, error) {
	if source, ok := store.(Fingerprinter); ok {
		_, fingerprint, err := source.Fingerprint(ctx, key)
		return fingerprint, err
	}
	return "", nil
}

func Scan(ctx context.Context, store Store, prefix, token string, limit int) ([]Entry, string, error) {
	if source, ok := store.(interface {
		ListMetadata(context.Context, string, string, int) ([]Entry, string, error)
	}); ok {
		return source.ListMetadata(ctx, prefix, token, limit)
	}
	return store.List(ctx, prefix, token, limit)
}

// ScanAfter returns up to limit entries whose keys sort after the supplied key.
func ScanAfter(ctx context.Context, store Store, prefix, after string, limit int) ([]Entry, error) {
	if limit <= 0 {
		return nil, nil
	}
	if source, ok := store.(interface {
		ListAfter(context.Context, string, string, int) ([]Entry, error)
	}); ok {
		return source.ListAfter(ctx, prefix, after, limit)
	}
	var entries []Entry
	token := ""
	for {
		page, next, err := Scan(ctx, store, prefix, token, limit)
		if err != nil {
			return nil, err
		}
		for _, entry := range page {
			if entry.Key > after {
				entries = append(entries, entry)
				if len(entries) == limit {
					return entries, nil
				}
			}
		}
		if next == "" {
			return entries, nil
		}
		if next == token {
			return nil, ErrUnavailable
		}
		token = next
	}
}
