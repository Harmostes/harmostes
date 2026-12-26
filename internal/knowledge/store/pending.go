package store

// pending.go — edges whose target is OUTSIDE a scope's entity set are
// PARKED instead of dropped (#1135): pending_relations keeps the edge
// (from_id, target id, kind, attributes, provenance) with no FK — the
// target is by definition absent (a cross-repo cluster link, a reference
// into a repo this scope does not index). When a later import lands the
// target, PromotePendingRelations turns the parked row into a real
// relation; the `unresolved` read surface reports what remains (edges
// pointing at entities other scopes own). Reachability (#1156): current
// codegraph scopes are per (repo, SHA), so no second snapshot lands in one
// scope today — parked rows stay unresolved until a writer does.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Harmostes/harmostes/internal/knowledge/model"
)

// AddPendingRelations parks edges whose target is not in this scope.
// Upsert semantics: re-parking the same (from, to, kind) refreshes the
// attributes and provenance (re-import is idempotent).
func (s *ScopeStore) AddPendingRelations(ctx context.Context, rels []model.RelationWrite) error {
	if len(rels) == 0 {
		return nil
	}
	tx, err := s.beginWrite(ctx, fmt.Sprintf("park %d unresolved relations", len(rels)))
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, w := range rels {
		if w.FromID == "" || w.ToID == "" || w.Kind == "" {
			return errors.New("knowledge/store: pending relation needs fromID, toID, kind")
		}
		if err := checkProvenance(w.Provenance); err != nil {
			return err
		}
		attrs, err := marshalAttributes(w.Attributes)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO pending_relations (from_id, to_id, kind, attributes_json, provenance_json)
			 VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT(from_id, to_id, kind) DO UPDATE SET
			   attributes_json = excluded.attributes_json,
			   provenance_json = excluded.provenance_json`,
			w.FromID, w.ToID, w.Kind, attrs, mustJSON(w.Provenance)); err != nil {
			return fmt.Errorf("knowledge/store: park relation %s->%s %s: %w", w.FromID, w.ToID, w.Kind, err)
		}
		if err := logMutation(ctx, tx, "relation.pending", w.FromID+"->"+w.ToID+":"+w.Kind, w.Provenance); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("knowledge/store: park unresolved relations: %w", err)
	}
	return nil
}

// PromotePendingRelations turns parked edges into real relations once
// BOTH endpoints exist in this scope (a writer landed the target into the
// same scope), removing the parked row. Returns how many were promoted.
//
// Reachability note (#1156): the codegraph node writes one immutable scope
// per (repo, SHA), so its re-import carries the same present-entity set and
// can never promote a parked edge — production promotions stay 0 until a
// writer lands a second snapshot into one scope (the forward seam this
// function implements). Callers must not read 0 as "nothing was promotable".
//
// The SELECT runs INSIDE the BEGIN IMMEDIATE write transaction: a target
// deleted between a read-outside-tx and the insert would make the promotion
// fail on the relations FK (or resurrect a stale edge). One transaction, one
// snapshot: the endpoints checked are exactly the ones the inserts see.
func (s *ScopeStore) PromotePendingRelations(ctx context.Context) (int, error) {
	tx, err := s.beginWrite(ctx, "promote pending relations")
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx,
		`SELECT p.from_id, p.to_id, p.kind, p.attributes_json, p.provenance_json
		 FROM pending_relations p
		 JOIN entities ef ON ef.id = p.from_id
		 JOIN entities et ON et.id = p.to_id
		 ORDER BY p.from_id, p.to_id, p.kind`)
	if err != nil {
		return 0, fmt.Errorf("knowledge/store: promote pending relations: %w", err)
	}
	type parked struct {
		from, to, kind string
		attrs, prov    string
	}
	var todo []parked
	for rows.Next() {
		var p parked
		if err := rows.Scan(&p.from, &p.to, &p.kind, &p.attrs, &p.prov); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("knowledge/store: promote pending relations: %w", err)
		}
		todo = append(todo, p)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("knowledge/store: promote pending relations: %w", err)
	}
	_ = rows.Close()
	if len(todo) == 0 {
		return 0, nil
	}
	for _, p := range todo {
		var prov model.Provenance
		if err := json.Unmarshal([]byte(p.prov), &prov); err != nil {
			return 0, fmt.Errorf("knowledge/store: promote relation %s->%s %s: parked provenance unparseable: %w", p.from, p.to, p.kind, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO relations (from_id, to_id, kind, description, attributes_json, provenance_json)
			 VALUES (?, ?, ?, '', ?, ?)
			 ON CONFLICT(from_id, to_id, kind) DO UPDATE SET
			   attributes_json = excluded.attributes_json,
			   provenance_json = excluded.provenance_json`,
			p.from, p.to, p.kind, p.attrs, p.prov); err != nil {
			return 0, fmt.Errorf("knowledge/store: promote relation %s->%s %s: %w", p.from, p.to, p.kind, err)
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM pending_relations WHERE from_id = ? AND to_id = ? AND kind = ?`, p.from, p.to, p.kind); err != nil {
			return 0, fmt.Errorf("knowledge/store: unpark relation %s->%s %s: %w", p.from, p.to, p.kind, err)
		}
		if err := logMutation(ctx, tx, "relation.promote", p.from+"->"+p.to+":"+p.kind, prov); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("knowledge/store: promote pending relations: %w", err)
	}
	return len(todo), nil
}

// isNoPendingTable reports whether err is SQLite's "table absent" error
// for pending_relations: v1 scope files predate the table and
// OpenReadOnly never migrates them, so the read surface treats the
// missing table as zero parked edges instead of failing every read.
func isNoPendingTable(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no such table: pending_relations")
}

// PendingRelations returns every parked edge, ordered deterministically.
func (s *ScopeStore) PendingRelations(ctx context.Context) ([]model.Relation, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT from_id, to_id, kind, attributes_json, provenance_json
		 FROM pending_relations ORDER BY from_id, to_id, kind`)
	if err != nil {
		if isNoPendingTable(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("knowledge/store: pending relations: %w", err)
	}
	return scanPendingRelations(rows)
}

// PendingRelationsFor returns the parked edges touching one entity
// (parked FROM it, or parked TO its id — an entity that arrived later
// would have promoted, so a `to_id` hit names an id equal to this one).
func (s *ScopeStore) PendingRelationsFor(ctx context.Context, entityID string) ([]model.Relation, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT from_id, to_id, kind, attributes_json, provenance_json
		 FROM pending_relations WHERE from_id = ? OR to_id = ?
		 ORDER BY kind, from_id, to_id`, entityID, entityID)
	if err != nil {
		if isNoPendingTable(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("knowledge/store: pending relations for %s: %w", entityID, err)
	}
	return scanPendingRelations(rows)
}

// PendingRelationCount is the overview census line: how many edges of
// this scope point outside it.
func (s *ScopeStore) PendingRelationCount(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_relations`).Scan(&n); err != nil {
		if isNoPendingTable(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("knowledge/store: pending relation count: %w", err)
	}
	return n, nil
}

func scanPendingRelations(rows *sql.Rows) ([]model.Relation, error) {
	defer func() { _ = rows.Close() }()
	var out []model.Relation
	for rows.Next() {
		var r model.Relation
		var attrs, prov string
		if err := rows.Scan(&r.FromID, &r.ToID, &r.Kind, &attrs, &prov); err != nil {
			return nil, fmt.Errorf("knowledge/store: pending relation: %w", err)
		}
		m, err := unmarshalAttributes(attrs)
		if err != nil {
			return nil, fmt.Errorf("knowledge/store: pending relation: %w", err)
		}
		r.Attributes = m
		if err := json.Unmarshal([]byte(prov), &r.Provenance); err != nil {
			return nil, fmt.Errorf("knowledge/store: pending relation provenance: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("knowledge/store: pending relation: %w", err)
	}
	return out, nil
}
