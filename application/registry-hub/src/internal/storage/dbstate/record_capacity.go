package dbstate

import (
	"context"
	"errors"
	"registry-hub/internal/storage"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (s *Store) writeWithCapacity(ctx context.Context, row *record, options storage.PutOptions) error {
	change := *options.Capacity
	if err := change.Validate(string(row.Key), options); err != nil {
		return err
	}
	name := "record-capacity-" + change.Name
	var operationErr, rejected error
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		operationErr = applyCapacityWrite(ctx, tx, name, row, options, change, &rejected)
		return operationErr
	})
	if operationErr != nil {
		return operationErr
	}
	if err != nil {
		return databaseError(ctx, err, true)
	}
	return rejected
}

func applyCapacityWrite(ctx context.Context, tx *gorm.DB, name string, row *record, options storage.PutOptions, change storage.RecordCapacityChange, rejected *error) error {
	counter, err := lockCapacityCounter(tx, name)
	if err != nil {
		return databaseError(ctx, err, true)
	}
	count := counter.Version - 1
	if counter.Version == 0 {
		count, err = rebuildCapacityCount(ctx, tx, change)
		if err != nil {
			return err
		}
	}
	next, err := change.Apply(count)
	if err != nil && options.IfMatch != "" {
		current, readErr := (&Store{db: tx}).Head(ctx, string(row.Key))
		if errors.Is(readErr, storage.ErrNotFound) || readErr == nil && current.Version != options.IfMatch {
			return storage.ErrConditionFailed
		}
		if readErr != nil {
			return readErr
		}
	}
	if errors.Is(err, storage.ErrRecordCapacity) {
		*rejected = err
		if counter.Version == 0 {
			return saveCapacityCount(ctx, tx, name, count)
		}
		return nil
	}
	if err != nil {
		return err
	}
	if err := (&Store{db: tx}).write(ctx, row, options); err != nil {
		return err
	}
	return saveCapacityCount(ctx, tx, name, next)
}

func saveCapacityCount(ctx context.Context, tx *gorm.DB, name string, count int) error {
	return databaseError(ctx, tx.Model(&control{}).Where("name = ?", name).Update("version", count+1).Error, true)
}

func lockCapacityCounter(tx *gorm.DB, name string) (control, error) {
	query := func() *gorm.DB { return tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("name = ?", name) }
	var value control
	if tx.Dialector.Name() == "postgres" {
		if err := query().Take(&value).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
			return value, err
		}
	}
	// SQLite starts with a write to acquire its database writer lock before reading.
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&control{Name: name}).Error; err != nil {
		return value, err
	}
	err := query().Take(&value).Error
	return value, err
}

func rebuildCapacityCount(ctx context.Context, db *gorm.DB, change storage.RecordCapacityChange) (int, error) {
	query := db.Model(&record{}).Select("key", "body").Where(clause.Gte{Column: "key", Value: []byte(change.Prefix)})
	if upper := prefixUpperBound(change.Prefix); upper != nil {
		query = query.Where(clause.Lt{Column: "key", Value: upper})
	}
	rows, err := query.Rows()
	if err != nil {
		return 0, databaseError(ctx, err, false)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var key, body []byte
		if err := rows.Scan(&key, &body); err != nil {
			return 0, databaseError(ctx, err, false)
		}
		member, err := change.Member(string(key), body)
		if err != nil && !errors.Is(err, storage.ErrCorruptObject) {
			return 0, err
		}
		if member || err != nil {
			count++
		}
	}
	return count, databaseError(ctx, rows.Err(), false)
}
