package offplan

import (
	"testing"
	"time"

	"streetlight/internal/domain"
)

func makeRoad(n int, cws ...domain.Crosswalk) *domain.Road {
	r := &domain.Road{ID: "R-T", Name: "test", Timezone: "Asia/Shanghai"}
	for i := 0; i < n; i++ {
		r.PoleIDs = append(r.PoleIDs, "L"+itoa(i))
	}
	r.Crosswalks = cws
	return r
}

func TestGenerateWeekConstraints(t *testing.T) {
	week := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC) // Monday
	cases := []struct {
		name string
		road *domain.Road
	}{
		{"plain-30", makeRoad(30)},
		{"with-crosswalks", makeRoad(36,
			domain.Crosswalk{ID: "c1", Between: 4},
			domain.Crosswalk{ID: "c2", Between: 17},
			domain.Crosswalk{ID: "c3", Between: 30})},
		{"dense-crosswalks", makeRoad(20,
			domain.Crosswalk{ID: "c1", Between: 2},
			domain.Crosswalk{ID: "c2", Between: 3}, // overlapping protected run
			domain.Crosswalk{ID: "c3", Between: 10})},
		{"tiny", makeRoad(2)},
		{"crosswalk-at-edge", makeRoad(12, domain.Crosswalk{ID: "c1", Between: 0})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := GenerateWeek(tc.road, week, 1)
			if len(plan.Nights) != 7 {
				t.Fatalf("expected 7 nights, got %d", len(plan.Nights))
			}
			if vs := Validate(tc.road, plan, 2, true); len(vs) > 0 {
				for _, v := range vs {
					t.Errorf("violation: %s %s", v.Kind, v.Detail)
				}
			}
			// Explicit rotation fairness among rotatable lamps.
			protected := ProtectedIndices(tc.road)
			counts := map[string]int{}
			for _, n := range plan.Nights {
				for _, id := range n.OffLampIDs {
					counts[id]++
				}
			}
			minC, maxC := 99, -1
			for i, id := range tc.road.PoleIDs {
				if protected[i] {
					continue
				}
				if counts[id] < minC {
					minC = counts[id]
				}
				if counts[id] > maxC {
					maxC = counts[id]
				}
			}
			if maxC-minC > 1 {
				t.Fatalf("fairness %d..%d", minC, maxC)
			}
			// Every night is roughly half of rotatable poles off (alternation).
			rot := len(tc.road.PoleIDs) - len(protected)
			for _, n := range plan.Nights {
				// protected never off
				for idx := range protected {
					for _, id := range n.OffLampIDs {
						if id == tc.road.PoleIDs[idx] {
							t.Fatalf("protected pole %d off on %s", idx, n.Date)
						}
					}
				}
				if len(n.OffLampIDs) > (rot+1)/2+1 {
					t.Fatalf("night %s has %d off for %d rotatable", n.Date, len(n.OffLampIDs), rot)
				}
			}
		})
	}
}

func TestValidateCatchesTripleRun(t *testing.T) {
	road := makeRoad(6)
	plan := GenerateWeek(road, time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), 1)
	// Sabotage night 0: force three consecutive poles off.
	plan.Nights[0].OffLampIDs = []string{"L0", "L1", "L2"}
	vs := Validate(road, plan, 2, true)
	found := false
	for _, v := range vs {
		if v.Kind == "consecutive_off" {
			found = true
		}
	}
	if !found {
		t.Fatal("expected consecutive_off violation for run of 3")
	}
}

func TestRegenerateBumpsVersion(t *testing.T) {
	road := makeRoad(20)
	w := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	p1 := GenerateWeek(road, w, 1)
	road.Crosswalks = append(road.Crosswalks, domain.Crosswalk{ID: "x", Between: 9})
	road.TopoVersion++
	p2 := GenerateWeek(road, w, 2)
	if p1.Version == p2.Version {
		t.Fatal("version should change after topology change")
	}
	if vs := Validate(road, p2, 2, true); len(vs) > 0 {
		t.Fatalf("new plan invalid: %+v", vs)
	}
}
