package storage

import (
	"errors"
	"strings"
)

var ErrRecordCapacity = errors.New("solidification blob intent capacity is exhausted")

// RecordCapacityChange accompanies a conditional Put that changes membership in
// a bounded set. The store commits the membership change and count together.
// Member rebuilds the count from authoritative records after a legacy upgrade.
// ErrCorruptObject classifies a malformed record, which conservatively occupies one slot.
type RecordCapacityChange struct {
	Name   string
	Prefix string
	Limit  int
	Delta  int
	Member func(key string, body []byte) (bool, error)
}

func (c RecordCapacityChange) Validate(key string, options PutOptions) error {
	if c.Name == "" || len(c.Name) > 32 || strings.ContainsAny(c.Name, "/\\.\x00") || c.Prefix == "" || !strings.HasPrefix(key, c.Prefix) || c.Member == nil || c.Limit < 1 || c.Delta != 1 && c.Delta != -1 || options.IfAbsent == (options.IfMatch != "") || options.IfAbsent && c.Delta < 0 {
		return ErrConditionFailed
	}
	return nil
}

func (c RecordCapacityChange) Apply(current int) (int, error) {
	if current < 0 || current == 0 && c.Delta < 0 {
		return 0, ErrCorruptObject
	}
	if c.Delta > 0 && current >= c.Limit {
		return 0, ErrRecordCapacity
	}
	return current + c.Delta, nil
}
