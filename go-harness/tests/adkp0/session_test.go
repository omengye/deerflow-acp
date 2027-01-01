// Package adkp0 is a compatibility probe. It never opens a DeerFlow data directory.
package adkp0

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/omengye/deerflow-acp/go-harness/internal/engine/googleadk/sessiondb"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/session/sessiontestsuite"
	_ "modernc.org/sqlite"
)

// Open a new connection pool on every call, including when reopening a file.
func openPool(t *testing.T, path string) *sql.DB {
	t.Helper()
	pool, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Error(err)
		}
	})
	return pool
}

func openSessionDB(t *testing.T, path string) session.Service {
	t.Helper()
	service, err := sessiondb.New(openPool(t, path))
	if err != nil {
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
