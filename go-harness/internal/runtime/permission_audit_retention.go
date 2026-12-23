package runtime

import (
	"context"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

// Bound each write transaction. An explicit clear has a high-water mark so
// decisions that arrive while it is running are not deleted.
func (s *Store) PrunePermissionAudit(ctx context.Context, now time.Time, p harness.PermissionAuditPolicy, clear bool) (int64, error) {
	if err := p.Validate(); err != nil {
		return 0, err
	}
	var latest int64
	if err := s.db.QueryRowContext(ctx, "SELECT coalesce(max(seq),0) FROM harness_permission_audit_logs").Scan(&latest); err != nil {
		return 0, err
	}
	var total int64
	for {
		clause := `seq<=?`
		args := []any{latest}
		if !clear {
			clause += ` AND (at_ms<? OR seq IN (SELECT seq FROM harness_permission_audit_logs WHERE seq<=? ORDER BY at_ms DESC, seq DESC LIMIT -1 OFFSET ?))`
			args = append(args, now.UTC().AddDate(0, 0, -p.Days).UnixMilli(), latest, p.MaxRecords)
		}
		result, err := s.db.ExecContext(ctx, `DELETE FROM harness_permission_audit_logs WHERE seq IN
    (SELECT seq FROM harness_permission_audit_logs WHERE `+clause+` ORDER BY seq LIMIT 500)`, args...)
		if err != nil {
			return total, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < 500 {
			break
		}
	}
	_, err := s.db.ExecContext(ctx, "UPDATE harness_permission_audit_meta SET last_cleanup=? WHERE id=1", now.UnixMilli())
	return total, err
}

// This maintenance operation is not reachable via "clear logs". Only collect
// terminal runs after any interrupted tool and its authorization have settled.
func (s *Store) collectReviewState(ctx context.Context) error {
	for {
		result, err := s.db.ExecContext(ctx, `DELETE FROM harness_permission_reviews WHERE rowid IN (
    SELECT v.rowid FROM harness_permission_reviews v JOIN harness_runs r ON r.id=v.run_id
    WHERE r.status IN ('completed','cancelled','failed')
    AND NOT EXISTS(SELECT 1 FROM harness_tool_receipts t WHERE t.run_id=v.run_id AND t.state IN ('pending','started','uncertain'))
    AND NOT EXISTS(SELECT 1 FROM harness_execution_grants g WHERE g.run_id=v.run_id AND g.state='ready')
    AND NOT EXISTS(SELECT 1 FROM harness_execution_intents i WHERE i.run_id=v.run_id AND i.state='pending')
    LIMIT 500)`)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n < 500 {
			return err
		}
	}
}

type AuditMaintenance struct {
	policy atomic.Pointer[harness.PermissionAuditPolicy]
	stop   context.CancelFunc
	wake   chan struct{}
	done   chan struct{}
	mu     sync.Mutex
	store  *Store
}

func (m *AuditMaintenance) Policy() harness.PermissionAuditPolicy { return *m.policy.Load() }
func (m *AuditMaintenance) Update(p harness.PermissionAuditPolicy) {
	if m.Policy() == p {
		return
	}
	m.policy.Store(&p)
	select {
	case m.wake <- struct{}{}:
	default:
	}
}
func (m *AuditMaintenance) Stop() {
	if m != nil {
		m.stop()
		<-m.done
	}
}
func (m *AuditMaintenance) Prune(ctx context.Context, clear bool) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.store.PrunePermissionAudit(ctx, time.Now(), m.Policy(), clear)
}

func (s *Store) StartAuditMaintenance(p harness.PermissionAuditPolicy) *AuditMaintenance {
	ctx, cancel := context.WithCancel(context.Background())
	m := &AuditMaintenance{store: s, stop: cancel, wake: make(chan struct{}, 1), done: make(chan struct{})}
	m.policy.Store(&p)
	go func() {
		defer close(m.done)
		timer := time.NewTicker(6 * time.Hour)
		defer timer.Stop()
		for {
			sweep, stop := context.WithTimeout(ctx, 2*time.Minute)
			_, err := m.Prune(sweep, false)
			if err == nil {
				err = s.collectReviewState(sweep)
			}
			stop()
			if err != nil && ctx.Err() == nil {
				log.Printf("permission audit maintenance failed: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-m.wake:
			case <-timer.C:
			}
		}
	}()
	return m
}
