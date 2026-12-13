package conflicts

import (
	"strings"
	"testing"
	"time"

	"github.com/Harmostes/harmostes/internal/knowledge/model"
)

// The policy tables port cognee's conflict-survival semantics
// (fact_conflicts.py + resolve_conflicts) onto the sealed-domain machine
// policy: origin rank decides, recency decides within a class, ambiguity
// surfaces, decisions survive re-ingestion, and nothing is ever
// pre-rejected beside a standing decision (ADR-0028 §5).

var (
	t0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	t1 = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
)

func fact(id int64, subject, predicate, object string, origin model.Origin, effective time.Time) model.Fact {
	return model.Fact{
		ID: id, SubjectID: subject, Predicate: predicate, Object: object,
		Origin: origin, EffectiveAt: effective, Status: model.StatusCurrent,
	}
}

func incoming(subject, predicate, object string, origin model.Origin, effective time.Time) model.Fact {
	return fact(0, subject, predicate, object, origin, effective)
}

func TestEvaluateNoCompetitor(t *testing.T) {
	res := Evaluate(incoming("wiki/Home", "deployed-on", "talos", model.OriginWiki, t0), nil, nil)
	if !res.IncomingIsWinner || res.IncomingStatus != model.StatusCurrent {
		t.Fatalf("want incoming winner/current, got %+v", res)
	}
	if res.Rule != RuleNoConflict {
		t.Fatalf("rule: want no-conflict, got %s", res.Rule)
	}
}

func TestEvaluateIdenticalRefreshShortCircuits(t *testing.T) {
	// cognee's idempotent repeat: the same fact re-imported must refresh,
	// never re-adjudicate — even when other competitors exist.
	existing := []Candidate{
		{Fact: fact(1, "s", "p", "same object", model.OriginWiki, t0)},
		{Fact: fact(2, "s", "p", "rival object", model.OriginSource, t1)},
	}
	res := Evaluate(incoming("s", "p", "same object", model.OriginWiki, t1), existing, nil)
	if res.WinnerID != 1 {
		t.Fatalf("want refresh of fact 1, got %+v", res)
	}
	if len(res.SupersededIDs) != 0 || res.WinnerID == 2 {
		t.Fatalf("refresh must not re-adjudicate competitors: %+v", res)
	}
	if res.Rule != RuleNoConflict {
		t.Fatalf("rule: want no-conflict, got %s", res.Rule)
	}
}

func TestEvaluateOriginRank(t *testing.T) {
	// ADR-0028 §5.1: wiki outranks enriched regardless of recency.
	existing := []Candidate{{Fact: fact(7, "s", "p", "agent guess", model.OriginEnriched, t1)}}
	res := Evaluate(incoming("s", "p", "human page says so", model.OriginWiki, t0), existing, nil)
	if res.Rule != RuleOriginRank || !res.IncomingIsWinner {
		t.Fatalf("want wiki to win by origin-rank: %+v", res)
	}
	if len(res.SupersededIDs) != 1 || res.SupersededIDs[0] != 7 {
		t.Fatalf("want fact 7 superseded: %+v", res)
	}

	// The reverse direction: an enriched claim arriving against a WIKI
	// fact loses.
	wikiExisting := []Candidate{{Fact: fact(7, "s", "p", "human page says so", model.OriginWiki, t0)}}
	res = Evaluate(incoming("s", "p", "another agent guess", model.OriginEnriched, t1), wikiExisting, nil)
	if res.IncomingIsWinner || res.IncomingStatus != model.StatusSuperseded || res.WinnerID != 7 {
		t.Fatalf("want enriched to lose to wiki: %+v", res)
	}
}

func TestEvaluateRecencyWithinClass(t *testing.T) {
	existing := []Candidate{{Fact: fact(3, "s", "p", "old page value", model.OriginWiki, t0)}}
	res := Evaluate(incoming("s", "p", "new page value", model.OriginWiki, t1), existing, nil)
	if res.Rule != RuleRecency || !res.IncomingIsWinner {
		t.Fatalf("want newer provenance to win within class: %+v", res)
	}
	if len(res.SupersededIDs) != 1 || res.SupersededIDs[0] != 3 {
		t.Fatalf("want fact 3 superseded: %+v", res)
	}

	// Older incoming loses to the stored fact (stored at t1, incoming
	// from t0): recency within the class decides against the newcomer.
	stored := []Candidate{{Fact: fact(5, "s2", "p", "current value", model.OriginWiki, t1)}}
	res = Evaluate(incoming("s2", "p", "stale value", model.OriginWiki, t0), stored, nil)
	if res.IncomingIsWinner || res.WinnerID != 5 || res.IncomingStatus != model.StatusSuperseded {
		t.Fatalf("want older incoming to lose: %+v", res)
	}
}

func TestEvaluateAmbiguitySurfaces(t *testing.T) {
	// Same class, same (unknown) recency: undecidable — everything stays
	// conflicting and is surfaced; no winner (ADR-0028 §5.3).
	existing := []Candidate{{Fact: fact(4, "s", "p", "claim A", model.OriginSource, time.Time{})}}
	res := Evaluate(incoming("s", "p", "claim B", model.OriginSource, time.Time{}), existing, nil)
	if res.Rule != RuleAmbiguous || res.WinnerID != 0 {
		t.Fatalf("want ambiguity, no winner: %+v", res)
	}
	if res.IncomingStatus != model.StatusConflicting {
		t.Fatalf("want incoming conflicting: %+v", res)
	}
	if len(res.ConflictingIDs) != 1 || res.ConflictingIDs[0] != 4 || len(res.AmbiguousIDs) != 1 {
		t.Fatalf("want fact 4 in the ambiguity set: %+v", res)
	}
}

func TestAmbiguousTieBrokenByNewerEvidence(t *testing.T) {
	// A record exists from an earlier ambiguity; a strictly newer
	// candidate of the same class re-evaluates and breaks the tie.
	existing := []Candidate{{Fact: fact(4, "s", "p", "claim A", model.OriginSource, time.Time{})}}
	record := &model.DecisionRecord{
		SubjectID: "s", Predicate: "p", AcceptedFactID: 0,
		Rule: RuleAmbiguous, AmbiguousIDs: []int64{4}, CompetitorIDs: []int64{4},
	}
	res := Evaluate(incoming("s", "p", "claim B", model.OriginSource, t1), existing, record)
	if res.Rule != RuleRecency || !res.IncomingIsWinner {
		t.Fatalf("want newer candidate to break the tie: %+v", res)
	}
	if len(res.SupersededIDs) != 1 || res.SupersededIDs[0] != 4 {
		t.Fatalf("want claim A superseded by the tie-break: %+v", res)
	}
}

func TestSurvivingDecisionStands(t *testing.T) {
	// Survival semantics: a new competing claim is listed beside a
	// standing decision, never pre-rejected (cognee's "listed beside").
	accepted := fact(9, "s", "p", "page value", model.OriginWiki, t0)
	record := &model.DecisionRecord{
		ID: 1, SubjectID: "s", Predicate: "p", AcceptedFactID: 9,
		Rule: RuleOriginRank, CompetitorIDs: []int64{8},
	}
	existing := []Candidate{{Fact: accepted}}
	res := Evaluate(incoming("s", "p", "new enriched claim", model.OriginEnriched, t1), existing, record)
	if res.Rule != RuleBesideDecision {
		t.Fatalf("want beside-decision: %+v", res)
	}
	if res.IncomingStatus != model.StatusConflicting {
		t.Fatalf("want incoming listed as conflicting, not rejected: %+v", res)
	}
	if res.AcceptedFactID != 9 || res.BesideRecordID == 0 {
		t.Fatalf("want the standing decision untouched: %+v", res)
	}
	if len(res.SupersededIDs) != 0 {
		t.Fatalf("nothing may be superseded beside a standing decision: %+v", res)
	}
}

func TestDecisionReplacedByStrongerEvidence(t *testing.T) {
	// Revision with new evidence: a wiki-origin claim replaces an
	// enriched accepted decision.
	accepted := fact(11, "s", "p", "agent guess", model.OriginEnriched, t0)
	record := &model.DecisionRecord{
		ID: 2, SubjectID: "s", Predicate: "p", AcceptedFactID: 11, Rule: RuleRecency,
	}
	existing := []Candidate{{Fact: accepted}}
	res := Evaluate(incoming("s", "p", "human page says otherwise", model.OriginWiki, t0), existing, record)
	if !res.IncomingIsWinner || len(res.SupersededIDs) != 1 || res.SupersededIDs[0] != 11 {
		t.Fatalf("want wiki claim to replace the enriched decision: %+v", res)
	}
	if res.Rule != RuleOriginRank {
		t.Fatalf("want origin-rank: %+v", res)
	}
}

func TestReplacementCarriesBesideListedFacts(t *testing.T) {
	// A fact listed beside a standing decision (status conflicting) must
	// be settled by the replacing winner — never orphaned outside a
	// decision record (review finding: decision replacement dropped
	// beside-listed competitors from the record while their status
	// stayed conflicting forever).
	accepted := fact(9, "s", "p", "page value", model.OriginWiki, t0)
	beside := fact(12, "s", "p", "listed-beside enriched claim", model.OriginEnriched, t1)
	beside.Status = model.StatusConflicting
	record := &model.DecisionRecord{
		ID: 3, SubjectID: "s", Predicate: "p", AcceptedFactID: 9,
		Rule: RuleOriginRank, CompetitorIDs: []int64{8, 9, 12},
	}
	existing := []Candidate{{Fact: accepted}, {Fact: beside}}
	res := Evaluate(incoming("s", "p", "newer human page value", model.OriginWiki, t1), existing, record)
	if !res.IncomingIsWinner {
		t.Fatalf("want the wiki claim to replace the decision: %+v", res)
	}
	if len(res.SupersededIDs) != 2 {
		t.Fatalf("both live competitors must be settled: %+v", res)
	}
	settled := map[int64]bool{}
	for _, id := range res.SupersededIDs {
		settled[id] = true
	}
	if !settled[9] || !settled[12] {
		t.Fatalf("beside-listed fact 12 must be superseded by the new winner: %+v", res)
	}
}

func TestNoPhantomZeroInSupersededIDs(t *testing.T) {
	// When an EXISTING fact wins, the incoming (ID 0, not yet persisted)
	// must not appear as a phantom competitor ID.
	existing := []Candidate{{Fact: fact(7, "s", "p", "human page says so", model.OriginWiki, t0)}}
	res := Evaluate(incoming("s", "p", "another agent guess", model.OriginEnriched, t1), existing, nil)
	if res.IncomingIsWinner || res.WinnerID != 7 {
		t.Fatalf("want existing wiki fact to win: %+v", res)
	}
	for _, id := range res.SupersededIDs {
		if id == 0 {
			t.Fatalf("phantom ID 0 in SupersededIDs: %+v", res)
		}
	}
}

func TestSameClassNotNewerStaysBeside(t *testing.T) {
	// Equal rank without newer provenance cannot displace a settled
	// decision: undecidable recency conservatively lists beside.
	accepted := fact(20, "s", "p", "accepted value", model.OriginWiki, t1)
	record := &model.DecisionRecord{
		ID: 4, SubjectID: "s", Predicate: "p", AcceptedFactID: 20, Rule: RuleRecency,
	}
	existing := []Candidate{{Fact: accepted}}
	// Same class, same effective time: beside.
	res := Evaluate(incoming("s", "p", "different value", model.OriginWiki, t1), existing, record)
	if res.Rule != RuleBesideDecision || res.IncomingStatus != model.StatusConflicting {
		t.Fatalf("equal-rank equal-time must stay beside: %+v", res)
	}
	// Same class, older: beside.
	res = Evaluate(incoming("s", "p", "older value", model.OriginWiki, t0), existing, record)
	if res.Rule != RuleBesideDecision {
		t.Fatalf("older same-class claim must stay beside: %+v", res)
	}
	// Same class, newer: replaces (recency decides within class).
	res = Evaluate(incoming("s", "p", "newer value", model.OriginWiki, t1.Add(time.Hour)), existing, record)
	if !res.IncomingIsWinner || res.Rule != RuleRecency {
		t.Fatalf("newer same-class claim must replace the decision: %+v", res)
	}
}

func TestReconcileSurvival(t *testing.T) {
	// Port of resolve_conflicts survival: keep while the accepted fact
	// lives; replace when it is gone but competitors remain; drop when
	// nothing remains.
	record := model.DecisionRecord{SubjectID: "s", Predicate: "p", AcceptedFactID: 9}

	accepted := fact(9, "s", "p", "page value", model.OriginWiki, t0)
	if a, _ := Reconcile(record, []model.Fact{accepted}); a != ReconcileKeep {
		t.Fatalf("want keep, got %s", a)
	}

	if a, pool := Reconcile(record, []model.Fact{fact(12, "s", "p", "other", model.OriginSource, t0)}); a != ReconcileReplace {
		t.Fatalf("want replace, got %s", a)
	} else if len(pool) != 1 {
		t.Fatalf("want the survivor pool returned, got %v", pool)
	}

	if a, _ := Reconcile(record, nil); a != ReconcileDrop {
		t.Fatalf("want drop, got %s", a)
	}
}

func TestReadjudicateWithoutIncoming(t *testing.T) {
	live := []model.Fact{
		fact(12, "s", "p", "wiki survivor", model.OriginWiki, t0),
		fact(13, "s", "p", "source survivor", model.OriginSource, t1),
	}
	res := Readjudicate(live, "s", "p")
	if res.Rule != RuleRejudged || res.WinnerID != 12 || res.HasIncoming {
		t.Fatalf("want wiki survivor to win the re-adjudication: %+v", res)
	}
	if len(res.SupersededIDs) != 1 || res.SupersededIDs[0] != 13 {
		t.Fatalf("want the source fact superseded: %+v", res)
	}
}

func TestLabelPortsCogneeAnnotation(t *testing.T) {
	// fact_conflicts.status_label: "[superseded; as of 2026-01-01]";
	// unknown effective time renders without the date.
	if got := Label(fact(1, "s", "p", "o", model.OriginWiki, t0)); got != "[current; as of 2026-01-01]" {
		t.Fatalf("label: got %q", got)
	}
	superseded := fact(1, "s", "p", "o", model.OriginWiki, t1)
	superseded.Status = model.StatusSuperseded
	if got := Label(superseded); got != "[superseded; as of 2026-06-01]" {
		t.Fatalf("label: got %q", got)
	}
	if got := Label(fact(1, "s", "p", "o", model.OriginWiki, time.Time{})); got != "[current]" {
		t.Fatalf("label without date: got %q", got)
	}
	if !strings.HasPrefix(Label(superseded), "[superseded") {
		t.Fatal("label must lead with the status")
	}
}
