// Package store is the kernel-embedded Knowledge Store — the system of
// record for the machine knowledge layer (ADR-0028): one SQLite file per
// Knowledge Scope on PVC, typed graph tables, an FTS5 lexical tier, and
// a small scoped vector tier. Pure Go (modernc.org/sqlite — the kernel's
// first database; no cgo, no FFI, no external engine: harmostes' single
// writer / kernel-API reads topology is single-writer SQLite's ideal
// shape, and cognee's multi-process lock machinery has nothing to port).
//
// Sealed domain: nothing here authenticates a human. Writes arrive from
// workflows (attempt-scoped, ADR-0007/0008) through the ingest path; the
// UI reads (ADR-0028 §1). Every mutation carries model.Provenance —
// attempt, node, input SHA — so a fact's lineage is its attempt's
// evidence chain (ADR-0005/0016).
//
// Conflict policy lives in internal/knowledge/conflicts; this package
// persists its outcomes: facts are annotated (superseded, conflicting,
// retracted), never deleted, and decision records survive re-ingestion
// per the ported survival semantics.
package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Harmostes/harmostes/internal/knowledge/conflicts"
	"github.com/Harmostes/harmostes/internal/knowledge/model"
)

// ErrNotFound is returned by lookups that miss; callers test it with
// errors.Is.
var ErrNotFound = errors.New("knowledge/store: not found")

// scopeNameRX bounds a scope name to a safe filename component: the CRD
// will enforce the same pattern (validate external input exactly once —
// this is that once, at the store's entry).
var scopeNameRX = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// AddFactResult reports what AddFact did with a fact write.
type AddFactResult struct {
	// FactID is the row ID the write landed on: the new row when created,
	// the existing row when refreshed.
	FactID int64
	// Action is "created" or "refreshed".
	Action string
	// Resolution is the policy outcome that was persisted.
	Resolution conflicts.Resolution
}

// VectorHit is one similarity result.
type VectorHit struct {
	RefKind    string
	RefID      string
	Similarity float64
}

// Stats is the scope summary the KnowledgeScope CRD status carries
// (KS-2/KS-4 consume it).
type Stats struct {
	Entities         int64
	Relations        int64
	FactsCurrent     int64
	FactsSuperseded  int64
	FactsConflicting int64
	FactsRetracted   int64
	DecisionRecords  int64
	Mutations        int64
}

// ScopeStore is the open handle for one scope's SQLite file. It is safe
// for concurrent use; the pool is capped at one connection on purpose
// (per-connection PRAGMAs apply once). Scopes are cross-workflow — the
// knowledge mount has no SubPath, so two Attempt Jobs CAN hold handles
// to one file — and cross-process writers serialize on the file lock:
// BEGIN IMMEDIATE transactions (the DSN's _txlock), busy_timeout, and
// beginWrite's bounded busy retry.
type ScopeStore struct {
	db   *sql.DB
	now  func() time.Time
	path string
}

// Open creates (or migrates) the scope's database file under dir and
// returns the handle. The caller owns dir (the PVC mount).
func Open(ctx context.Context, dir, scope string) (*ScopeStore, error) {
	if !scopeNameRX.MatchString(scope) {
		return nil, fmt.Errorf("knowledge/store: scope name %q: want [a-z][a-z0-9-]{0,62}", scope)
	}
	path := dir + "/" + scope + ".db"
	// _txlock=immediate: every transaction takes the file's write lock at
	// BEGIN, not on its first write — the deferred upgrade mid-transaction
	// is the classic SQLite multi-process deadlock (a reader-turned-writer
	// blocks a committer while holding the read lock), and busy_timeout
	// cannot rescue it. With IMMEDIATE, busy_timeout actually serializes
	// the concurrent writers the mount allows (see ScopeStore).
	db, err := sql.Open("sqlite", "file:"+path+"?_txlock=immediate")
	if err != nil {
		return nil, fmt.Errorf("knowledge/store: open %s: %w", path, err)
	}
	// One connection per handle: per-connection PRAGMAs below then hold
	// for every query; cross-process serialization is the file lock's job
	// (see ScopeStore), not the pool's.
	db.SetMaxOpenConns(1)
	for _, pragma := range []string{
		"PRAGMA foreign_keys = ON",
		"PRAGMA busy_timeout = 5000",
	} {
		if err := retryBusy(ctx, func() error {
			_, err := db.ExecContext(ctx, pragma)
			return err
		}); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("knowledge/store: %s on %s: %w", pragma, path, err)
		}
	}
	// DELETE journal, not WAL: WAL needs a shared mmap of the -shm file,
	// which network filesystems (juicefs) do not provide. SQLite's default
	// journal mode IS delete, so a healthy/new scope needs no write-lock
	// PRAGMA at open — only read the mode and switch it when it actually
	// differs. Issuing `PRAGMA journal_mode = DELETE` unconditionally was the
	// same-scope concurrent-import failure (#1129): the second importer's
	// write-open PRAGMA collided with the first importer's transaction on
	// JuiceFS and died with SQLITE_BUSY before it could even read.
	var journal string
	if err := retryBusy(ctx, func() error {
		return db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journal)
	}); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("knowledge/store: PRAGMA journal_mode on %s: %w", path, err)
	}
	if !strings.EqualFold(journal, "delete") {
		if err := retryBusy(ctx, func() error {
			_, err := db.ExecContext(ctx, "PRAGMA journal_mode = DELETE")
			return err
		}); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("knowledge/store: PRAGMA journal_mode = DELETE on %s: %w", path, err)
		}
	}
	if err := retryBusy(ctx, func() error {
		_, err := db.ExecContext(ctx, "PRAGMA synchronous = NORMAL")
		return err
	}); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("knowledge/store: PRAGMA synchronous = NORMAL on %s: %w", path, err)
	}
	s := &ScopeStore{db: db, now: time.Now, path: path}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// OpenReadOnly opens an EXISTING scope's database file for reading and
// returns the handle. The file must already exist (mode=ro fails loudly
// on a missing file — a ro handle must never conjure an empty store) and
// must have been migrated by Open; no migration runs here and no
// write-side PRAGMA is issued: the UI reads the sealed store through
// this constructor and its read methods and nothing else (ADR-0028: the
// store is sealed from human writes — sqlite itself rejects writes on a
// mode=ro connection, the handle cannot unseal it).
func OpenReadOnly(ctx context.Context, dir, scope string) (*ScopeStore, error) {
	if !scopeNameRX.MatchString(scope) {
		return nil, fmt.Errorf("knowledge/store: scope name %q: want [a-z][a-z0-9-]{0,62}", scope)
	}
	path := dir + "/" + scope + ".db"
	// mode=ro, NOT _txlock: a read-only connection never begins a write
	// transaction, so the immediate-take-write-lock DSN flag has nothing
	// to do here.
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return nil, fmt.Errorf("knowledge/store: open %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	for _, pragma := range []string{
		"PRAGMA foreign_keys = ON",
		"PRAGMA busy_timeout = 5000",
		// journal_mode/synchronous are write-side settings — setting
		// journal_mode on a ro connection is refused — and user_version
		// must stay untouched, so migrate() does not run here.
	} {
		if _, err := db.ExecContext(ctx, pragma); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("knowledge/store: %s on %s: %w", pragma, path, err)
		}
	}
	return &ScopeStore{db: db, now: time.Now, path: path}, nil
}

// Scopes lists the scope names present under a knowledge directory —
// the cross-scope entry point the UI lists before opening one read-only
// (ADR-0028). Only regular `*.db` files are scopes; the result is
// sorted (os.ReadDir returns entries sorted by name).
func Scopes(ctx context.Context, dir string) ([]string, error) {
	if dir == "" {
		return nil, errors.New("knowledge/store: scopes: dir is required")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("knowledge/store: scopes: read %s: %w", dir, err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".db") {
			continue
		}
		out = append(out, strings.TrimSuffix(e.Name(), ".db"))
	}
	return out, nil
}

// busyRetries bounds the wait past a single busy_timeout window: a
// BUSY that survives 3 × 5s of file-lock waiting means contention beyond
// what the design expects (two Attempt Jobs on one scope), and failing
// the operation honestly beats holding the node forever.
const busyRetries = 3

// retryBusy runs fn up to busyRetries times while it fails with SQLite's
// lock-contention condition, with small linear backoff honoring ctx
// cancellation. It covers open-time PRAGMAs (journal mode switch when one is
// actually needed, synchronous, schema migration reads) with the same bounded
// wait beginWrite applies to transactions: busy_timeout waits inside SQLite,
// this retry extends the window across a transient concurrent-open lock on
// the network filesystem (#1129). Non-busy errors return immediately.
func retryBusy(ctx context.Context, fn func() error) error {
	var lastErr error
	for attempt := 0; attempt < busyRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * 250 * time.Millisecond):
			}
		}
		err := fn()
		if err == nil {
			return nil
		}
		if !isBusy(err) {
			return err
		}
		lastErr = err
	}
	return lastErr
}

// beginWrite begins a write transaction — every transaction in this
// file that mutates is one — retrying up to busyRetries times on
// SQLite's lock-contention error (SQLITE_BUSY) with small linear
// backoff, honoring ctx cancellation. With _txlock=immediate in the
// DSN a BUSY here means another writer holds the file lock, which
// busy_timeout waits on; the retry extends that window. The final error
// is wrapped for the caller's %w chain.
func (s *ScopeStore) beginWrite(ctx context.Context, op string) (*sql.Tx, error) {
	var lastErr error
	for attempt := 0; attempt < busyRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, fmt.Errorf("knowledge/store: %s: %w", op, ctx.Err())
			case <-time.After(time.Duration(attempt) * 250 * time.Millisecond):
			}
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err == nil {
			return tx, nil
		}
		if !isBusy(err) {
			return nil, fmt.Errorf("knowledge/store: %s: %w", op, err)
		}
		lastErr = err
	}
	return nil, fmt.Errorf("knowledge/store: %s: %w", op, lastErr)
}

// isBusy reports whether err is SQLite's lock-contention condition
// (SQLITE_BUSY, code 5). modernc.org/sqlite renders it "The database
// file is locked (SQLITE_BUSY)"; classic builds surface "database is
// locked". String-matched tolerantly on purpose: a retry spent on a
// non-busy error costs milliseconds, a node failed on a busy the retry
// could have waited out costs the mutation.
func isBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database file is locked")
}

// migrate brings the file's schema to the newest version, applying each
// missing version's statements in one transaction. The version is re-read
// INSIDE the write transaction: two importers opening a brand-new scope
// concurrently both observe version 0 before either migrates, and without the
// re-read the loser replays CREATE TABLE after the winner committed and dies
// "table entities already exists" (#1129).
func (s *ScopeStore) migrate(ctx context.Context) error {
	var version int
	if err := retryBusy(ctx, func() error {
		return s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)
	}); err != nil {
		return fmt.Errorf("knowledge/store: read user_version: %w", err)
	}
	for version < len(migrations) {
		op := fmt.Sprintf("migration %d", version+1)
		tx, err := s.beginWrite(ctx, op)
		if err != nil {
			return err
		}
		var locked int
		if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&locked); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("knowledge/store: read user_version under the write lock: %w", err)
		}
		if locked != version {
			_ = tx.Rollback()
			if locked < version {
				// A committed version cannot go backwards; fail loudly
				// rather than loop forever on a corrupt/foreign file.
				return fmt.Errorf("knowledge/store: user_version moved backwards (%d -> %d)", version, locked)
			}
			version = locked
			continue
		}
		for _, stmt := range migrations[version] {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("knowledge/store: migration %d: %w", version+1, err)
			}
		}
		// PRAGMA stands outside parameter binding; the value is a
		// compile-time constant, never user input.
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version+1)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("knowledge/store: migration %d: %w", version+1, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("knowledge/store: migration %d: %w", version+1, err)
		}
		version++
	}
	return nil
}

// Close releases the handle.
func (s *ScopeStore) Close() error {
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("knowledge/store: close %s: %w", s.path, err)
	}
	return nil
}

func checkProvenance(p model.Provenance) error {
	if err := p.Validate(); err != nil {
		return fmt.Errorf("knowledge/store: %w", err)
	}
	return nil
}

// marshalAttributes renders an attributes map as the JSON stored in a
// row; nil renders as "{}" so readers never special-case NULL.
func marshalAttributes(m map[string]string) (string, error) {
	if len(m) == 0 {
		return "{}", nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("knowledge/store: marshal attributes: %w", err)
	}
	return string(b), nil
}

// unmarshalAttributes is the inverse; an empty column is an empty map.
func unmarshalAttributes(s string) (map[string]string, error) {
	if s == "" || s == "{}" {
		return map[string]string{}, nil
	}
	m := make(map[string]string)
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil, fmt.Errorf("knowledge/store: unmarshal attributes: %w", err)
	}
	return m, nil
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		// Only Provenance and []int64 are marshaled here; both are
		// always marshalable — a failure is a programmer error.
		panic(fmt.Sprintf("knowledge/store: marshal %T: %v", v, err))
	}
	return string(b)
}

func logMutation(ctx context.Context, tx *sql.Tx, kind, ref string, p model.Provenance) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO mutations (kind, ref, attempt, node, input_sha, at) VALUES (?, ?, ?, ?, ?, ?)`,
		kind, ref, p.Attempt, p.Node, p.InputSHA, p.At.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("knowledge/store: log mutation %s %s: %w", kind, ref, err)
	}
	return nil
}

// UpsertEntity inserts or refreshes an entity (importers mint stable IDs
// so re-ingestion is upsert). CreatedAt survives refreshes.
func (s *ScopeStore) UpsertEntity(ctx context.Context, w model.EntityWrite) error {
	now := s.now().UTC().Format(time.RFC3339Nano)
	tx, err := s.beginWrite(ctx, "upsert entity "+w.ID)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := upsertEntityTx(ctx, tx, w, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("knowledge/store: upsert entity %s: %w", w.ID, err)
	}
	return nil
}

// upsertEntityTx is the entity upsert core shared by UpsertEntity and
// ApplyBatch — one validation boundary, one SQL statement, one audit row.
func upsertEntityTx(ctx context.Context, tx *sql.Tx, w model.EntityWrite, now string) error {
	if w.ID == "" {
		return errors.New("knowledge/store: entity ID is required")
	}
	if w.Kind == "" {
		return fmt.Errorf("knowledge/store: entity %s: kind is required", w.ID)
	}
	if w.Name == "" {
		return fmt.Errorf("knowledge/store: entity %s: name is required", w.ID)
	}
	if err := checkProvenance(w.Provenance); err != nil {
		return err
	}
	attrs, err := marshalAttributes(w.Attributes)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO entities (id, kind, name, description, attributes_json, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   kind = excluded.kind, name = excluded.name,
		   description = excluded.description,
		   attributes_json = excluded.attributes_json,
		   updated_at = excluded.updated_at`,
		w.ID, w.Kind, w.Name, w.Description, attrs, now, now)
	if err != nil {
		return fmt.Errorf("knowledge/store: upsert entity %s: %w", w.ID, err)
	}
	// The FTS tier mirrors the entity text; delete+insert keeps the row
	// unique across refreshes.
	if _, err := tx.ExecContext(ctx, `DELETE FROM entities_fts WHERE entity_id = ?`, w.ID); err != nil {
		return fmt.Errorf("knowledge/store: upsert entity %s: %w", w.ID, err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO entities_fts (entity_id, name, description) VALUES (?, ?, ?)`,
		w.ID, w.Name, w.Description); err != nil {
		return fmt.Errorf("knowledge/store: upsert entity %s: %w", w.ID, err)
	}
	return logMutation(ctx, tx, "entity.upsert", w.ID, w.Provenance)
}

// Entity returns one entity by ID.
func (s *ScopeStore) Entity(ctx context.Context, id string) (model.Entity, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, kind, name, description, attributes_json, created_at, updated_at
		 FROM entities WHERE id = ?`, id)
	var e model.Entity
	var attrs, created, updated string
	if err := row.Scan(&e.ID, &e.Kind, &e.Name, &e.Description, &attrs, &created, &updated); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Entity{}, fmt.Errorf("knowledge/store: entity %q: %w", id, ErrNotFound)
		}
		return model.Entity{}, fmt.Errorf("knowledge/store: entity %q: %w", id, err)
	}
	attrsMap, err := unmarshalAttributes(attrs)
	if err != nil {
		return model.Entity{}, fmt.Errorf("knowledge/store: entity %q: %w", id, err)
	}
	e.Attributes = attrsMap
	if e.CreatedAt, err = time.Parse(time.RFC3339Nano, created); err != nil {
		return model.Entity{}, fmt.Errorf("knowledge/store: entity %q created_at: %w", id, err)
	}
	if e.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated); err != nil {
		return model.Entity{}, fmt.Errorf("knowledge/store: entity %q updated_at: %w", id, err)
	}
	return e, nil
}

// maxListLimit caps scope-wide listings: the read executors' cap
// discipline — a UI page must not be able to page in a whole sealed
// store with one unbounded query.
const maxListLimit = 500

// checkListLimit rejects limits outside 1..maxListLimit (validate
// external input exactly once — at the store's entry).
func checkListLimit(op string, limit int) error {
	if limit <= 0 || limit > maxListLimit {
		return fmt.Errorf("knowledge/store: %s: limit %d: want 1..%d", op, limit, maxListLimit)
	}
	return nil
}

// Entities lists the scope's entities, most recently updated first —
// the KS-4 read views' scope-wide listing (SearchEntities needs a query;
// this is the browse-all path).
func (s *ScopeStore) Entities(ctx context.Context, limit int) ([]model.Entity, error) {
	if err := checkListLimit("entities", limit); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, kind, name, description, attributes_json, created_at, updated_at
		 FROM entities ORDER BY updated_at DESC, created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("knowledge/store: entities: %w", err)
	}
	out, err := collectEntities(rows, map[string]bool{})
	_ = rows.Close()
	if err != nil {
		return nil, fmt.Errorf("knowledge/store: entities: %w", err)
	}
	return out, nil
}

// AllEntities lists the whole scope's entities, ordered by id — the
// scope-wide reads (analytics: op=dead-code; lifecycle: op=diff) that
// need the complete set rather than a page. Not subject to the
// page-list cap (same class as EntitiesWithAttribute).
func (s *ScopeStore) AllEntities(ctx context.Context) ([]model.Entity, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, kind, name, description, attributes_json, created_at, updated_at
		 FROM entities ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("knowledge/store: all entities: %w", err)
	}
	out, err := collectEntities(rows, map[string]bool{})
	_ = rows.Close()
	if err != nil {
		return nil, fmt.Errorf("knowledge/store: all entities: %w", err)
	}
	return out, nil
}

// EntitiesWithoutIncoming lists the entities that are the target of NO
// relation, ordered by (kind, name, id) — op=dead-code's candidate set.
// Which kinds are entry points (route/test/file/module) is the ops
// layer's policy, not the store's; parked edges live in
// pending_relations (their target is outside the scope, so they never
// make a local entity "referenced").
func (s *ScopeStore) EntitiesWithoutIncoming(ctx context.Context) ([]model.Entity, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT e.id, e.kind, e.name, e.description, e.attributes_json, e.created_at, e.updated_at
		 FROM entities e
		 WHERE NOT EXISTS (SELECT 1 FROM relations r WHERE r.to_id = e.id)
		 ORDER BY e.kind, e.name, e.id`)
	if err != nil {
		return nil, fmt.Errorf("knowledge/store: entities without incoming relations: %w", err)
	}
	out, err := collectEntities(rows, map[string]bool{})
	_ = rows.Close()
	if err != nil {
		return nil, fmt.Errorf("knowledge/store: entities without incoming relations: %w", err)
	}
	return out, nil
}

// UpsertRelation inserts or refreshes a directed edge.
func (s *ScopeStore) UpsertRelation(ctx context.Context, w model.RelationWrite) error {
	tx, err := s.beginWrite(ctx, fmt.Sprintf("upsert relation %s->%s %s", w.FromID, w.ToID, w.Kind))
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := upsertRelationTx(ctx, tx, w); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("knowledge/store: upsert relation %s->%s %s: %w", w.FromID, w.ToID, w.Kind, err)
	}
	return nil
}

// upsertRelationTx is the relation upsert core shared by UpsertRelation and
// ApplyBatch.
func upsertRelationTx(ctx context.Context, tx *sql.Tx, w model.RelationWrite) error {
	if w.FromID == "" || w.ToID == "" || w.Kind == "" {
		return errors.New("knowledge/store: relation needs fromID, toID, kind")
	}
	if err := checkProvenance(w.Provenance); err != nil {
		return err
	}
	attrs, err := marshalAttributes(w.Attributes)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO relations (from_id, to_id, kind, description, attributes_json, provenance_json)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(from_id, to_id, kind) DO UPDATE SET
		   description = excluded.description,
		   attributes_json = excluded.attributes_json,
		   provenance_json = excluded.provenance_json`,
		w.FromID, w.ToID, w.Kind, w.Description, attrs, mustJSON(w.Provenance))
	if err != nil {
		return fmt.Errorf("knowledge/store: upsert relation %s->%s %s: %w", w.FromID, w.ToID, w.Kind, err)
	}
	return logMutation(ctx, tx, "relation.upsert", w.FromID+"->"+w.ToID+":"+w.Kind, w.Provenance)
}

// ApplyBatch applies entity and relation upserts in ONE transaction — the
// deterministic importers' fast path. Per-row transactions cost a commit
// (fsync on the scope's network filesystem, JuiceFS) per row: the first
// live code-graph import (443 entities + their edges) was killed at the
// node's 12-minute bound still mid-`upsert entity`. The batch is
// all-or-nothing: any row's validation or SQL failure rolls the whole set
// back. Order is significant only in that entities must precede the
// relations that reference them (FK) — the caller supplies entities first,
// exactly as the per-row importers did.
func (s *ScopeStore) ApplyBatch(ctx context.Context, entities []model.EntityWrite, relations []model.RelationWrite) error {
	if len(entities) == 0 && len(relations) == 0 {
		return nil
	}
	now := s.now().UTC().Format(time.RFC3339Nano)
	tx, err := s.beginWrite(ctx, fmt.Sprintf("apply batch (%d entities, %d relations)", len(entities), len(relations)))
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, e := range entities {
		if err := upsertEntityTx(ctx, tx, e, now); err != nil {
			return err
		}
	}
	for _, r := range relations {
		if err := upsertRelationTx(ctx, tx, r); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("knowledge/store: apply batch: %w", err)
	}
	return nil
}

// RelationsFrom returns the edges leaving an entity (dossier reads).
func (s *ScopeStore) RelationsFrom(ctx context.Context, id string) ([]model.Relation, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT from_id, to_id, kind, description, attributes_json, provenance_json
		 FROM relations WHERE from_id = ? ORDER BY kind, to_id`, id)
	if err != nil {
		return nil, fmt.Errorf("knowledge/store: relations from %s: %w", id, err)
	}
	defer func() { _ = rows.Close() }()
	var out []model.Relation
	for rows.Next() {
		var r model.Relation
		var attrs, prov string
		if err := rows.Scan(&r.FromID, &r.ToID, &r.Kind, &r.Description, &attrs, &prov); err != nil {
			return nil, fmt.Errorf("knowledge/store: relations from %s: %w", id, err)
		}
		if r.Attributes, err = unmarshalAttributes(attrs); err != nil {
			return nil, fmt.Errorf("knowledge/store: relations from %s: %w", id, err)
		}
		if err := json.Unmarshal([]byte(prov), &r.Provenance); err != nil {
			return nil, fmt.Errorf("knowledge/store: relations from %s provenance: %w", id, err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("knowledge/store: relations from %s: %w", id, err)
	}
	return out, nil
}

// RelationsTo returns the edges entering an entity (dossier reads — the
// mirror of RelationsFrom).
func (s *ScopeStore) RelationsTo(ctx context.Context, id string) ([]model.Relation, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT from_id, to_id, kind, description, attributes_json, provenance_json
		 FROM relations WHERE to_id = ? ORDER BY kind, from_id`, id)
	if err != nil {
		return nil, fmt.Errorf("knowledge/store: relations to %s: %w", id, err)
	}
	defer func() { _ = rows.Close() }()
	var out []model.Relation
	for rows.Next() {
		var r model.Relation
		var attrs, prov string
		if err := rows.Scan(&r.FromID, &r.ToID, &r.Kind, &r.Description, &attrs, &prov); err != nil {
			return nil, fmt.Errorf("knowledge/store: relations to %s: %w", id, err)
		}
		if r.Attributes, err = unmarshalAttributes(attrs); err != nil {
			return nil, fmt.Errorf("knowledge/store: relations to %s: %w", id, err)
		}
		if err := json.Unmarshal([]byte(prov), &r.Provenance); err != nil {
			return nil, fmt.Errorf("knowledge/store: relations to %s provenance: %w", id, err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("knowledge/store: relations to %s: %w", id, err)
	}
	return out, nil
}

// AddFact lands a fact write through the conflict policy and persists
// the outcome: the fact row (created or refreshed), supersede/conflict
// annotations on competitors, and the decision record upsert. One
// transaction: a partially adjudicated conflict is corruption.
func (s *ScopeStore) AddFact(ctx context.Context, w model.FactWrite) (AddFactResult, error) {
	if w.SubjectID == "" || w.Predicate == "" || w.Object == "" {
		return AddFactResult{}, errors.New("knowledge/store: fact needs subjectID, predicate, object")
	}
	if !w.Origin.Valid() {
		return AddFactResult{}, fmt.Errorf("knowledge/store: fact origin %q invalid", w.Origin)
	}
	if err := checkProvenance(w.Provenance); err != nil {
		return AddFactResult{}, err
	}

	tx, err := s.beginWrite(ctx, "add fact")
	if err != nil {
		return AddFactResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// The subject must exist — import order is entities first.
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM entities WHERE id = ?`, w.SubjectID).Scan(&n); err != nil {
		return AddFactResult{}, fmt.Errorf("knowledge/store: add fact: %w", err)
	}
	if n == 0 {
		return AddFactResult{}, fmt.Errorf("knowledge/store: add fact: subject %q: %w", w.SubjectID, ErrNotFound)
	}

	live, err := liveFactsTx(ctx, tx, w.SubjectID, w.Predicate)
	if err != nil {
		return AddFactResult{}, err
	}
	record, err := recordTx(ctx, tx, w.SubjectID, w.Predicate)
	if err != nil {
		return AddFactResult{}, err
	}

	incoming := model.Fact{
		SubjectID:   w.SubjectID,
		Predicate:   w.Predicate,
		Object:      w.Object,
		Origin:      w.Origin,
		SourceRef:   w.SourceRef,
		EffectiveAt: w.EffectiveAt,
		Provenance:  w.Provenance,
	}
	res := conflicts.Evaluate(incoming, toCandidates(live), record)

	if res.HasIncoming && !res.IncomingIsWinner && res.WinnerID > 0 &&
		res.Rule == conflicts.RuleNoConflict {
		// Refresh: identical re-import — provenance moves forward, the
		// row and every adjudication stay as they are.
		if _, err := tx.ExecContext(ctx,
			`UPDATE facts SET provenance_json = ?, source_ref = ?, effective_at = ? WHERE id = ?`,
			mustJSON(w.Provenance), w.SourceRef, formatTime(w.EffectiveAt), res.WinnerID); err != nil {
			return AddFactResult{}, fmt.Errorf("knowledge/store: refresh fact %d: %w", res.WinnerID, err)
		}
		if err := logMutation(ctx, tx, "fact.refresh", fmt.Sprintf("%d", res.WinnerID), w.Provenance); err != nil {
			return AddFactResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return AddFactResult{}, fmt.Errorf("knowledge/store: add fact: %w", err)
		}
		return AddFactResult{FactID: res.WinnerID, Action: "refreshed", Resolution: res}, nil
	}

	// Insert the incoming row with the status the policy decided.
	status := res.IncomingStatus
	if !res.HasIncoming {
		return AddFactResult{}, errors.New("knowledge/store: add fact: policy returned no incoming status")
	}
	ins, err := tx.ExecContext(ctx,
		`INSERT INTO facts (subject_id, predicate, object, origin, source_ref, effective_at, status, superseded_by, created_at, provenance_json)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		w.SubjectID, w.Predicate, w.Object, string(w.Origin), w.SourceRef, formatTime(w.EffectiveAt),
		string(status), nullableSupersededBy(res), s.now().UTC().Format(time.RFC3339Nano), mustJSON(w.Provenance))
	if err != nil {
		return AddFactResult{}, fmt.Errorf("knowledge/store: add fact: %w", err)
	}
	factID, err := ins.LastInsertId()
	if err != nil {
		return AddFactResult{}, fmt.Errorf("knowledge/store: add fact: %w", err)
	}

	// Annotate competitors: losers point at the winner; ambiguity peers
	// all carry conflicting.
	for _, id := range res.SupersededIDs {
		if _, err := tx.ExecContext(ctx,
			`UPDATE facts SET status = ?, superseded_by = ? WHERE id = ?`,
			string(model.StatusSuperseded), winnerFor(res, factID), id); err != nil {
			return AddFactResult{}, fmt.Errorf("knowledge/store: supersede fact %d: %w", id, err)
		}
	}
	for _, id := range res.ConflictingIDs {
		if _, err := tx.ExecContext(ctx,
			`UPDATE facts SET status = ? WHERE id = ?`,
			string(model.StatusConflicting), id); err != nil {
			return AddFactResult{}, fmt.Errorf("knowledge/store: conflict-mark fact %d: %w", id, err)
		}
	}

	if err := s.persistRecord(ctx, tx, res, record, w.SubjectID, w.Predicate, factID, w.Provenance); err != nil {
		return AddFactResult{}, err
	}

	if err := logMutation(ctx, tx, "fact.add", fmt.Sprintf("%d", factID), w.Provenance); err != nil {
		return AddFactResult{}, err
	}
	if res.Rule != conflicts.RuleNoConflict {
		if err := logMutation(ctx, tx, "adjudicate."+res.Rule, w.SubjectID+"/"+w.Predicate, w.Provenance); err != nil {
			return AddFactResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return AddFactResult{}, fmt.Errorf("knowledge/store: add fact: %w", err)
	}

	out := AddFactResult{FactID: factID, Action: "created", Resolution: res}
	if res.IncomingIsWinner {
		res.WinnerID = factID
		out.Resolution = res
	}
	return out, nil
}

// winnerFor resolves the superseded_by pointer: the new row's ID when
// the incoming fact won (assigned post-insert), the winner's own ID
// otherwise.
func winnerFor(res conflicts.Resolution, incomingID int64) any {
	if res.IncomingIsWinner {
		return incomingID
	}
	return res.WinnerID
}

// nullableSupersededBy renders the incoming row's superseded_by: set
// when the incoming fact lost to an existing winner.
func nullableSupersededBy(res conflicts.Resolution) any {
	if !res.IncomingIsWinner && res.WinnerID > 0 && res.IncomingStatus == model.StatusSuperseded {
		return res.WinnerID
	}
	return nil
}

// persistRecord upserts the decision record for the subject+predicate
// from the resolution. Beside-decision extends the surviving record's
// competitors instead of replacing it (the decision stands).
func (s *ScopeStore) persistRecord(ctx context.Context, tx *sql.Tx, res conflicts.Resolution, prev *model.DecisionRecord, subjectID, predicate string, incomingID int64, prov model.Provenance) error {
	rec := model.DecisionRecord{
		SubjectID:  subjectID,
		Predicate:  predicate,
		Rule:       res.Rule,
		Reason:     res.Reason,
		CreatedAt:  s.now(),
		Provenance: prov,
	}
	switch res.Rule {
	case conflicts.RuleNoConflict:
		if res.IncomingIsWinner {
			return nil // no conflict, no record
		}
		// Identical refresh — handled before persistence; nothing here.
		return nil
	case conflicts.RuleBesideDecision:
		// Extend the surviving record; never rewrite its decision.
		if prev == nil {
			return fmt.Errorf("knowledge/store: beside-decision without surviving record on %s/%s", subjectID, predicate)
		}
		rec = *prev
		if !containsInt64(rec.CompetitorIDs, incomingID) {
			rec.CompetitorIDs = append(rec.CompetitorIDs, incomingID)
		}
		rec.Provenance = prov
		return writeRecord(ctx, tx, rec)
	case conflicts.RuleAmbiguous:
		rec.AcceptedFactID = 0
		rec.AmbiguousIDs = append(append([]int64{}, res.AmbiguousIDs...), incomingID)
		rec.CompetitorIDs = append(append(rec.CompetitorIDs, res.ConflictingIDs...), incomingID)
	case conflicts.RuleRejudged:
		// Persisted via ReconcileSurvivors, not AddFact.
		return nil
	default:
		// origin-rank / recency: the incoming fact won or lost to an
		// existing fact without a standing record.
		if res.IncomingIsWinner {
			rec.AcceptedFactID = incomingID
		} else {
			rec.AcceptedFactID = res.WinnerID
		}
		rec.CompetitorIDs = append(append([]int64{}, res.SupersededIDs...), incomingID)
	}
	return writeRecord(ctx, tx, rec)
}

// writeRecord upserts one decision record row.
func writeRecord(ctx context.Context, tx *sql.Tx, rec model.DecisionRecord) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO decision_records (subject_id, predicate, accepted_fact_id, rule, reason, competitor_ids_json, ambiguous_ids_json, created_at, provenance_json)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(subject_id, predicate) DO UPDATE SET
		   accepted_fact_id = excluded.accepted_fact_id,
		   rule = excluded.rule, reason = excluded.reason,
		   competitor_ids_json = excluded.competitor_ids_json,
		   ambiguous_ids_json = excluded.ambiguous_ids_json,
		   created_at = excluded.created_at,
		   provenance_json = excluded.provenance_json`,
		rec.SubjectID, rec.Predicate, nullableID(rec.AcceptedFactID), rec.Rule, rec.Reason,
		mustJSON(rec.CompetitorIDs), mustJSON(rec.AmbiguousIDs),
		rec.CreatedAt.UTC().Format(time.RFC3339Nano), mustJSON(rec.Provenance))
	if err != nil {
		return fmt.Errorf("knowledge/store: write decision record %s/%s: %w", rec.SubjectID, rec.Predicate, err)
	}
	return nil
}

func nullableID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

// Fact returns one fact by ID, any status.
func (s *ScopeStore) Fact(ctx context.Context, id int64) (model.Fact, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+factCols+` FROM facts WHERE id = ?`, id)
	f, err := scanFact(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Fact{}, fmt.Errorf("knowledge/store: fact %d: %w", id, ErrNotFound)
		}
		return model.Fact{}, fmt.Errorf("knowledge/store: fact %d: %w", id, err)
	}
	return f, nil
}

// FactsFor returns every fact on a subject, any status — consumers
// filter (retrieval surfaces the winner and mentions the losers).
func (s *ScopeStore) FactsFor(ctx context.Context, subjectID string) ([]model.Fact, error) {
	return s.factsQuery(ctx, `SELECT `+factCols+` FROM facts WHERE subject_id = ? ORDER BY id`, subjectID)
}

// ConflictingFacts returns the conflicts queue — every fact the policy
// could not adjudicate (ADR-0028 §5.3), newest first — for the KS-4
// view that surfaces unresolved ties. Ordered by id, not created_at:
// ids are insertion order (facts are never deleted) and RFC3339Nano's
// variable-length fraction does not sort lexicographically.
func (s *ScopeStore) ConflictingFacts(ctx context.Context, limit int) ([]model.Fact, error) {
	if err := checkListLimit("conflicting facts", limit); err != nil {
		return nil, err
	}
	return s.factsQuery(ctx,
		`SELECT `+factCols+` FROM facts WHERE status = ? ORDER BY id DESC LIMIT ?`,
		string(model.StatusConflicting), limit)
}

// liveFactsTx is FactsFor restricted to non-settled statuses, inside a
// transaction.
func liveFactsTx(ctx context.Context, tx *sql.Tx, subjectID, predicate string) ([]model.Fact, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT `+factCols+` FROM facts
		 WHERE subject_id = ? AND predicate = ? AND status IN (?, ?) ORDER BY id`,
		subjectID, predicate, string(model.StatusCurrent), string(model.StatusConflicting))
	if err != nil {
		return nil, fmt.Errorf("knowledge/store: live facts %s/%s: %w", subjectID, predicate, err)
	}
	defer func() { _ = rows.Close() }()
	var out []model.Fact
	for rows.Next() {
		f, err := scanFact(rows)
		if err != nil {
			return nil, fmt.Errorf("knowledge/store: live facts %s/%s: %w", subjectID, predicate, err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *ScopeStore) factsQuery(ctx context.Context, query string, args ...any) ([]model.Fact, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("knowledge/store: facts query: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []model.Fact
	for rows.Next() {
		f, err := scanFact(rows)
		if err != nil {
			return nil, fmt.Errorf("knowledge/store: facts query: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

const factCols = `id, subject_id, predicate, object, origin, source_ref, effective_at, status, superseded_by, created_at, provenance_json`

type rowScanner interface{ Scan(dest ...any) error }

func scanFact(r rowScanner) (model.Fact, error) {
	var f model.Fact
	var origin, effective, status, created, prov string
	var supersededBy sql.NullInt64
	if err := r.Scan(&f.ID, &f.SubjectID, &f.Predicate, &f.Object, &origin, &f.SourceRef,
		&effective, &status, &supersededBy, &created, &prov); err != nil {
		return model.Fact{}, err
	}
	f.Origin = model.Origin(origin)
	f.Status = model.Status(status)
	if supersededBy.Valid {
		f.SupersededBy = supersededBy.Int64
	}
	var err error
	if f.EffectiveAt, err = parseTime(effective); err != nil {
		return model.Fact{}, fmt.Errorf("effective_at: %w", err)
	}
	if f.CreatedAt, err = time.Parse(time.RFC3339Nano, created); err != nil {
		return model.Fact{}, fmt.Errorf("created_at: %w", err)
	}
	if err := json.Unmarshal([]byte(prov), &f.Provenance); err != nil {
		return model.Fact{}, fmt.Errorf("provenance: %w", err)
	}
	return f, nil
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("knowledge/store: %w", err)
	}
	return t, nil
}

// DecisionRecord returns the current adjudication for a subject+
// predicate, or nil when none stands.
func (s *ScopeStore) DecisionRecord(ctx context.Context, subjectID, predicate string) (*model.DecisionRecord, error) {
	return recordTx(ctx, s.db, subjectID, predicate)
}

// recordTx accepts either *sql.Tx or *sql.DB — both satisfy the query
// interface used here.
type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func recordTx(ctx context.Context, q querier, subjectID, predicate string) (*model.DecisionRecord, error) {
	row := q.QueryRowContext(ctx,
		`SELECT subject_id, predicate, accepted_fact_id, rule, reason, competitor_ids_json, ambiguous_ids_json, created_at, provenance_json
		 FROM decision_records WHERE subject_id = ? AND predicate = ?`, subjectID, predicate)
	var rec model.DecisionRecord
	var accepted sql.NullInt64
	var competitorsJSON, ambiguousJSON, created, prov string
	err := row.Scan(&rec.SubjectID, &rec.Predicate, &accepted, &rec.Rule, &rec.Reason,
		&competitorsJSON, &ambiguousJSON, &created, &prov)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("knowledge/store: decision record %s/%s: %w", subjectID, predicate, err)
	}
	if accepted.Valid {
		rec.AcceptedFactID = accepted.Int64
	}
	if err := json.Unmarshal([]byte(competitorsJSON), &rec.CompetitorIDs); err != nil {
		return nil, fmt.Errorf("knowledge/store: decision record %s/%s competitors: %w", subjectID, predicate, err)
	}
	if err := json.Unmarshal([]byte(ambiguousJSON), &rec.AmbiguousIDs); err != nil {
		return nil, fmt.Errorf("knowledge/store: decision record %s/%s ambiguous: %w", subjectID, predicate, err)
	}
	if rec.CreatedAt, err = time.Parse(time.RFC3339Nano, created); err != nil {
		return nil, fmt.Errorf("knowledge/store: decision record %s/%s created_at: %w", subjectID, predicate, err)
	}
	if err := json.Unmarshal([]byte(prov), &rec.Provenance); err != nil {
		return nil, fmt.Errorf("knowledge/store: decision record %s/%s provenance: %w", subjectID, predicate, err)
	}
	return &rec, nil
}

// RetractBySource marks every fact read from sourceRef as retracted —
// the import path's source-driven act when a page or document no longer
// contains them. Rows stay (never delete); ReconcileSurvivors then
// settles any decision that lost its accepted fact.
func (s *ScopeStore) RetractBySource(ctx context.Context, sourceRef string, prov model.Provenance) (int64, error) {
	if sourceRef == "" {
		return 0, errors.New("knowledge/store: retract: sourceRef is required")
	}
	if err := checkProvenance(prov); err != nil {
		return 0, err
	}
	tx, err := s.beginWrite(ctx, "retract by source "+sourceRef)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx,
		`UPDATE facts SET status = ? WHERE source_ref = ? AND status IN (?, ?)`,
		string(model.StatusRetracted), sourceRef, string(model.StatusCurrent), string(model.StatusConflicting))
	if err != nil {
		return 0, fmt.Errorf("knowledge/store: retract by source %s: %w", sourceRef, err)
	}
	n, _ := res.RowsAffected()
	if err := logMutation(ctx, tx, "fact.retract", sourceRef, prov); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("knowledge/store: retract by source %s: %w", sourceRef, err)
	}
	return n, nil
}

// ReconcileSurvivors walks every decision record and applies the
// survival semantics (cognee's port): keep while the accepted fact is
// live; drop when nothing remains on the subject+predicate; replace by
// re-adjudicating over the survivors.
func (s *ScopeStore) ReconcileSurvivors(ctx context.Context, prov model.Provenance) error {
	if err := checkProvenance(prov); err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT subject_id, predicate, accepted_fact_id, rule, reason, competitor_ids_json, ambiguous_ids_json, created_at, provenance_json
		 FROM decision_records`)
	if err != nil {
		return fmt.Errorf("knowledge/store: reconcile: %w", err)
	}
	var records []model.DecisionRecord
	for rows.Next() {
		rec, err := scanRecord(rows)
		if err != nil {
			_ = rows.Close()
			return fmt.Errorf("knowledge/store: reconcile: %w", err)
		}
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("knowledge/store: reconcile: %w", err)
	}
	_ = rows.Close()

	for _, rec := range records {
		live, err := s.factsQuery(ctx,
			`SELECT `+factCols+` FROM facts
			 WHERE subject_id = ? AND predicate = ? AND status IN (?, ?) ORDER BY id`,
			rec.SubjectID, rec.Predicate, string(model.StatusCurrent), string(model.StatusConflicting))
		if err != nil {
			return fmt.Errorf("knowledge/store: reconcile %s/%s: %w", rec.SubjectID, rec.Predicate, err)
		}
		action, survivors := conflicts.Reconcile(rec, live)
		switch action {
		case conflicts.ReconcileKeep:
			continue
		case conflicts.ReconcileDrop:
			if _, err := s.db.ExecContext(ctx,
				`DELETE FROM decision_records WHERE subject_id = ? AND predicate = ?`,
				rec.SubjectID, rec.Predicate); err != nil {
				return fmt.Errorf("knowledge/store: reconcile drop %s/%s: %w", rec.SubjectID, rec.Predicate, err)
			}
			if _, err := s.db.ExecContext(ctx,
				`INSERT INTO mutations (kind, ref, attempt, node, input_sha, at) VALUES (?, ?, ?, ?, ?, ?)`,
				"adjudicate.drop", rec.SubjectID+"/"+rec.Predicate, prov.Attempt, prov.Node, prov.InputSHA, prov.At.UTC().Format(time.RFC3339Nano)); err != nil {
				return fmt.Errorf("knowledge/store: reconcile drop log %s/%s: %w", rec.SubjectID, rec.Predicate, err)
			}
		case conflicts.ReconcileReplace:
			res := conflicts.Readjudicate(survivors, rec.SubjectID, rec.Predicate)
			tx, err := s.beginWrite(ctx, fmt.Sprintf("reconcile replace %s/%s", rec.SubjectID, rec.Predicate))
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			newRec := model.DecisionRecord{
				SubjectID:      rec.SubjectID,
				Predicate:      rec.Predicate,
				AcceptedFactID: res.WinnerID,
				Rule:           res.Rule,
				Reason:         res.Reason,
				CreatedAt:      s.now(),
				Provenance:     prov,
			}
			if res.WinnerID > 0 {
				// The re-adjudicated winner may itself have been sitting in
				// a conflicting set — promote it explicitly.
				if _, err := tx.ExecContext(ctx,
					`UPDATE facts SET status = ?, superseded_by = NULL WHERE id = ?`,
					string(model.StatusCurrent), res.WinnerID); err != nil {
					return fmt.Errorf("knowledge/store: reconcile promote %d: %w", res.WinnerID, err)
				}
				for _, id := range res.SupersededIDs {
					if _, err := tx.ExecContext(ctx,
						`UPDATE facts SET status = ?, superseded_by = ? WHERE id = ?`,
						string(model.StatusSuperseded), res.WinnerID, id); err != nil {
						return fmt.Errorf("knowledge/store: reconcile supersede %d: %w", id, err)
					}
				}
				newRec.CompetitorIDs = append(append([]int64{}, res.SupersededIDs...), res.WinnerID)
			} else {
				// Re-adjudication landed in ambiguity again: everyone stays
				// conflicting and surfaced.
				for _, id := range res.ConflictingIDs {
					if _, err := tx.ExecContext(ctx,
						`UPDATE facts SET status = ? WHERE id = ?`,
						string(model.StatusConflicting), id); err != nil {
						return fmt.Errorf("knowledge/store: reconcile conflict-mark %d: %w", id, err)
					}
				}
				newRec.AmbiguousIDs = res.AmbiguousIDs
				newRec.CompetitorIDs = append([]int64{}, res.ConflictingIDs...)
			}
			if err := writeRecord(ctx, tx, newRec); err != nil {
				return err
			}
			if err := logMutation(ctx, tx, "adjudicate."+res.Rule, rec.SubjectID+"/"+rec.Predicate, prov); err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return fmt.Errorf("knowledge/store: reconcile replace %s/%s: %w", rec.SubjectID, rec.Predicate, err)
			}
		}
	}
	return nil
}

func scanRecord(r rowScanner) (model.DecisionRecord, error) {
	var rec model.DecisionRecord
	var accepted sql.NullInt64
	var competitorsJSON, ambiguousJSON, created, prov string
	err := r.Scan(&rec.SubjectID, &rec.Predicate, &accepted, &rec.Rule, &rec.Reason,
		&competitorsJSON, &ambiguousJSON, &created, &prov)
	if err != nil {
		return model.DecisionRecord{}, err
	}
	if accepted.Valid {
		rec.AcceptedFactID = accepted.Int64
	}
	if err := json.Unmarshal([]byte(competitorsJSON), &rec.CompetitorIDs); err != nil {
		return model.DecisionRecord{}, fmt.Errorf("competitors: %w", err)
	}
	if err := json.Unmarshal([]byte(ambiguousJSON), &rec.AmbiguousIDs); err != nil {
		return model.DecisionRecord{}, fmt.Errorf("ambiguous: %w", err)
	}
	if rec.CreatedAt, err = time.Parse(time.RFC3339Nano, created); err != nil {
		return model.DecisionRecord{}, fmt.Errorf("created_at: %w", err)
	}
	if err := json.Unmarshal([]byte(prov), &rec.Provenance); err != nil {
		return model.DecisionRecord{}, fmt.Errorf("provenance: %w", err)
	}
	return rec, nil
}

func collectEntities(rows *sql.Rows, seen map[string]bool) ([]model.Entity, error) {
	var out []model.Entity
	for rows.Next() {
		var e model.Entity
		var attrs, created, updated string
		if err := rows.Scan(&e.ID, &e.Kind, &e.Name, &e.Description, &attrs, &created, &updated); err != nil {
			return nil, err
		}
		if seen[e.ID] {
			continue
		}
		seen[e.ID] = true
		var err error
		if e.Attributes, err = unmarshalAttributes(attrs); err != nil {
			return nil, err
		}
		if e.CreatedAt, err = time.Parse(time.RFC3339Nano, created); err != nil {
			return nil, fmt.Errorf("created_at: %w", err)
		}
		if e.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated); err != nil {
			return nil, fmt.Errorf("updated_at: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// PutVector stores one embedding for an entity description or page
// prose chunk (the tier's scope rule, ADR-0028 §3 — callers pass
// ref_kind "entity.description" or "prose"; a symbol ref is rejected).
func (s *ScopeStore) PutVector(ctx context.Context, refKind, refID string, vec []float32, prov model.Provenance) error {
	if refKind != "entity.description" && refKind != "prose" {
		return fmt.Errorf("knowledge/store: vector ref_kind %q: want entity.description or prose (symbols stay graph-first)", refKind)
	}
	if refID == "" {
		return errors.New("knowledge/store: vector refID is required")
	}
	if len(vec) == 0 {
		return errors.New("knowledge/store: vector is empty")
	}
	if err := checkProvenance(prov); err != nil {
		return err
	}
	blob := encodeVector(vec)
	// The upsert and its audit row share one transaction, like every
	// other mutator — a vector overwrite with no mutation log entry is a
	// blind spot in the scope's audit chain.
	tx, err := s.beginWrite(ctx, fmt.Sprintf("put vector %s/%s", refKind, refID))
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO vectors (ref_kind, ref_id, dim, embedding) VALUES (?, ?, ?, ?)
		 ON CONFLICT(ref_kind, ref_id) DO UPDATE SET dim = excluded.dim, embedding = excluded.embedding`,
		refKind, refID, len(vec), blob); err != nil {
		return fmt.Errorf("knowledge/store: put vector %s/%s: %w", refKind, refID, err)
	}
	if err := logMutation(ctx, tx, "vector.put", refKind+"/"+refID, prov); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("knowledge/store: put vector %s/%s: %w", refKind, refID, err)
	}
	return nil
}

// SimilarVectors scans the tier for cosine similarity above a floor
// (brute force by design — fleet scale is hundreds, not millions;
// ADR-0028 §2). Zero-norm rows are skipped: cosine is undefined there.
func (s *ScopeStore) SimilarVectors(ctx context.Context, refKind string, query []float32, limit int) ([]VectorHit, error) {
	if len(query) == 0 {
		return nil, errors.New("knowledge/store: similarity query vector is empty")
	}
	if limit <= 0 {
		limit = 10
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT ref_kind, ref_id, dim, embedding FROM vectors WHERE ref_kind = ?`, refKind)
	if err != nil {
		return nil, fmt.Errorf("knowledge/store: similarity scan: %w", err)
	}
	defer func() { _ = rows.Close() }()
	qn := norm(query)
	if qn == 0 {
		return nil, errors.New("knowledge/store: similarity query vector is zero-norm")
	}
	var hits []VectorHit
	for rows.Next() {
		var hit VectorHit
		var dim int
		var blob []byte
		if err := rows.Scan(&hit.RefKind, &hit.RefID, &dim, &blob); err != nil {
			return nil, fmt.Errorf("knowledge/store: similarity scan: %w", err)
		}
		vec, err := decodeVector(blob, dim)
		if err != nil {
			return nil, fmt.Errorf("knowledge/store: similarity scan %s/%s: %w", hit.RefKind, hit.RefID, err)
		}
		vn := norm(vec)
		if vn == 0 {
			continue
		}
		if len(vec) != len(query) {
			// Different embedder generations must not silently compare;
			// a mismatch is an ingest bug (crash loudly, per the house
			// rules' programmer-error lane).
			return nil, fmt.Errorf("knowledge/store: similarity: vector %s/%s dim %d != query dim %d",
				hit.RefKind, hit.RefID, len(vec), len(query))
		}
		hit.Similarity = float64(dot(query, vec)) / (float64(qn) * float64(vn))
		hits = append(hits, hit)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("knowledge/store: similarity scan: %w", err)
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].Similarity > hits[j].Similarity })
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

func encodeVector(vec []float32) []byte {
	blob := make([]byte, 4*len(vec))
	for i, v := range vec {
		binary.LittleEndian.PutUint32(blob[i*4:], math.Float32bits(v))
	}
	return blob
}

func decodeVector(blob []byte, dim int) ([]float32, error) {
	if len(blob) != 4*dim {
		return nil, fmt.Errorf("vector blob %d bytes != dim %d", len(blob), dim)
	}
	vec := make([]float32, dim)
	for i := range vec {
		vec[i] = math.Float32frombits(binary.LittleEndian.Uint32(blob[i*4:]))
	}
	return vec, nil
}

func dot(a, b []float32) float32 {
	var s float32
	for i := range a {
		s += a[i] * b[i]
	}
	return s
}

func norm(v []float32) float64 {
	return math.Sqrt(float64(dot(v, v)))
}

// Stats reads the scope summary.
func (s *ScopeStore) Stats(ctx context.Context) (Stats, error) {
	var st Stats
	count := func(query string, dst *int64) error {
		if err := s.db.QueryRowContext(ctx, query).Scan(dst); err != nil {
			return fmt.Errorf("knowledge/store: stats: %w", err)
		}
		return nil
	}
	for _, c := range []struct {
		q string
		d *int64
	}{
		{`SELECT COUNT(*) FROM entities`, &st.Entities},
		{`SELECT COUNT(*) FROM relations`, &st.Relations},
		{`SELECT COUNT(*) FROM facts WHERE status = 'current'`, &st.FactsCurrent},
		{`SELECT COUNT(*) FROM facts WHERE status = 'superseded'`, &st.FactsSuperseded},
		{`SELECT COUNT(*) FROM facts WHERE status = 'conflicting'`, &st.FactsConflicting},
		{`SELECT COUNT(*) FROM facts WHERE status = 'retracted'`, &st.FactsRetracted},
		{`SELECT COUNT(*) FROM decision_records`, &st.DecisionRecords},
		{`SELECT COUNT(*) FROM mutations`, &st.Mutations},
	} {
		if err := count(c.q, c.d); err != nil {
			return Stats{}, err
		}
	}
	return st, nil
}

// Mutation is one row of the store's audit log as the Attempt evidence
// join reads it (ADR-0028 §2): every logged mutation carries the
// Provenance of the graph node that made it, so an Implementation
// Attempt's Node Result Envelope References join 1:1 to these rows on
// (attempt, node, input_sha). Until KS-2 this table had no reader.
type Mutation struct {
	ID       int64
	Kind     string // entity.upsert | relation.upsert | fact.add | fact.refresh | fact.retract | adjudicate.<rule> | adjudicate.drop
	Ref      string // the kind's subject (entity ID, fact ID, sourceRef, subject/predicate)
	Attempt  string
	Node     string
	InputSHA string
	At       time.Time
}

// MutationsFor returns the audit rows one node execution produced,
// ordered by id (commit order) — the store-side half of the Attempt
// evidence join. The knowledge-write executor reads this after its
// mutation so the References it reports are the rows the store ACTUALLY
// logged (adjudication rows included), never the executor's intent.
func (s *ScopeStore) MutationsFor(ctx context.Context, prov model.Provenance) ([]Mutation, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, kind, ref, attempt, node, input_sha, at FROM mutations
		 WHERE attempt = ? AND node = ? AND input_sha = ? ORDER BY id`,
		prov.Attempt, prov.Node, prov.InputSHA)
	if err != nil {
		return nil, fmt.Errorf("knowledge/store: mutations for %s/%s: %w", prov.Attempt, prov.Node, err)
	}
	defer func() { _ = rows.Close() }()
	var out []Mutation
	for rows.Next() {
		var m Mutation
		var at string
		if err := rows.Scan(&m.ID, &m.Kind, &m.Ref, &m.Attempt, &m.Node, &m.InputSHA, &at); err != nil {
			return nil, fmt.Errorf("knowledge/store: scan mutation: %w", err)
		}
		if m.At, err = parseTime(at); err != nil {
			return nil, fmt.Errorf("knowledge/store: mutation %d at: %w", m.ID, err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("knowledge/store: mutations: %w", err)
	}
	return out, nil
}

// containsInt64 reports whether ids holds id.
func containsInt64(ids []int64, id int64) bool {
	for _, v := range ids {
		if v == id {
			return true
		}
	}
	return false
}

func toCandidates(live []model.Fact) []conflicts.Candidate {
	c := make([]conflicts.Candidate, 0, len(live))
	for _, f := range live {
		c = append(c, conflicts.Candidate{Fact: f})
	}
	return c
}

// EntityKindCounts returns the entity population per kind — the
// graph_query overview's shape line (KS-8). One GROUP BY; a scope with
// no entities returns an empty map, not an error.
func (s *ScopeStore) EntityKindCounts(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT kind, COUNT(*) FROM entities GROUP BY kind ORDER BY kind`)
	if err != nil {
		return nil, fmt.Errorf("knowledge/store: entity kind counts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int{}
	for rows.Next() {
		var kind string
		var n int
		if err := rows.Scan(&kind, &n); err != nil {
			return nil, fmt.Errorf("knowledge/store: entity kind counts: %w", err)
		}
		out[kind] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("knowledge/store: entity kind counts: %w", err)
	}
	return out, nil
}

// RelationKindCounts returns the edge population per kind — the
// graph_query overview's routes line (KS-8).
func (s *ScopeStore) RelationKindCounts(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT kind, COUNT(*) FROM relations GROUP BY kind ORDER BY kind`)
	if err != nil {
		return nil, fmt.Errorf("knowledge/store: relation kind counts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int{}
	for rows.Next() {
		var kind string
		var n int
		if err := rows.Scan(&kind, &n); err != nil {
			return nil, fmt.Errorf("knowledge/store: relation kind counts: %w", err)
		}
		out[kind] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("knowledge/store: relation kind counts: %w", err)
	}
	return out, nil
}

// RelationsByKind lists edges of one kind, capped (graph_query routes —
// the matched-route map). The cap is caller-owned and enforced here;
// rows beyond it are not read.
func (s *ScopeStore) RelationsByKind(ctx context.Context, kind string, limit int) ([]model.Relation, error) {
	if limit < 1 {
		return nil, fmt.Errorf("knowledge/store: relations by kind %s: limit must be ≥ 1 (got %d)", kind, limit)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT from_id, to_id, kind, description, attributes_json, provenance_json
		 FROM relations WHERE kind = ? ORDER BY from_id, to_id LIMIT ?`, kind, limit)
	if err != nil {
		return nil, fmt.Errorf("knowledge/store: relations by kind %s: %w", kind, err)
	}
	defer func() { _ = rows.Close() }()
	var out []model.Relation
	for rows.Next() {
		var r model.Relation
		var attrs, prov string
		if err := rows.Scan(&r.FromID, &r.ToID, &r.Kind, &r.Description, &attrs, &prov); err != nil {
			return nil, fmt.Errorf("knowledge/store: relations by kind %s: %w", kind, err)
		}
		if r.Attributes, err = unmarshalAttributes(attrs); err != nil {
			return nil, fmt.Errorf("knowledge/store: relations by kind %s: %w", kind, err)
		}
		if err := json.Unmarshal([]byte(prov), &r.Provenance); err != nil {
			return nil, fmt.Errorf("knowledge/store: relations by kind %s provenance: %w", kind, err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("knowledge/store: relations by kind %s: %w", kind, err)
	}
	return out, nil
}

// AllRelations lists every edge of the scope ordered by (from, to,
// kind) — the scope-wide reads (analytics: op=cycles; lifecycle:
// op=diff) that walk the whole edge set rather than one kind's page.
func (s *ScopeStore) AllRelations(ctx context.Context) ([]model.Relation, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT from_id, to_id, kind, description, attributes_json, provenance_json
		 FROM relations ORDER BY from_id, to_id, kind`)
	if err != nil {
		return nil, fmt.Errorf("knowledge/store: all relations: %w", err)
	}
	out, err := scanRelations(rows, "all relations")
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	return out, nil
}

// scanRelations decodes a relations SELECT in the canonical column
// order (from_id, to_id, kind, description, attributes_json,
// provenance_json) — one scanner for every relation listing.
func scanRelations(rows *sql.Rows, op string) ([]model.Relation, error) {
	var out []model.Relation
	for rows.Next() {
		var r model.Relation
		var attrs, prov string
		if err := rows.Scan(&r.FromID, &r.ToID, &r.Kind, &r.Description, &attrs, &prov); err != nil {
			return nil, fmt.Errorf("knowledge/store: %s: %w", op, err)
		}
		var err error
		if r.Attributes, err = unmarshalAttributes(attrs); err != nil {
			return nil, fmt.Errorf("knowledge/store: %s: %w", op, err)
		}
		if err := json.Unmarshal([]byte(prov), &r.Provenance); err != nil {
			return nil, fmt.Errorf("knowledge/store: %s provenance: %w", op, err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("knowledge/store: %s: %w", op, err)
	}
	return out, nil
}

// EntityAttributeValues returns the distinct, non-empty values of one
// entity attribute across the scope, sorted. The importer identity guard
// reads it: a scope whose entities carry a foreign `ingested_repo` was
// folded from another repo's slug (slug folds collide) — the importer
// must refuse to merge two repos' graphs, and the store answers WITHOUT
// the list cap (this is a scope-wide invariant check, not a page read).
func (s *ScopeStore) EntityAttributeValues(ctx context.Context, key string) ([]string, error) {
	if key == "" {
		return nil, errors.New("knowledge/store: entity attribute values: key is required")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT attributes_json FROM entities`)
	if err != nil {
		return nil, fmt.Errorf("knowledge/store: entity attribute values %s: %w", key, err)
	}
	defer func() { _ = rows.Close() }()
	seen := map[string]bool{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("knowledge/store: entity attribute values %s: %w", key, err)
		}
		attrs, err := unmarshalAttributes(raw)
		if err != nil {
			return nil, fmt.Errorf("knowledge/store: entity attribute values %s: %w", key, err)
		}
		if v := attrs[key]; v != "" {
			seen[v] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("knowledge/store: entity attribute values %s: %w", key, err)
	}
	out := make([]string, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	sort.Strings(out)
	return out, nil
}

// PruneRelations deletes every relation of kind whose (from,to) is not in
// keep — the deterministic structural re-import path (wiki, ADR-0028 §3):
// the snapshot IS the edge set for its kinds, so re-import replaces
// instead of appending. keep is keyed by RelationKey(from, to). Each
// deleted row is logged in the audit chain (relation.prune) under prov,
// exactly like an upsert. Returns the number of deleted rows.
func (s *ScopeStore) PruneRelations(ctx context.Context, kind string, keep map[string]bool, prov model.Provenance) (int, error) {
	if kind == "" {
		return 0, errors.New("knowledge/store: pruned relation kind is required")
	}
	if err := checkProvenance(prov); err != nil {
		return 0, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT from_id, to_id FROM relations WHERE kind = ? ORDER BY from_id, to_id`, kind)
	if err != nil {
		return 0, fmt.Errorf("knowledge/store: prune relations %s: %w", kind, err)
	}
	var stale [][2]string
	for rows.Next() {
		var from, to string
		if err := rows.Scan(&from, &to); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("knowledge/store: prune relations %s: %w", kind, err)
		}
		if !keep[RelationKey(from, to)] {
			stale = append(stale, [2]string{from, to})
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("knowledge/store: prune relations %s: %w", kind, err)
	}
	_ = rows.Close()
	deleted := 0
	for _, st := range stale {
		tx, err := s.beginWrite(ctx, fmt.Sprintf("prune relation %s->%s %s", st[0], st[1], kind))
		if err != nil {
			return deleted, err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM relations WHERE from_id = ? AND to_id = ? AND kind = ?`, st[0], st[1], kind); err != nil {
			_ = tx.Rollback()
			return deleted, fmt.Errorf("knowledge/store: prune relation %s->%s %s: %w", st[0], st[1], kind, err)
		}
		if err := logMutation(ctx, tx, "relation.prune", st[0]+"->"+st[1]+":"+kind, prov); err != nil {
			_ = tx.Rollback()
			return deleted, err
		}
		if err := tx.Commit(); err != nil {
			return deleted, fmt.Errorf("knowledge/store: prune relation %s->%s %s: %w", st[0], st[1], kind, err)
		}
		deleted++
	}
	return deleted, nil
}

// RelationKey is the store's relation identity join key for keep-sets
// (PruneRelations and its callers must derive it the same way).
func RelationKey(from, to string) string { return from + "\x00" + to }

// EntitiesWithAttribute returns every entity that carries a non-empty
// value for the given attribute key, ordered by ID. A scope-wide
// invariant read (the wiki importer's ghost pass and the validator's
// store→snapshot direction), so it is NOT subject to the page-list cap.
func (s *ScopeStore) EntitiesWithAttribute(ctx context.Context, key string) ([]model.Entity, error) {
	if key == "" {
		return nil, errors.New("knowledge/store: entities with attribute: key is required")
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, kind, name, description, attributes_json, created_at, updated_at
		 FROM entities ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("knowledge/store: entities with attribute %s: %w", key, err)
	}
	defer func() { _ = rows.Close() }()
	var out []model.Entity
	for rows.Next() {
		var e model.Entity
		var attrs, created, updated string
		if err := rows.Scan(&e.ID, &e.Kind, &e.Name, &e.Description, &attrs, &created, &updated); err != nil {
			return nil, fmt.Errorf("knowledge/store: entities with attribute %s: %w", key, err)
		}
		m, err := unmarshalAttributes(attrs)
		if err != nil {
			return nil, fmt.Errorf("knowledge/store: entities with attribute %s: %w", key, err)
		}
		if m[key] == "" {
			continue
		}
		e.Attributes = m
		if e.CreatedAt, err = parseTime(created); err != nil {
			return nil, fmt.Errorf("knowledge/store: entities with attribute %s: %w", key, err)
		}
		if e.UpdatedAt, err = parseTime(updated); err != nil {
			return nil, fmt.Errorf("knowledge/store: entities with attribute %s: %w", key, err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("knowledge/store: entities with attribute %s: %w", key, err)
	}
	return out, nil
}

// DeleteEntity removes one entity row and everything the schema ties to
// it: its relations and vectors cascade here (FK / explicit), its FTS
// row goes with it. It REFUSES to delete an entity that facts still
// reference — facts are never deleted (ADR-0028 §5.2); retract or
// adjudicate them first, and the entity stays as the durable subject.
// The deletion is an audited mutation (entity.delete under prov).
func (s *ScopeStore) DeleteEntity(ctx context.Context, id string, prov model.Provenance) error {
	if id == "" {
		return errors.New("knowledge/store: delete entity: id is required")
	}
	if err := checkProvenance(prov); err != nil {
		return err
	}
	n, err := s.countFacts(ctx, id)
	if err != nil {
		return fmt.Errorf("knowledge/store: delete entity %s: %w", id, err)
	}
	if n > 0 {
		return fmt.Errorf("knowledge/store: delete entity %s: %d fact(s) reference it — facts are never deleted (ADR-0028 §5.2); the entity stays", id, n)
	}
	tx, err := s.beginWrite(ctx, "delete entity "+id)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM entities_fts WHERE entity_id = ?`, id); err != nil {
		return fmt.Errorf("knowledge/store: delete entity %s fts: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM vectors WHERE ref_kind = 'entity.description' AND ref_id = ?`, id); err != nil {
		return fmt.Errorf("knowledge/store: delete entity %s vectors: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM pending_relations WHERE from_id = ? OR to_id = ?`, id, id); err != nil {
		return fmt.Errorf("knowledge/store: delete entity %s pending relations: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM entities WHERE id = ?`, id); err != nil {
		return fmt.Errorf("knowledge/store: delete entity %s: %w", id, err)
	}
	if err := logMutation(ctx, tx, "entity.delete", id, prov); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("knowledge/store: delete entity %s: %w", id, err)
	}
	return nil
}

// countFacts reports how many fact rows reference an entity as subject.
func (s *ScopeStore) countFacts(ctx context.Context, id string) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM facts WHERE subject_id = ?`, id).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}
