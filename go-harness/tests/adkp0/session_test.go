// Package adkp0 is a compatibility probe. It never opens a DeerFlow data directory.
package adkp0

import (
	"path/filepath"
	"testing"

	"github.com/glebarez/sqlite"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/session/database"
	"google.golang.org/adk/v2/session/sessiontestsuite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Open a new connection pool on every call, including when reopening a file.
// Sharing a gorm.DB with the official service lets the test close it explicitly.
func openSessionDB(t *testing.T, path string) session.Service {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Error(err)
		}
	})
	service, err := database.NewSessionServiceFromDB(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.AutoMigrate(service); err != nil {
		t.Fatal(err)
	}
	return service
}

func createSession(t *testing.T, s session.Service) {
	t.Helper()
	_, err := s.Create(t.Context(), &session.CreateRequest{AppName: "deerflow", UserID: "user", SessionID: "session"})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSQLiteSessionConformance(t *testing.T) {
	sessiontestsuite.RunServiceTests(t, sessiontestsuite.SuiteOptions{
		SupportsUserProvidedSessionID: true,
		ChecksRequestedAuthConfigs:    true,
	}, func(t *testing.T) session.Service {
		return openSessionDB(t, filepath.Join(t.TempDir(), "adk.sqlite"))
	})
}
