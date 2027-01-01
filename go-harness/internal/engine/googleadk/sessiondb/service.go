// Package sessiondb attaches ADK's standard database service to the host's
// SQLite connection pool. Only the host opens and closes the database.
package sessiondb

import (
	"database/sql"
	"errors"

	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/session/database"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// New must be called during storage initialization, before any runner starts.
// The supplied pool already has the host's busy timeout, locking and WAL policy.
// Silence SQL logging: ADK events may contain private provider metadata.
func New(pool *sql.DB) (session.Service, error) {
	if pool == nil {
		return nil, errors.New("ADK requires an open SQLite database")
	}
	dialect := sqlite.New(sqlite.Config{DriverName: "sqlite", Conn: pool})
	service, err := database.NewSessionService(dialect, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent), Plugins: map[string]gorm.Plugin{historyCheck{}.Name(): historyCheck{}}})
	if err != nil {
		return nil, err
	}
	if err := database.AutoMigrate(service); err != nil {
		return nil, err
	}
	return service, nil
}

// InTx uses the host's existing SQLite writer. Never call New or acquire a
// second connection while holding that writer. The caller must abort its
// transaction on errors and discard any returned local sessions on rollback.
// Only setup, history transfer and deletion use this short-lived service.
func InTx(tx *sql.Tx) (session.Service, error) {
	if tx == nil {
		return nil, errors.New("ADK requires an active SQLite transaction")
	}
	dialect := sqlite.New(sqlite.Config{DriverName: "sqlite", Conn: tx})
	return database.NewSessionService(dialect, &gorm.Config{
		Plugins:                  map[string]gorm.Plugin{historyCheck{}.Name(): historyCheck{}},
		Logger:                   logger.Default.LogMode(logger.Silent),
		SkipDefaultTransaction:   true,
		DisableNestedTransaction: true,
	})
}
