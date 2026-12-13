package model

import (
	"testing"
	"time"
)

// The trust-class order is ADR-0028 §5.1 — the policy engine and the
// store both rely on it, so it is pinned here too.
func TestOriginRankOrdering(t *testing.T) {
	if OriginWiki.Rank() <= OriginSource.Rank() || OriginSource.Rank() <= OriginEnriched.Rank() {
		t.Fatalf("rank order must be wiki > source > enriched: %d %d %d",
			OriginWiki.Rank(), OriginSource.Rank(), OriginEnriched.Rank())
	}
	if Origin(" whispered").Rank() != 0 || OriginWiki.Rank() == 0 {
		t.Fatal("unknown origins rank below every known class")
	}
	for _, o := range []Origin{OriginWiki, OriginSource, OriginEnriched} {
		if !o.Valid() {
			t.Fatalf("%q must be valid", o)
		}
	}
	if Origin("llm").Valid() {
		t.Fatal("unknown origin must be invalid")
	}
}

func TestProvenanceValidate(t *testing.T) {
	base := Provenance{Attempt: "a", Node: "n", InputSHA: "s", At: time.Now()}
	if err := base.Validate(); err != nil {
		t.Fatalf("complete provenance must validate: %v", err)
	}
	for _, mutate := range []func(*Provenance){
		func(p *Provenance) { p.Attempt = "" },
		func(p *Provenance) { p.Node = "" },
		func(p *Provenance) { p.InputSHA = "" },
		func(p *Provenance) { p.At = time.Time{} },
	} {
		p := base
		mutate(&p)
		if err := p.Validate(); err == nil {
			t.Fatalf("incomplete provenance must fail: %+v", p)
		}
	}
}
