package rpc

import (
	"testing"

	"go.vicoworks.com/open-persona/persona"
)

func TestSpecProtoCarriesRankRules(t *testing.T) {
	spec := persona.Spec{Name: "Lexa", Retrieve: &persona.RetrieveDefaults{Units: 24, Sources: 4, Pool: 5,
		Rules: []persona.RankRule{{Name: "old", Match: "old code", Except: "new code", IfQuery: "theft", UnlessQuery: "old", Factor: 0.4}}}}
	r := specProto(spec).GetRetrieve()
	if r.GetUnits() != 24 || r.GetSources() != 4 || r.GetPool() != 5 || len(r.GetRules()) != 1 {
		t.Fatalf("retrieve defaults not carried: %v", r)
	}
	got := r.GetRules()[0]
	if got.GetName() != "old" || got.GetMatch() != "old code" || got.GetExcept() != "new code" ||
		got.GetIfQuery() != "theft" || got.GetUnlessQuery() != "old" || got.GetFactor() != 0.4 {
		t.Errorf("rule not carried: %v", got)
	}
}
