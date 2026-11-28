package index

import (
	"slices"
	"testing"
)

func TestTwinSessionsIgnoresLocalAntigravityDerivedEvenWithStaleOrigID(t *testing.T) {
	metas := []SessionMeta{
		{Harness: "antigravity", ID: "coord-1"},
		// Stale pre-fix manifest entries may still carry OrigID == parentID.
		{Harness: "antigravity", ID: "swarm-coord-1", OrigID: "coord-1", Kind: "swarm"},
		{Harness: "antigravity", ID: "artifact-coord-1-plan", OrigID: "coord-1", Kind: "artifact"},
		// Older manifest rows with empty Kind must still be ignored by ID prefix.
		{Harness: "antigravity", ID: "swarm-coord-legacy", OrigID: "coord-1"},
		{Harness: "antigravity", ID: "artifact-coord-legacy-walkthrough", OrigID: "coord-1"},
		// Post-fix local derived entries with empty OrigID and Kind set.
		{Harness: "antigravity", ID: "swarm-coord-clean", Kind: "swarm", Parent: "coord-clean"},
		// Genuine cross-machine sync imports MUST still pair.
		{Harness: "antigravity", ID: "imported-hostb-coord-1", OrigID: "coord-1"},
		{Harness: "antigravity", ID: "imported-hostb-swarm-coord-1", OrigID: "swarm-coord-1"},
	}

	twins := TwinSessions(metas)

	for _, id := range []string{
		"swarm-coord-1",
		"artifact-coord-1-plan",
		"swarm-coord-legacy",
		"artifact-coord-legacy-walkthrough",
		"swarm-coord-clean",
	} {
		if id == "swarm-coord-1" {
			// swarm-coord-1 only pairs with imported-hostb-swarm-coord-1, NEVER coord-1.
			got := twins["antigravity:swarm-coord-1"]
			if len(got) != 1 || got[0] != "antigravity:imported-hostb-swarm-coord-1" {
				t.Fatalf("swarm-coord-1 twins = %v, want only [antigravity:imported-hostb-swarm-coord-1]", got)
			}
			continue
		}
		if got := twins["antigravity:"+id]; len(got) != 0 {
			t.Fatalf("local derived %q unexpectedly paired as twin: %v", id, got)
		}
	}

	coordTwins := twins["antigravity:coord-1"]
	if !slices.Equal(coordTwins, []string{"antigravity:imported-hostb-coord-1"}) {
		t.Fatalf("coord-1 twins = %v, want [antigravity:imported-hostb-coord-1]", coordTwins)
	}
	importedSwarmTwins := twins["antigravity:imported-hostb-swarm-coord-1"]
	if !slices.Equal(importedSwarmTwins, []string{"antigravity:swarm-coord-1"}) {
		t.Fatalf("imported-hostb-swarm-coord-1 twins = %v, want [antigravity:swarm-coord-1]", importedSwarmTwins)
	}
}
