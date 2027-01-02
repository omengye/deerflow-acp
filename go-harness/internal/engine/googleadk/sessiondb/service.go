// Package sessiondb attaches ADK's standard database service to the host's
// SQLite connection pool. Only the host opens and closes the database.
package sessiondb

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"google.golang.org/adk/v2/platform"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/session/database"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func utcNow() time.Time { return time.Now().UTC() }

// orderedUTCService ensures all ADK SQLite timestamps are written in canonical
// UTC and strictly monotonically ordered per session so SQLite lexicographical
// ORDER BY timestamp DESC, id DESC always matches insertion order across
// host timezones and sub-microsecond ticks.
type orderedUTCService struct {
	session.Service
}

func (s *orderedUTCService) Create(ctx context.Context, req *session.CreateRequest) (*session.CreateResponse, error) {
	ctx = platform.WithTimeProvider(ctx, utcNow)
	return s.Service.Create(ctx, req)
}

func (s *orderedUTCService) Get(ctx context.Context, req *session.GetRequest) (*session.GetResponse, error) {
	if req != nil && !req.After.IsZero() {
		cp := *req
		cp.After = req.After.UTC()
		req = &cp
	}
	return s.Service.Get(ctx, req)
}

func (s *orderedUTCService) AppendEvent(ctx context.Context, cur session.Session, event *session.Event) error {
	if event == nil || event.Partial {
		return s.Service.AppendEvent(ctx, cur, event)
	}
	ctx = platform.WithTimeProvider(ctx, utcNow)
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now().UTC()
	} else {
		event.Timestamp = event.Timestamp.UTC()
	}
	event.Timestamp = event.Timestamp.Truncate(time.Microsecond)
	if cur != nil {
		if evs := cur.Events(); evs != nil && evs.Len() > 0 {
			if lastEv := evs.At(evs.Len() - 1); lastEv != nil {
				last := lastEv.Timestamp.UTC().Truncate(time.Microsecond)
				if !event.Timestamp.After(last) {
					event.Timestamp = last.Add(time.Microsecond)
				}
			}
		}
	}
	return s.Service.AppendEvent(ctx, cur, event)
}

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
	if err := migrateTimestampsUTC(pool); err != nil {
		return nil, err
	}
	return &orderedUTCService{Service: service}, nil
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
	service, err := database.NewSessionService(dialect, &gorm.Config{
		Plugins:                  map[string]gorm.Plugin{historyCheck{}.Name(): historyCheck{}},
		Logger:                   logger.Default.LogMode(logger.Silent),
		SkipDefaultTransaction:   true,
		DisableNestedTransaction: true,
	})
	if err != nil {
		return nil, err
	}
	return &orderedUTCService{Service: service}, nil
}

func parseSQLiteTimestamp(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	if idx := strings.Index(s, " m="); idx >= 0 {
		s = s[:idx]
	}
	// Handle Go time.Time.String() formats like:
	// "2027-01-01 15:09:45.853642 +0800 +08" or "2027-01-01 15:09:45.853642 -0500 EST"
	if fields := strings.Fields(s); len(fields) == 4 {
		candidate := fields[0] + " " + fields[1] + " " + fields[2]
		if t, err := time.Parse("2006-01-02 15:04:05.999999999 -0700", candidate); err == nil {
			return t.UTC().Truncate(time.Microsecond), true
		}
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999999 -0700",
		"2006-01-02 15:04:05.999999999Z07:00",
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Truncate(time.Microsecond), true
		}
	}
	return time.Time{}, false
}

// migrateTimestampsUTC idempotently converts any legacy local-offset timestamps
// in ADK SQLite tables into canonical UTC so lexicographical ordering matches
// chronological order across all timezones (including UTC+8 and UTC-5).
func migrateTimestampsUTC(pool *sql.DB) error {
	var pending int
	if err := pool.QueryRow(`SELECT
		(SELECT COUNT(*) FROM events WHERE timestamp IS NOT NULL AND CAST(timestamp AS TEXT)<>'' AND CAST(timestamp AS TEXT) NOT LIKE '% +0000 UTC') +
		(SELECT COUNT(*) FROM sessions WHERE (create_time IS NOT NULL AND CAST(create_time AS TEXT)<>'' AND CAST(create_time AS TEXT) NOT LIKE '% +0000 UTC') OR (update_time IS NOT NULL AND CAST(update_time AS TEXT)<>'' AND CAST(update_time AS TEXT) NOT LIKE '% +0000 UTC')) +
		(SELECT COUNT(*) FROM app_states WHERE update_time IS NOT NULL AND CAST(update_time AS TEXT)<>'' AND CAST(update_time AS TEXT) NOT LIKE '% +0000 UTC') +
		(SELECT COUNT(*) FROM user_states WHERE update_time IS NOT NULL AND CAST(update_time AS TEXT)<>'' AND CAST(update_time AS TEXT) NOT LIKE '% +0000 UTC')`).Scan(&pending); err != nil {
		return err
	}
	if pending == 0 {
		return nil
	}
	tx, err := pool.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	type eventRow struct {
		app, user, sess, id string
		ts                  time.Time
	}
	var events []eventRow
	rows, err := tx.Query(`SELECT app_name, user_id, session_id, id, CAST(timestamp AS TEXT) FROM events WHERE timestamp IS NOT NULL AND CAST(timestamp AS TEXT)<>'' AND CAST(timestamp AS TEXT) NOT LIKE '% +0000 UTC'`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var r eventRow
		var raw string
		if err := rows.Scan(&r.app, &r.user, &r.sess, &r.id, &raw); err != nil {
			rows.Close()
			return err
		}
		if t, ok := parseSQLiteTimestamp(raw); ok {
			r.ts = t
			events = append(events, r)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, r := range events {
		if _, err := tx.Exec(`UPDATE events SET timestamp=? WHERE app_name=? AND user_id=? AND session_id=? AND id=?`, r.ts, r.app, r.user, r.sess, r.id); err != nil {
			return err
		}
	}

	type sessRow struct {
		app, user, id          string
		createTime, updateTime time.Time
		hasCreate, hasUpdate   bool
	}
	var sessions []sessRow
	rows, err = tx.Query(`SELECT app_name, user_id, id, COALESCE(CAST(create_time AS TEXT),''), COALESCE(CAST(update_time AS TEXT),'') FROM sessions WHERE (create_time IS NOT NULL AND CAST(create_time AS TEXT)<>'' AND CAST(create_time AS TEXT) NOT LIKE '% +0000 UTC') OR (update_time IS NOT NULL AND CAST(update_time AS TEXT)<>'' AND CAST(update_time AS TEXT) NOT LIKE '% +0000 UTC')`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var r sessRow
		var cRaw, uRaw string
		if err := rows.Scan(&r.app, &r.user, &r.id, &cRaw, &uRaw); err != nil {
			rows.Close()
			return err
		}
		r.createTime, r.hasCreate = parseSQLiteTimestamp(cRaw)
		r.updateTime, r.hasUpdate = parseSQLiteTimestamp(uRaw)
		if r.hasCreate || r.hasUpdate {
			sessions = append(sessions, r)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, r := range sessions {
		if r.hasCreate && r.hasUpdate {
			if _, err := tx.Exec(`UPDATE sessions SET create_time=?, update_time=? WHERE app_name=? AND user_id=? AND id=?`, r.createTime, r.updateTime, r.app, r.user, r.id); err != nil {
				return err
			}
		} else if r.hasCreate {
			if _, err := tx.Exec(`UPDATE sessions SET create_time=? WHERE app_name=? AND user_id=? AND id=?`, r.createTime, r.app, r.user, r.id); err != nil {
				return err
			}
		} else if r.hasUpdate {
			if _, err := tx.Exec(`UPDATE sessions SET update_time=? WHERE app_name=? AND user_id=? AND id=?`, r.updateTime, r.app, r.user, r.id); err != nil {
				return err
			}
		}
	}

	type appStateRow struct {
		app string
		ts  time.Time
	}
	var appStates []appStateRow
	rows, err = tx.Query(`SELECT app_name, CAST(update_time AS TEXT) FROM app_states WHERE update_time IS NOT NULL AND CAST(update_time AS TEXT)<>'' AND CAST(update_time AS TEXT) NOT LIKE '% +0000 UTC'`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var r appStateRow
		var raw string
		if err := rows.Scan(&r.app, &raw); err != nil {
			rows.Close()
			return err
		}
		if t, ok := parseSQLiteTimestamp(raw); ok {
			r.ts = t
			appStates = append(appStates, r)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, r := range appStates {
		if _, err := tx.Exec(`UPDATE app_states SET update_time=? WHERE app_name=?`, r.ts, r.app); err != nil {
			return err
		}
	}

	type userStateRow struct {
		app, user string
		ts        time.Time
	}
	var userStates []userStateRow
	rows, err = tx.Query(`SELECT app_name, user_id, CAST(update_time AS TEXT) FROM user_states WHERE update_time IS NOT NULL AND CAST(update_time AS TEXT)<>'' AND CAST(update_time AS TEXT) NOT LIKE '% +0000 UTC'`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var r userStateRow
		var raw string
		if err := rows.Scan(&r.app, &r.user, &raw); err != nil {
			rows.Close()
			return err
		}
		if t, ok := parseSQLiteTimestamp(raw); ok {
			r.ts = t
			userStates = append(userStates, r)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, r := range userStates {
		if _, err := tx.Exec(`UPDATE user_states SET update_time=? WHERE app_name=? AND user_id=?`, r.ts, r.app, r.user); err != nil {
			return err
		}
	}

	return tx.Commit()
}
