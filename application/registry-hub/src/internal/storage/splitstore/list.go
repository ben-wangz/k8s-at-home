package splitstore

import (
	"context"
	"encoding/base64"
	"errors"
	"slices"
	"strings"

	"registry-hub/internal/storage"
)

const tokenPrefix = "db-key:"
const payloadTokenPrefix = "payload-page:"

func (s *Store) List(ctx context.Context, prefix, token string, limit int) ([]storage.Entry, string, error) {
	entries, next, err := s.ListMetadata(ctx, prefix, token, limit)
	if err != nil {
		return nil, "", err
	}
	versioned := entries[:0]
	for _, entry := range entries {
		if entry.Version == "" {
			entry, err = s.payload.Head(ctx, entry.Key)
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, "", err
			}
		}
		versioned = append(versioned, entry)
	}
	return versioned, next, nil
}

func (s *Store) ListMetadata(ctx context.Context, prefix, token string, limit int) ([]storage.Entry, string, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	entries, next, err := s.listPage(ctx, prefix, token, limit)
	if err == nil && next != "" && next == token {
		return nil, "", storage.ErrUnavailable
	}
	return entries, next, err
}

func (s *Store) listPage(ctx context.Context, prefix, token string, limit int) ([]storage.Entry, string, error) {
	if encoded, ok := strings.CutPrefix(token, payloadTokenPrefix); ok {
		after, continuation, err := decodePayloadPageToken(encoded)
		if err != nil {
			return nil, "", err
		}
		return s.listMixedPage(ctx, prefix, after, continuation, limit)
	}
	var after string
	var legacyPage []storage.Entry
	var legacyNext string
	decoded, encoded := strings.CutPrefix(token, tokenPrefix)
	switch {
	case encoded || !s.legacyTokens || token == "":
		after = decoded
	default:
		var err error
		legacyPage, legacyNext, err = storage.Scan(ctx, s.payload, prefix, token, limit)
		if err != nil || len(legacyPage) == 0 {
			return nil, legacyNext, err
		}
	}
	if storage.StateListing(ctx) || !matchPayload(prefix, true) {
		var entries []storage.Entry
		var err error
		if len(legacyPage) > 0 {
			entries, err = s.state.ListFrom(ctx, prefix, legacyPage[0].Key, limit+1)
		} else {
			entries, err = s.state.ListAfter(ctx, prefix, after, limit+1)
		}
		return finishPage(entries, "", limit, err)
	}
	if len(legacyPage) > 0 {
		entries, err := s.state.ListFrom(ctx, prefix, legacyPage[0].Key, limit+1)
		return mergePage(entries, legacyPage, legacyNext != "", limit, err)
	}
	return s.listMixedPage(ctx, prefix, after, "", limit)
}

func (s *Store) ListAfter(ctx context.Context, prefix, after string, limit int) ([]storage.Entry, error) {
	if limit <= 0 {
		return nil, nil
	}
	var result []storage.Entry
	token := tokenPrefix + after
	for len(result) < limit {
		page, next, err := s.ListMetadata(ctx, prefix, token, limit-len(result))
		if err != nil {
			return nil, err
		}
		result = append(result, page...)
		if next == "" {
			break
		}
		if next == token {
			return nil, storage.ErrUnavailable
		}
		token = next
	}
	return result, nil
}

func (s *Store) listMixedPage(ctx context.Context, prefix, after, continuation string, limit int) ([]storage.Entry, string, error) {
	entries, err := s.state.ListAfter(ctx, prefix, after, limit+1)
	if err != nil {
		return nil, "", err
	}
	if source, ok := s.payload.(interface {
		ListPageAfter(context.Context, string, string, string, int) ([]storage.Entry, string, error)
	}); ok {
		physical, next, err := source.ListPageAfter(ctx, prefix, continuation, after, min(1000, limit+1))
		if err == nil && len(physical) == 0 && next != "" {
			return nil, payloadTokenPrefix + base64.RawURLEncoding.EncodeToString([]byte(after)) + "." + next, nil
		}
		return mergePage(entries, physical, next != "" || len(physical) > limit, limit, err)
	}
	if continuation != "" {
		return nil, "", storage.ErrInvalidKey
	}
	physical, err := storage.ScanAfter(ctx, s.payload, prefix, after, limit+1)
	return mergePage(entries, physical, len(physical) > limit, limit, err)
}

func decodePayloadPageToken(encoded string) (string, string, error) {
	after, continuation, ok := strings.Cut(encoded, ".")
	decoded, err := base64.RawURLEncoding.DecodeString(after)
	if !ok || err != nil || continuation == "" {
		return "", "", storage.ErrInvalidKey
	}
	return string(decoded), continuation, nil
}

func mergePage(state, physical []storage.Entry, morePhysical bool, limit int, err error) ([]storage.Entry, string, error) {
	if err != nil {
		return nil, "", err
	}
	var boundary string
	if morePhysical {
		boundary = physical[len(physical)-1].Key
	}
	entries := make([]storage.Entry, 0, len(state)+len(physical))
	for _, entry := range state {
		if boundary == "" || entry.Key <= boundary {
			entries = append(entries, entry)
		}
	}
	for _, entry := range physical {
		if IsPayload(entry.Key) {
			entries = append(entries, entry)
		}
	}
	slices.SortFunc(entries, func(a, b storage.Entry) int { return strings.Compare(a.Key, b.Key) })
	return finishPage(entries, boundary, limit, nil)
}

func finishPage(entries []storage.Entry, boundary string, limit int, err error) ([]storage.Entry, string, error) {
	if err != nil {
		return nil, "", err
	}
	if len(entries) > limit {
		return entries[:limit], tokenPrefix + entries[limit-1].Key, nil
	}
	if boundary != "" {
		return entries, tokenPrefix + boundary, nil
	}
	return entries, "", nil
}
