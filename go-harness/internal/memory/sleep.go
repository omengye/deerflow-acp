package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

const sleepSchema = `CREATE TABLE IF NOT EXISTS memory_expiry(
 fact_id TEXT NOT NULL,revision INTEGER NOT NULL,expires_at INTEGER NOT NULL,
 PRIMARY KEY(fact_id,revision));
CREATE TABLE IF NOT EXISTS memory_sleep_audit(
 operation_id TEXT PRIMARY KEY,scope_key TEXT NOT NULL,job_id TEXT NOT NULL,
 archived_id TEXT NOT NULL,archived_revision INTEGER NOT NULL,
 kept_id TEXT NOT NULL,kept_revision INTEGER NOT NULL,reason TEXT NOT NULL,created_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS memory_sleep_work(
 scope_key TEXT PRIMARY KEY,job_id TEXT NOT NULL REFERENCES memory_jobs(id) ON DELETE CASCADE,
 kind TEXT NOT NULL,state TEXT NOT NULL,preview BLOB,ready_at INTEGER NOT NULL,attempts INTEGER NOT NULL DEFAULT 0);`

// Expiration is explicitly attached to a particular head by the host.
// Never infer it from memory text, creation time, last use or model output.
func (s *Store) SetExpiry(ctx context.Context, scope Scope, id string, revision int64, when time.Time) error {
	return transact(ctx, s.db, func(tx *sql.Tx) error {
		version, err := checkScope(ctx, tx, scope, false)
		if err != nil {
			return err
		}
		f, err := readFact(ctx, tx, scope, id)
		if err != nil {
			return err
		}
		if f.Revision != revision {
			return ErrVersionConflict
		}
		if _, err = bumpScope(ctx, tx, scope, version); err != nil {
			return err
		}
		if when.IsZero() {
			_, err = tx.ExecContext(ctx, "DELETE FROM memory_expiry WHERE fact_id=? AND revision=?", id, revision)
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO memory_expiry VALUES(?,?,?) ON CONFLICT(fact_id,revision) DO UPDATE SET expires_at=excluded.expires_at`, id, revision, when.UnixMilli())
		}
		return err
	})
}

type sleepHead struct {
	fact   Fact
	terms  map[string]bool
	vector []float64
}

func similarHeads(a, b sleepHead) bool {
	if len(a.vector) > 0 && len(a.vector) == len(b.vector) && cosine(a.vector, b.vector) >= 0.94 {
		return true
	}
	shared := 0
	for word := range a.terms {
		if b.terms[word] {
			shared++
		}
	}
	return shared >= 3 && shared*4 >= 3*max(len(a.terms), len(b.terms))
}
func (s *Store) sleepPreviewTx(ctx context.Context, tx *sql.Tx, scope Scope, now time.Time) (harness.MemorySleepPreview, error) {
	var p harness.MemorySleepPreview
	revision, err := checkScope(ctx, tx, scope, false)
	if err != nil {
		return p, err
	}
	p.ScopeRevision = revision
	// Use the current index only. Similarity is a review signal, not a vote.
	model := ""
	if e, _, _ := s.embeddingSnapshot(); e != nil {
		model = e.Identity()
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+factColumns+` FROM memory_facts f
 JOIN memory_fact_revisions r ON r.fact_id=f.id AND r.revision=f.head_revision
 WHERE f.scope_key=? AND f.deleted=0 ORDER BY r.scope_revision DESC,f.id LIMIT 257`, scope.key)
	if err != nil {
		return p, err
	}
	var heads []Fact
	for rows.Next() {
		if len(heads) == 256 {
			p.Truncated = true
			break
		}
		f, err := scanFact(rows)
		if err != nil {
			rows.Close()
			return p, err
		}
		heads = append(heads, f)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return p, err
	}
	var survivors []sleepHead
	for _, f := range heads {
		if err := ctx.Err(); err != nil {
			return p, err
		}
		if len(p.Candidates) >= 64 {
			p.Truncated = true
			break
		}
		var expires int64
		var raw []byte
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT expires_at FROM memory_expiry WHERE fact_id=? AND revision=?),0),
 (SELECT vector FROM memory_vectors WHERE fact_id=? AND revision=? AND model=?)`, f.ID, f.Revision, f.ID, f.Revision, model).Scan(&expires, &raw); err != nil {
			return p, err
		}
		item := harness.MemorySleepCandidate{ArchiveID: f.ID, ArchiveRevision: f.Revision}
		if expires != 0 && expires <= now.UnixMilli() {
			item.Reason = "expired"
			p.Candidates = append(p.Candidates, item)
			continue
		}
		head := sleepHead{fact: f, terms: map[string]bool{}}
		for _, word := range searchTerms(f.Content) {
			head.terms[word] = true
		}
		if len(raw) > 0 && len(raw) <= 128<<10 && model != "" {
			_ = json.Unmarshal(raw, &head.vector)
		}
		for _, other := range survivors {
			keep := other.fact
			if keep.Category != f.Category || Provenance(keep) != Provenance(f) {
				continue
			}
			if keep.Content == f.Content {
				item.Reason = "duplicate"
			} else if item.Reason == "" && similarHeads(head, other) {
				item.Reason = "similar"
			} else {
				continue
			}
			item.KeepID, item.KeepRevision = keep.ID, keep.Revision
			if item.Reason == "duplicate" {
				break
			}
		}
		if item.Reason != "" {
			p.Candidates = append(p.Candidates, item)
		}
		// Expiring facts cannot be the sole surviving copy of a permanent fact.
		if item.Reason != "duplicate" && expires == 0 {
			survivors = append(survivors, head)
		}
	}
	return p, nil
}

func (s *Store) PreviewSleep(ctx context.Context, scope Scope) (harness.MemorySleepPreview, error) {
	var p harness.MemorySleepPreview
	err := transact(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		p, err = s.sleepPreviewTx(ctx, tx, scope, time.Now())
		return err
	})
	return p, err
}

func archiveSleepTx(ctx context.Context, tx *sql.Tx, scope Scope, version int64, item harness.MemorySleepCandidate, job, actor string) error {
	f, err := readFact(ctx, tx, scope, item.ArchiveID)
	if err != nil {
		return err
	}
	if f.Revision != item.ArchiveRevision {
		return ErrVersionConflict
	}
	if item.KeepID != "" {
		keep, err := readFact(ctx, tx, scope, item.KeepID)
		if err != nil {
			return err
		}
		if keep.Revision != item.KeepRevision || keep.ID == f.ID || item.Reason == "duplicate" && keep.Content != f.Content {
			return ErrVersionConflict
		}
	}
	op := OperationID("sleep/v1", scope.key, f.ID, fmt.Sprint(f.Revision), item.KeepID)
	source := Source{ID: "sleep/" + op, Kind: "operator", ActorID: actor, PolicyVersion: "sleep/v1", Provenance: Provenance(f)}
	// Keep slot identities, deletion epochs and all historical evidence. A
	// forgotten keeper cannot cause an archived source to be promoted again.
	if _, err = deleteFactTx(ctx, tx, scope, f, version, source, true); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO memory_sleep_audit VALUES(?,?,?,?,?,?,?,?,?)`, op, scope.key, job, f.ID, f.Revision, item.KeepID, item.KeepRevision, item.Reason, time.Now().UnixMilli())
	return err
}

// An explicit review may consolidate a similar pair. Re-derive candidates
// instead of trusting either the client's reason or a cached vector match.
func (s *Store) ConfirmSleep(ctx context.Context, scope Scope, version int64, item harness.MemorySleepCandidate, actor string) error {
	if actor == "" {
		return harness.ErrPermissionDenied
	}
	return transact(ctx, s.db, func(tx *sql.Tx) error {
		p, err := s.sleepPreviewTx(ctx, tx, scope, time.Now())
		if err != nil {
			return err
		}
		if p.ScopeRevision != version {
			return ErrVersionConflict
		}
		for _, candidate := range p.Candidates {
			if item == candidate {
				return archiveSleepTx(ctx, tx, scope, version, item, "", actor)
			}
		}
		return ErrVersionConflict
	})
}
