package dbstate

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
	_ "modernc.org/sqlite"
	"registry-hub/internal/storage"
)

type control struct {
	Name    string `gorm:"primaryKey;size:64"`
	Version int
	Binding string
	Phase   string
}

func (control) TableName() string { return "registry_hub_state_control" }

const schemaVersion = 1

func Open(ctx context.Context, backend, address string, maxConnections int) (*Store, error) {
	options := &gorm.Config{Logger: logger.Default.LogMode(logger.Silent), DisableAutomaticPing: true, SkipDefaultTransaction: true}
	var dialector gorm.Dialector
	switch backend {
	case "sqlite":
		if !filepath.IsAbs(address) {
			return nil, errors.New("SQLite state path must be absolute")
		}
		if err := os.MkdirAll(filepath.Dir(address), 0700); err != nil {
			return nil, err
		}
		file, err := os.OpenFile(address, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return nil, err
		}
		if err := file.Close(); err != nil {
			return nil, err
		}
		uri := url.URL{Scheme: "file", Path: address}
		parameters := url.Values{"_pragma": {"busy_timeout(5000)", "journal_mode(WAL)"}}
		uri.RawQuery = parameters.Encode()
		pool, err := sql.Open("sqlite", uri.String())
		if err != nil {
			return nil, errors.New("open SQLite state database")
		}
		pool.SetMaxOpenConns(1)
		dialector = sqlite.New(sqlite.Config{Conn: pool})
		defer func() {
			if dialector != nil {
				_ = pool.Close()
			}
		}()
	case "postgres":
		if address == "" || maxConnections < 1 {
			return nil, errors.New("PostgreSQL state requires a DSN and a positive connection limit")
		}
		dialector = postgres.Open(address)
	default:
		return nil, errors.New("unsupported state database backend")
	}
	db, err := gorm.Open(dialector, options)
	if err != nil {
		return nil, errors.New("initialize state database connection")
	}
	dialector = nil
	pool, err := db.DB()
	if err != nil {
		return nil, errors.New("initialize state database pool")
	}
	if backend == "postgres" {
		pool.SetMaxOpenConns(maxConnections)
		pool.SetMaxIdleConns(maxConnections)
		pool.SetConnMaxIdleTime(5 * time.Minute)
	}
	if err := pool.PingContext(ctx); err != nil {
		_ = pool.Close()
		return nil, errors.New("connect to state database")
	}
	s := &Store{db: db}
	if err := s.prepareSchema(ctx); err != nil {
		_ = pool.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) prepareSchema(ctx context.Context) error {
	db := s.db.WithContext(ctx)
	if db.Migrator().HasTable(&control{}) {
		value, err := s.readControl(ctx, "schema")
		if err == nil {
			if value.Version != schemaVersion || !db.Migrator().HasTable(&record{}) {
				return errors.New("unsupported or incomplete state database schema")
			}
			return nil
		}
		if !errors.Is(err, storage.ErrNotFound) {
			return err
		}
	}
	if err := db.AutoMigrate(&control{}, &record{}); err != nil {
		return errors.New("create state database schema")
	}
	return databaseError(ctx, db.Clauses(clause.OnConflict{DoNothing: true}).Create(&control{Name: "schema", Version: schemaVersion}).Error, true)
}

func (s *Store) readControl(ctx context.Context, name string) (control, error) {
	var value control
	err := s.db.WithContext(ctx).Where(&control{Name: name}).Take(&value).Error
	return value, databaseError(ctx, err, false)
}

func (s *Store) ActivateFresh(ctx context.Context, binding, signingKey string) error {
	count, err := s.count(ctx)
	if err != nil {
		return err
	}
	if count != 1 {
		return errors.New("fresh state database contains existing rows")
	}
	if _, err := s.Head(ctx, signingKey); err != nil {
		return err
	}
	return s.createActivation(ctx, binding, "fresh")
}

func (s *Store) Activation(ctx context.Context, binding string) (string, error) {
	value, err := s.readControl(ctx, "activation")
	if err != nil {
		return "", err
	}
	if value.Binding != binding {
		return "", errors.New("state database belongs to a different payload namespace")
	}
	return value.Phase, nil
}

func (s *Store) createActivation(ctx context.Context, binding, phase string) error {
	result := s.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).
		Create(&control{Name: "activation", Binding: binding, Phase: phase})
	if result.Error != nil {
		return databaseError(ctx, result.Error, true)
	}
	if result.RowsAffected == 0 {
		return storage.ErrAlreadyExists
	}
	return nil
}

func (s *Store) count(ctx context.Context) (int64, error) {
	var count int64
	err := s.db.WithContext(ctx).Model(&record{}).Count(&count).Error
	return count, databaseError(ctx, err, false)
}
