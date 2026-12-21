package store

// The schema of a scope store: one SQLite file per Knowledge Scope
// (ADR-0028 §2). Migrations are code — each version's statements run
// inside one transaction and user_version records how far the file has
// come; an unknown OLDER file is migrated forward, never silently used.
//
// Facts are never deleted (ADR-0028 §5.2): losing claims stay annotated
// superseded, source-driven retraction marks rows retracted. Only
// decision_records are replaceable — they are the machine's
// adjudication bookkeeping, not knowledge; the mutation log keeps their
// history.

// migrations holds every schema version in order; migrations[i] brings
// the file from version i to i+1.
var migrations = [][]string{
	{
		`CREATE TABLE entities (
			id              TEXT PRIMARY KEY,
			kind            TEXT NOT NULL,
			name            TEXT NOT NULL,
			description     TEXT NOT NULL DEFAULT '',
			attributes_json TEXT NOT NULL DEFAULT '{}',
			created_at      TEXT NOT NULL,
			updated_at      TEXT NOT NULL
		)`,
		`CREATE TABLE relations (
			from_id         TEXT NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
			to_id           TEXT NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
			kind            TEXT NOT NULL,
			description     TEXT NOT NULL DEFAULT '',
			attributes_json TEXT NOT NULL DEFAULT '{}',
			provenance_json TEXT NOT NULL,
			PRIMARY KEY (from_id, to_id, kind)
		)`,
		`CREATE TABLE facts (
			id             INTEGER PRIMARY KEY,
			subject_id     TEXT NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
			predicate      TEXT NOT NULL,
			object         TEXT NOT NULL,
			origin         TEXT NOT NULL,
			source_ref     TEXT NOT NULL DEFAULT '',
			effective_at   TEXT NOT NULL DEFAULT '',
			status         TEXT NOT NULL,
			superseded_by  INTEGER REFERENCES facts(id),
			created_at     TEXT NOT NULL,
			provenance_json TEXT NOT NULL
		)`,
		`CREATE INDEX idx_facts_subject ON facts(subject_id, predicate)`,
		`CREATE INDEX idx_facts_source ON facts(source_ref)`,
		`CREATE TABLE decision_records (
			subject_id          TEXT NOT NULL,
			predicate           TEXT NOT NULL,
			accepted_fact_id    INTEGER REFERENCES facts(id),
			rule                TEXT NOT NULL,
			reason              TEXT NOT NULL,
			competitor_ids_json TEXT NOT NULL DEFAULT '[]',
			ambiguous_ids_json  TEXT NOT NULL DEFAULT '[]',
			created_at          TEXT NOT NULL,
			provenance_json     TEXT NOT NULL,
			PRIMARY KEY (subject_id, predicate)
		)`,
		// The audit chain (ADR-0005 love): every mutation of this scope,
		// attributable to attempt+node+input-SHA. Append-only.
		`CREATE TABLE mutations (
			id        INTEGER PRIMARY KEY,
			kind      TEXT NOT NULL,
			ref       TEXT NOT NULL,
			attempt   TEXT NOT NULL,
			node      TEXT NOT NULL,
			input_sha TEXT NOT NULL,
			at        TEXT NOT NULL
		)`,
		`CREATE INDEX idx_mutations_attempt ON mutations(attempt)`,
		// The scoped vector tier (ADR-0028 §3): page prose and entity
		// descriptions only — never code symbols; those stay graph-first
		// (ADR-0009 as amended). Brute cosine at fleet scale, no index.
		`CREATE TABLE vectors (
			ref_kind  TEXT NOT NULL,
			ref_id    TEXT NOT NULL,
			dim       INTEGER NOT NULL,
			embedding BLOB NOT NULL,
			PRIMARY KEY (ref_kind, ref_id)
		)`,
		// The lexical tier: standalone FTS5 (duplicated text is cheaper
		// than trigger-synced external-content tables at this scale).
		`CREATE VIRTUAL TABLE entities_fts USING fts5(entity_id UNINDEXED, name, description)`,
	},
	{
		// v2 (#1135): edges whose target is not in this scope (a cluster
		// link into another repo, a reference this snapshot does not
		// index) are PARKED here instead of dropped — no FK, the target is
		// by definition absent. Both endpoints are checked on promotion
		// into relations; the row keeps the edge's attributes + provenance.
		`CREATE TABLE pending_relations (
			from_id         TEXT NOT NULL,
			to_id           TEXT NOT NULL,
			kind            TEXT NOT NULL,
			attributes_json TEXT NOT NULL DEFAULT '{}',
			provenance_json TEXT NOT NULL,
			PRIMARY KEY (from_id, to_id, kind)
		)`,
		`CREATE INDEX idx_pending_relations_to ON pending_relations(to_id)`,
	},
}
