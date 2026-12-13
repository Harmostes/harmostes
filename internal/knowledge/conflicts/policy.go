// Package conflicts is the machine resolution policy of the Knowledge
// System (ADR-0028 §5) — a pure engine with no storage of its own, the
// same shape as internal/claim's trust engine. The store calls it when a
// fact lands; it decides winner, losers, ambiguity, and the
// DecisionRecord to persist, and never deletes anything: losing facts
// stay, annotated superseded (Graphiti's rule, adopted via cognee).
//
// Ported from cognee's conflict machinery
// (modules/graph/utils/fact_conflicts.py, review_conflicts,
// resolve_conflicts) with one deliberate divergence: cognee's "user
// selected outranks every review" becomes origin rank — in the sealed
// machine domain there is no human adjudication; human authority enters
// only through wiki-origin facts (ADR-0028 §1: the wiki edit is the
// lever). Survival semantics port verbatim: a decision whose accepted
// fact is retracted is replaced or dropped; a new competing claim is
// listed beside a surviving decision, never pre-rejected.
package conflicts

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Harmostes/harmostes/internal/knowledge/model"
)

// Resolution rules, stored on DecisionRecord.Rule.
const (
	// RuleNoConflict: nothing competed; the fact is simply current.
	RuleNoConflict = "no-conflict"
	// RuleOriginRank: a higher trust class decided (ADR-0028 §5.1).
	RuleOriginRank = "origin-rank"
	// RuleRecency: same class, newer provenance decided.
	RuleRecency = "recency"
	// RuleAmbiguous: same class and undecidable recency — every candidate
	// stays conflicting and is surfaced to consumers (§5.3); no winner.
	RuleAmbiguous = "ambiguous"
	// RuleBesideDecision: the incoming fact competes with a surviving
	// decision but cannot outrank it — listed beside, never pre-rejected.
	RuleBesideDecision = "beside-decision"
	// RuleRejudged: a re-adjudication after the accepted fact of a
	// decision was retracted; the record is replaced by this outcome.
	RuleRejudged = "rejudged"
)

// Resolution is the outcome the store persists for one evaluation: the
// statuses to write on the incoming and existing facts, and the decision
// record to upsert.
type Resolution struct {
	// Rule names the deciding rule (one of the Rule* constants).
	Rule string
	// Reason is the human/agent-readable why, stored on the record.
	Reason string
	// IncomingStatus is the status the incoming fact lands with
	// (current, conflicting, or superseded when it lost). Irrelevant when
	// the evaluation had no incoming fact (Readjudicate).
	IncomingStatus model.Status
	// WinnerID is the winning fact's store ID; 0 for unresolved ambiguity.
	// It may name an existing fact (the incoming one lost or was an
	// identical refresh) — or 0 with IncomingIsWinner set when the store
	// must assign the ID after insert.
	WinnerID int64
	// IncomingIsWinner reports whether the incoming fact won (the store
	// inserts it as current and records its new ID as the winner).
	IncomingIsWinner bool
	// HasIncoming reports whether the evaluation involved an incoming
	// fact at all (false for Readjudicate outcomes).
	HasIncoming bool
	// SupersededIDs lists existing live facts the winner displaced; the
	// store annotates each status=superseded, superseded_by=winner.
	SupersededIDs []int64
	// ConflictingIDs lists existing live facts sharing an unresolved
	// ambiguity with the incoming fact; the store marks them conflicting.
	ConflictingIDs []int64
	// AcceptedFactID, when a surviving decision stands (beside-decision),
	// is that decision's accepted fact — unchanged.
	AcceptedFactID int64
	// BesideRecordID, when non-zero, is the surviving decision record the
	// incoming fact was listed beside; the store appends the new fact ID
	// to that record's competitors instead of writing a new record.
	BesideRecordID int64
	// AmbiguousIDs is the full ambiguity set for an ambiguous rule; the
	// incoming fact's own ID is appended by the store after insert.
	AmbiguousIDs []int64
}

// Candidate is a fact as the policy sees it: an existing live fact (ID
// set) or the incoming write (Fresh, ID unset).
type Candidate struct {
	Fact  model.Fact
	Fresh bool // the incoming write, not yet persisted
}

// Evaluate applies the ADR-0028 §5 policy to the incoming fact against
// candidates (the live facts on the same subject+predicate) and the
// current decision record for that subject+predicate, if any. Identical
// candidates (same object) are refreshes, not competitors — cognee's
// idempotent repeat: provenance moves forward, nothing is re-adjudicated,
// whatever competitors exist.
func Evaluate(incoming model.Fact, candidates []Candidate, record *model.DecisionRecord) Resolution {
	var identical []int64
	live := make([]Candidate, 0, len(candidates))
	for _, c := range candidates {
		if c.Fresh {
			continue
		}
		if c.Fact.Object == incoming.Object {
			identical = append(identical, c.Fact.ID)
			continue
		}
		live = append(live, c)
	}
	if len(identical) > 0 {
		sort.Slice(identical, func(i, j int) bool { return identical[i] < identical[j] })
		return Resolution{
			Rule:           RuleNoConflict,
			Reason:         "identical fact re-imported; provenance refreshed, no re-adjudication",
			IncomingStatus: model.StatusCurrent,
			HasIncoming:    true,
			WinnerID:       identical[0],
		}
	}

	competitors := make([]Candidate, 0, len(live))
	for _, c := range live {
		if competes(incoming, c.Fact) {
			competitors = append(competitors, c)
		}
	}
	if len(competitors) == 0 {
		return Resolution{
			Rule:             RuleNoConflict,
			Reason:           "no competing fact on this subject and predicate",
			IncomingStatus:   model.StatusCurrent,
			HasIncoming:      true,
			IncomingIsWinner: true,
		}
	}

	// A surviving decision with a live accepted fact frames everything:
	// the incoming claim is judged against THAT decision, not re-run from
	// scratch (a decision survives re-ingestion — ADR-0028 §5.2). When the
	// accepted fact is gone, fall through — the decision is replaced by
	// re-adjudication over what remains, incoming included.
	if record != nil && record.AcceptedFactID != 0 {
		if accepted, ok := byID(live, record.AcceptedFactID); ok {
			return besideOrReplace(incoming, accepted, record, live)
		}
	}
	// An ambiguity decision re-evaluates over the whole tied set: a
	// strictly better candidate breaks the tie, otherwise the set grows.
	if record != nil && record.AcceptedFactID == 0 && len(record.AmbiguousIDs) > 0 {
		tied := make([]Candidate, 0, len(record.AmbiguousIDs)+1)
		for _, c := range live {
			if containsInt64(record.AmbiguousIDs, c.Fact.ID) {
				tied = append(tied, c)
			}
		}
		if len(tied) > 0 {
			tied = append(tied, Candidate{Fact: incoming, Fresh: true})
			return adjudicate(tied, true, incoming.SubjectID, incoming.Predicate)
		}
	}

	pool := append(append(make([]Candidate, 0, len(competitors)+1), competitors...), Candidate{Fact: incoming, Fresh: true})
	return adjudicate(pool, true, incoming.SubjectID, incoming.Predicate)
}

// Readjudicate re-runs the policy over the remaining live facts after the
// accepted fact of a decision was retracted (survival semantics: replace,
// or drop when the caller finds nothing left). No incoming fact exists;
// the winner is whichever candidate the rank/recency order favors.
func Readjudicate(live []model.Fact, subjectID, predicate string) Resolution {
	pool := make([]Candidate, 0, len(live))
	for _, f := range live {
		pool = append(pool, Candidate{Fact: f})
	}
	res := adjudicate(pool, false, subjectID, predicate)
	res.Rule = RuleRejudged
	res.Reason = "accepted fact retracted; re-adjudicated over surviving facts — " + res.Reason
	return res
}

// adjudicate picks the pool's winner by origin rank, then recency, then
// declares ambiguity when a same-rank tie is undecidable (ADR-0028
// §5.1/§5.3). withIncoming reports whether pool carries the incoming
// write; losers are every other candidate.
func adjudicate(pool []Candidate, withIncoming bool, subjectID, predicate string) Resolution {
	best := pool[0]
	tie := false
	for _, c := range pool[1:] {
		switch compare(best, c) {
		case -1:
			best, tie = c, false
		case 0:
			tie = true
		}
	}

	if tie {
		// Undecidable: same class, equal/unknown recency. No winner; every
		// candidate stays conflicting and is surfaced (§5.3).
		res := Resolution{
			Rule:           RuleAmbiguous,
			IncomingStatus: model.StatusConflicting,
			HasIncoming:    withIncoming,
		}
		if withIncoming {
			res.Reason = fmt.Sprintf("%d facts of class %q compete on %s/%s with undecidable recency; all surfaced", len(pool), best.Fact.Origin, subjectID, predicate)
		} else {
			res.Reason = fmt.Sprintf("%d facts of class %q compete on %s/%s with undecidable recency", len(pool), best.Fact.Origin, subjectID, predicate)
		}
		for _, c := range pool {
			if c.Fresh {
				continue
			}
			res.ConflictingIDs = append(res.ConflictingIDs, c.Fact.ID)
			res.AmbiguousIDs = append(res.AmbiguousIDs, c.Fact.ID)
		}
		return res
	}

	others := 0
	for _, c := range pool {
		if c == best {
			continue
		}
		if r := c.Fact.Origin.Rank(); r > others {
			others = r
		}
	}

	res := Resolution{
		WinnerID:         best.Fact.ID,
		IncomingIsWinner: withIncoming && best.Fresh,
		HasIncoming:      withIncoming,
	}
	if res.IncomingIsWinner {
		res.IncomingStatus = model.StatusCurrent
	} else {
		res.IncomingStatus = model.StatusSuperseded
	}
	for _, c := range pool {
		if c == best || c.Fresh {
			// Fresh candidates have no ID yet — they lose or win as the
			// incoming row itself, never as a (phantom 0) competitor ID.
			continue
		}
		res.SupersededIDs = append(res.SupersededIDs, c.Fact.ID)
	}
	if best.Fact.Origin.Rank() > others {
		res.Rule = RuleOriginRank
		res.Reason = fmt.Sprintf("class %q outranks competing facts", best.Fact.Origin)
	} else {
		res.Rule = RuleRecency
		res.Reason = fmt.Sprintf("newest provenance (%s) within class %q", displayTime(best.Fact.EffectiveAt), best.Fact.Origin)
	}
	return res
}

// besideOrReplace judges the incoming fact against a surviving decision:
// strictly higher origin rank replaces the decision, and so does the SAME
// rank with strictly newer provenance (§5.1 recency decides within a
// class — "revision with new evidence", cognee's resolve semantics);
// anything else is listed beside it, never pre-rejected (ADR-0028 §5.2).
// Identical re-imports never reach here (Evaluate short-circuits them
// first). On replacement, the decision's other live competitors come
// along: beside-listed facts are settled by the new winner too (they
// rank at or below the accepted fact it just outranked), so no
// conflicting fact is ever orphaned outside a decision record.
func besideOrReplace(incoming model.Fact, accepted Candidate, record *model.DecisionRecord, live []Candidate) Resolution {
	higherRank := incoming.Origin.Rank() > accepted.Fact.Origin.Rank()
	newerSameClass := incoming.Origin.Rank() == accepted.Fact.Origin.Rank() &&
		effectiveKey(incoming.EffectiveAt) > effectiveKey(accepted.Fact.EffectiveAt)
	if higherRank || newerSameClass {
		superseded := []int64{accepted.Fact.ID}
		for _, c := range live {
			if c.Fresh || c.Fact.ID == accepted.Fact.ID {
				continue
			}
			if containsInt64(record.CompetitorIDs, c.Fact.ID) {
				superseded = append(superseded, c.Fact.ID)
			}
		}
		rule, why := RuleOriginRank, fmt.Sprintf("class %q outranks the accepted decision's class %q", incoming.Origin, accepted.Fact.Origin)
		if newerSameClass {
			rule, why = RuleRecency, fmt.Sprintf("newer provenance (%s) within class %q", displayTime(incoming.EffectiveAt), incoming.Origin)
		}
		return Resolution{
			Rule:             rule,
			Reason:           why + " — decision replaced",
			IncomingIsWinner: true,
			IncomingStatus:   model.StatusCurrent,
			HasIncoming:      true,
			SupersededIDs:    superseded,
		}
	}
	return Resolution{
		Rule:           RuleBesideDecision,
		Reason:         fmt.Sprintf("competes with surviving decision (accepted class %q); listed beside, not rejected", accepted.Fact.Origin),
		IncomingStatus: model.StatusConflicting,
		HasIncoming:    true,
		AcceptedFactID: record.AcceptedFactID,
		BesideRecordID: record.ID,
	}
}

// ReconcileAction is what survival demands for a decision record whose
// environment changed (facts retracted by import).
type ReconcileAction int

const (
	// ReconcileKeep: the accepted fact is still live — nothing to do.
	ReconcileKeep ReconcileAction = iota
	// ReconcileDrop: no live facts remain on the subject+predicate — the
	// record is dropped.
	ReconcileDrop
	// ReconcileReplace: the accepted fact is gone, competitors remain —
	// the store re-adjudicates over the returned candidates.
	ReconcileReplace
)

func (a ReconcileAction) String() string {
	switch a {
	case ReconcileKeep:
		return "keep"
	case ReconcileDrop:
		return "drop"
	case ReconcileReplace:
		return "replace"
	}
	return "unknown"
}

// Reconcile inspects one decision record against the live facts on its
// subject+predicate and reports the survival action.
func Reconcile(record model.DecisionRecord, live []model.Fact) (ReconcileAction, []model.Fact) {
	if record.AcceptedFactID != 0 {
		for _, f := range live {
			if f.ID == record.AcceptedFactID {
				return ReconcileKeep, nil
			}
		}
	}
	if len(live) == 0 {
		return ReconcileDrop, nil
	}
	return ReconcileReplace, live
}

// Label renders a fact's reader-facing annotation — the port of cognee's
// status_label: "[superseded; as of 2026-01-02]" where the date is the
// fact's effective time, omitted when unknown. Consumers (retrieval, UI)
// prepend it wherever the fact is shown.
func Label(f model.Fact) string {
	var b strings.Builder
	b.WriteString("[")
	b.WriteString(string(f.Status))
	if d := displayTime(f.EffectiveAt); d != "" {
		b.WriteString("; as of ")
		b.WriteString(d)
	}
	b.WriteString("]")
	return b.String()
}

func displayTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02")
}

// competes reports whether a and b are rival claims: same subject, same
// predicate, different object (cognee's conflict_about/conflict_value).
func competes(a, b model.Fact) bool {
	return a.SubjectID == b.SubjectID && a.Predicate == b.Predicate && a.Object != b.Object
}

// compare orders two candidates: origin rank first (higher wins), then
// effective time (newer wins; zero = unknown sorts oldest). 1 = a beats
// b, -1 = b beats a, 0 = tie.
func compare(a, b Candidate) int {
	switch {
	case a.Fact.Origin.Rank() > b.Fact.Origin.Rank():
		return 1
	case a.Fact.Origin.Rank() < b.Fact.Origin.Rank():
		return -1
	case effectiveKey(a.Fact.EffectiveAt) > effectiveKey(b.Fact.EffectiveAt):
		return 1
	case effectiveKey(a.Fact.EffectiveAt) < effectiveKey(b.Fact.EffectiveAt):
		return -1
	}
	return 0
}

func effectiveKey(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func byID(cands []Candidate, id int64) (Candidate, bool) {
	for _, c := range cands {
		if !c.Fresh && c.Fact.ID == id {
			return c, true
		}
	}
	return Candidate{}, false
}

func containsInt64(ids []int64, id int64) bool {
	for _, v := range ids {
		if v == id {
			return true
		}
	}
	return false
}
