// Package model holds the typed entities of the Knowledge System store
// (ADR-0028): entities, relations, facts, decision records, and the
// provenance every mutation carries.
//
// The store is the system of record for the MACHINE knowledge layer —
// sealed from human writes; the wiki remains the record of the human
// layer and is mirrored in one-way (ADR-0028 §1). Types here are plain
// contiguous structures on purpose: they round-trip through SQLite rows
// and JSON attributes without mapping machinery, and every mutation is
// attributable to a workflow attempt (ADR-0005 lineage) via Provenance.
//
// Trust classes follow ADR-0028 §5: a fact's Origin ranks Wiki > Source >
// Enriched. Wiki-origin carries human authority by provenance of origin
// (the page is human-edited); Source outranks Enriched because an
// enriched claim is derived from sources and cannot outrank what it was
// derived from; recency decides only within a class.
//
// Claims (ADR-0004, v1alpha1.Claim) and facts are different layers: a
// claim is a proposal riding an envelope until deterministic validation
// promotes it; a fact here is a validated row in the store. The
// ingest path (KS-2/KS-9) performs that promotion before calling
// store.AddFact — this package does not re-litigate the trust boundary,
// it records its outcome.
package model

import (
	"errors"
	"time"
)

// Origin is the trust class of a fact (ADR-0028 §5.1).
type Origin string

const (
	// OriginWiki marks a fact imported from a wiki page — human authority
	// by origin: a human authored the page, the store only mirrors it.
	OriginWiki Origin = "wiki"
	// OriginSource marks a fact imported from a raw source document.
	OriginSource Origin = "source"
	// OriginEnriched marks a fact an agent derived during enrichment or
	// distillation. Non-authoritative by construction until a
	// deterministic validation promotes it upstream (ADR-0004).
	OriginEnriched Origin = "enriched"
)

func (o Origin) valid() bool {
	switch o {
	case OriginWiki, OriginSource, OriginEnriched:
		return true
	}
	return false
}

// Valid reports whether the origin is one of the defined trust classes.
func (o Origin) Valid() bool { return o.valid() }

// Rank orders origins for conflict resolution. Larger wins. The order is
// ADR-0028 §5.1: wiki outranks everything (human authority), source
// outranks enriched (derivation cannot outrank its source).
func (o Origin) Rank() int {
	switch o {
	case OriginWiki:
		return 3
	case OriginSource:
		return 2
	case OriginEnriched:
		return 1
	}
	return 0
}

// Status is the lifecycle state of a fact. The resolution policy never
// deletes rows (ADR-0028 §5.2, Graphiti's rule) — losing facts stay with
// status superseded; retraction is a source-driven act, never a
// policy-driven one.
type Status string

const (
	// StatusCurrent: the fact is live knowledge.
	StatusCurrent Status = "current"
	// StatusSuperseded: a competing fact won over this one. The row stays,
	// pointing at its winner via SupersededBy.
	StatusSuperseded Status = "superseded"
	// StatusConflicting: the store could not adjudicate (same class, same
	// recency). Every candidate in the tie carries this status and all are
	// surfaced to consumers with provenance (ADR-0028 §5.3).
	StatusConflicting Status = "conflicting"
	// StatusRetracted: the fact's source no longer contains it (a changed
	// or removed page/document). Import retracts explicitly; the row stays
	// for the audit chain.
	StatusRetracted Status = "retracted"
)

// Provenance records what produced a mutation: the workflow attempt and
// node that performed it, the content hash of the input it acted on, the
// source revision it reflects, and when. This is the store-side half of
// the Attempt evidence chain (ADR-0005/0016): a fact's lineage is its
// attempt's evidence.
type Provenance struct {
	// Attempt is the workflow attempt that made the mutation. Non-workflow
	// callers name their rail explicitly ("cli/knowledge", "ui/scope").
	Attempt string `json:"attempt"`
	// Node is the graph node within that attempt.
	Node string `json:"node"`
	// InputSHA is the content hash of the input the mutation acted on
	// (blob SHA of a page, a document, a snapshot).
	InputSHA string `json:"inputSHA"`
	// Revision optionally pins the source revision (e.g. the wiki page's
	// git SHA) the content came from.
	Revision string `json:"revision,omitempty"`
	// At is when the mutation happened.
	At time.Time `json:"at"`
}

func (p Provenance) validate() error {
	switch {
	case p.Attempt == "":
		return errors.New("provenance: attempt is required")
	case p.Node == "":
		return errors.New("provenance: node is required")
	case p.InputSHA == "":
		return errors.New("provenance: inputSHA is required")
	case p.At.IsZero():
		return errors.New("provenance: at is required")
	}
	return nil
}

// Validate checks the provenance is complete; the store rejects any
// mutation without it (attempt+node+input-SHA per mutation, ADR-0028 §2).
func (p Provenance) Validate() error { return p.validate() }

// Entity is a node of the knowledge graph: a wiki page, a concept, a
// repository, a symbol, a source document. The ID is minted by the
// importer (stable across re-imports — e.g. "wiki/Home",
// "repo/harmostes@<sha>/file.go#Symbol") so re-ingestion is upsert, not
// append.
type Entity struct {
	ID          string
	Kind        string // page, concept, guide, reference, repo, symbol, source, …
	Name        string
	Description string
	Attributes  map[string]string // frontmatter and other deterministic metadata
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// Relation is a directed edge: a wikilink, a See-Also, a contains, a
// calls. Uniqueness is (from, to, kind) — re-import upserts.
type Relation struct {
	FromID      string
	ToID        string
	Kind        string
	Description string
	Attributes  map[string]string
	Provenance  Provenance
}

// Fact is a validated knowledge row: subject–predicate–object with its
// trust class and lifecycle status. Object is a plain string (a value, a
// statement) — typed predicates are the importer's vocabulary, not the
// store's schema.
type Fact struct {
	ID           int64
	SubjectID    string
	Predicate    string
	Object       string
	Origin       Origin
	SourceRef    string    // file or URL the fact was read from
	EffectiveAt  time.Time // source/revision time; zero = unknown
	Status       Status
	SupersededBy int64 // fact ID of the winner, 0 when none
	CreatedAt    time.Time
	Provenance   Provenance
}

// DecisionRecord is the durable machine record of one conflict
// adjudication (ADR-0028 §5.2): which fact was accepted, under which
// rule, and which candidates were considered — including the ambiguous
// set when no winner exists. It survives re-ingestion while its accepted
// fact stays live.
type DecisionRecord struct {
	ID             int64
	SubjectID      string
	Predicate      string
	AcceptedFactID int64 // 0 when the resolution was ambiguous
	Rule           string
	Reason         string
	CompetitorIDs  []int64
	AmbiguousIDs   []int64
	CreatedAt      time.Time
	Provenance     Provenance
}

// EntityWrite, RelationWrite, FactWrite are the store's write inputs —
// the same shapes as their read counterparts minus store-minted fields
// (IDs, timestamps, status), each carrying the Provenance of the
// mutation. Constructing one of these is the single boundary where
// provenance is validated (validate external input exactly once).
type EntityWrite struct {
	ID          string
	Kind        string
	Name        string
	Description string
	Attributes  map[string]string
	Provenance  Provenance
}

// RelationWrite is a Relation to upsert.
type RelationWrite = Relation

// FactWrite is a Fact to add; the store runs the conflict policy on it.
type FactWrite struct {
	SubjectID   string
	Predicate   string
	Object      string
	Origin      Origin
	SourceRef   string
	EffectiveAt time.Time
	Provenance  Provenance
}
