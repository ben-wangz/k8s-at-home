package config

import (
	"errors"
	"path/filepath"
	"strings"
)

type StateStorage struct {
	Backend                 string
	PostgresDSN             string
	PostgresMaxConnections  int
	SQLitePath              string
	EphemeralBackendStorage bool
}

func (s StateStorage) validate(payloadBackend, payloadRoot string) error {
	switch s.Backend {
	case "postgres":
		if strings.TrimSpace(s.PostgresDSN) == "" || s.PostgresMaxConnections < 1 || s.PostgresMaxConnections > 128 {
			return errors.New("PostgreSQL state requires a DSN and a connection limit between 1 and 128")
		}
	case "sqlite":
		if !filepath.IsAbs(s.SQLitePath) {
			return errors.New("REGISTRY_HUB_STATE_SQLITE_PATH must be absolute")
		}
		if payloadBackend == "filesystem" && overlappingRoots(resolvedInspectionRoot(payloadRoot), resolvedInspectionRoot(s.SQLitePath), string(filepath.Separator)) {
			return errors.New("SQLite state database must be outside the payload root")
		}
	default:
		return errors.New("state backend must be postgres or sqlite")
	}
	return nil
}
