package engine

import (
	"testing"
	"time"

	"streetlight/internal/domain"
)

// TestPrecedenceAndGroupOrder verifies the exact resolution semantics the
// whole system relies on: city < district < road < groups (smaller
// Group.Precedence wins among overlapping groups) < light, per config item.
func TestPrecedenceAndGroupOrder(t *testing.T) {
	e := New()
	at := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	e.AddDistrict(&domain.District{ID: "D1", Name: "东区"})
	e.AddModel(&domain.LampModel{ID: "M1", Name: "model", RatedPowerW: 100, LuxPerWatt: 0.3,
		Decay: []domain.DecayPoint{{Hours: 0, Retention: 1}}})
	road := &domain.Road{ID: "R1", Name: "滨江路", DistrictID: "D1", Timezone: "Asia/Shanghai",
		Coord: domain.Coord{Lat: 31.2, Lon: 121.5}, PoleIDs: []string{"L1", "L2"}}
	e.AddRoad(road)
	e.AddLamp(&domain.Lamp{ID: "L1", Name: "1号杆", RoadID: "R1", PoleIndex: 0,
		Coord: road.Coord, Timezone: "Asia/Shanghai", ModelID: "M1", InstalledAt: at.AddDate(-1, 0, 0)})

	holiday := func(scale float64) *domain.HolidayBrightness {
		return &domain.HolidayBrightness{Enabled: true, LuxScale: scale}
	}
	comp := func(boost float64) *domain.CompensationPolicy {
		return &domain.CompensationPolicy{Enabled: true, BoostLux: boost}
	}

	e.UpsertDoc(&domain.ConfigDoc{ID: "C", Layer: domain.LayerCity, ScopeID: "city",
		Values: domain.ConfigValues{HolidayBrightness: holiday(1.25), Compensation: comp(45)}})
	e.UpsertDoc(&domain.ConfigDoc{ID: "D", Layer: domain.LayerDistrict, ScopeID: "D1",
		Values: domain.ConfigValues{HolidayBrightness: holiday(1.3)}})
	e.UpsertDoc(&domain.ConfigDoc{ID: "R", Layer: domain.LayerRoad, ScopeID: "R1",
		Values: domain.ConfigValues{HolidayBrightness: holiday(1.0), Compensation: comp(60)}})

	// Two overlapping groups both set holiday scale; G-HIGH has smaller
	// precedence number and must win over G-LOW.
	e.AddGroup(&domain.Group{ID: "G-LOW", Name: "低优先组", Precedence: 70, ManualMembers: []string{"L1"},
		Rule: &domain.GroupRule{RoadID: "R1"}})
	e.AddGroup(&domain.Group{ID: "G-HIGH", Name: "高优先组", Precedence: 5, ManualMembers: []string{"L1"},
		Rule: &domain.GroupRule{RoadID: "R1"}})
	e.UpsertDoc(&domain.ConfigDoc{ID: "GH", Layer: domain.LayerGroup, ScopeID: "G-HIGH",
		Values: domain.ConfigValues{HolidayBrightness: holiday(1.5)}})
	e.UpsertDoc(&domain.ConfigDoc{ID: "GL", Layer: domain.LayerGroup, ScopeID: "G-LOW",
		Values: domain.ConfigValues{HolidayBrightness: holiday(1.9)}})

	// Light-level override wins everything for compensation.
	e.UpsertDoc(&domain.ConfigDoc{ID: "L", Layer: domain.LayerLight, ScopeID: "L1",
		Values: domain.ConfigValues{Compensation: comp(77)}})

	rc, err := e.Resolve("L1", at)
	if err != nil {
		t.Fatal(err)
	}
	if rc.Holiday.LuxScale != 1.5 || rc.HolidayWin.ScopeID != "G-HIGH" {
		t.Fatalf("holiday winner=%+v scale=%v, want G-HIGH/1.5", rc.HolidayWin, rc.Holiday.LuxScale)
	}
	if rc.Compensation.BoostLux != 77 || rc.CompWin.ScopeID != "L1" {
		t.Fatalf("comp winner=%+v boost=%v, want L1/77", rc.CompWin, rc.Compensation.BoostLux)
	}
	// Items not provided anywhere get defaults.
	if rc.Sensor == nil || rc.Sensor.Enabled {
		t.Fatalf("sensor should default to disabled: %+v", rc.Sensor)
	}
	if rc.OffPlan == nil || !rc.OffPlan.Enabled {
		t.Fatalf("offplan default should be enabled: %+v", rc.OffPlan)
	}
	// Chain order contains all six scopes and membership reasons.
	if len(rc.Chain) != 6 {
		t.Fatalf("chain len=%d want 6: %+v", len(rc.Chain), rc.Chain)
	}
	if len(rc.Memberships) != 2 || rc.Memberships[0].Group.ID != "G-HIGH" {
		t.Fatalf("membership order wrong: %+v", rc.Memberships)
	}
}

// TestCompensationRecruitmentSearch verifies outward search when immediate
// neighbours are faulty and merge of overlapping recruitments.
func TestCompensationRecruitmentSearch(t *testing.T) {
	e := New()
	at := time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC)
	e.AddModel(&domain.LampModel{ID: "M", RatedPowerW: 100, LuxPerWatt: 0.3,
		Decay: []domain.DecayPoint{{Hours: 0, Retention: 1}}})
	rd := &domain.Road{ID: "R", Timezone: "Asia/Shanghai", PoleIDs: []string{"L0", "L1", "L2", "L3", "L4"}}
	e.AddRoad(rd)
	for i := 0; i < 5; i++ {
		id := "L" + string(rune('0'+i))
		e.AddLamp(&domain.Lamp{ID: id, RoadID: "R", PoleIndex: i, ModelID: "M",
			Coord: domain.Coord{}, Timezone: "Asia/Shanghai", InstalledAt: at.AddDate(-1, 0, 0)})
	}
	e.UpsertDoc(&domain.ConfigDoc{ID: "C", Layer: domain.LayerCity, ScopeID: "city",
		Values: domain.ConfigValues{
			Compensation: &domain.CompensationPolicy{Enabled: true, BoostLux: 50, MaxSearch: 0},
		}})
	// Fault the middle three poles as a cluster; the healthy outer poles L0
	// and L4 must be found by outward search from the cluster faults.
	for _, id := range []string{"L1", "L2", "L3"} {
		if err := e.SetFault(id, true, at); err != nil {
			t.Fatal(err)
		}
	}
	recs := e.ComputeRecruitment(at)
	recruited := map[string]bool{}
	for _, rc := range recs {
		for _, id := range rc.RecruitIDs {
			recruited[id] = true
		}
	}
	if !recruited["L0"] || !recruited["L4"] {
		t.Fatalf("outer healthy lamps L0/L4 must be recruited, recs=%+v", recs)
	}
	if recruited["L1"] || recruited["L2"] || recruited["L3"] {
		t.Fatalf("faulty lamps must not be recruited: %+v", recruited)
	}
	// Every recruitment carries the road-mandated boost.
	for _, rc := range recs {
		if rc.BoostLux != 50 {
			t.Fatalf("boost=%v want 50", rc.BoostLux)
		}
	}
}
