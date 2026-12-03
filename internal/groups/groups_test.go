package groups

import (
	"testing"
	"time"

	"streetlight/internal/domain"
)

func TestCalendarAnniversaryLeapSpan(t *testing.T) {
	// Planted 2023-12-01 10:00 UTC (= 18:00 CST); the 3-calendar-year
	// anniversary is 2026-12-01 10:00 UTC. The span contains leap day
	// 2024-02-29 (1096 days), so a 365.25-day average rule would flip the
	// lamp ~6 hours early.
	installed := time.Date(2023, 12, 1, 10, 0, 0, 0, time.UTC)
	lamp := &domain.Lamp{ID: "L1", InstalledAt: installed}
	rule := &domain.GroupRule{MaxAgeYears: 3}
	g := &domain.Group{ID: "G", Precedence: 1, Rule: rule}

	before := time.Date(2026, 12, 1, 9, 59, 0, 0, time.UTC) // 1 min before anniversary
	after := time.Date(2026, 12, 1, 10, 1, 0, 0, time.UTC)  // 1 min after

	if ok, _ := Matches(g, lamp, EvalCtx{At: before}); !ok {
		t.Fatal("lamp should still be in <3y group one minute before calendar anniversary")
	}
	if ok, _ := Matches(g, lamp, EvalCtx{At: after}); ok {
		t.Fatal("lamp should leave the <3y group at the calendar anniversary")
	}
}

func TestRuleConditionsAndReasons(t *testing.T) {
	sensor := true
	g := &domain.Group{ID: "G", Name: "young sensor", Precedence: 5,
		Rule: &domain.GroupRule{RoadID: "R1", ModelID: "M1", HasSensor: &sensor, MaxAgeYears: 3}}
	road := &domain.Road{ID: "R1", Name: "滨江路", DistrictID: "D1"}
	lamp := &domain.Lamp{ID: "L1", RoadID: "R1", ModelID: "M1", HasSensor: true,
		InstalledAt: time.Now().AddDate(-1, 0, 0)}
	ctx := EvalCtx{At: time.Now(), Road: road, RoadName: "滨江路", ModelName: "120W"}
	ok, reasons := Matches(g, lamp, ctx)
	if !ok {
		t.Fatal("expected match")
	}
	joined := ""
	for _, r := range reasons {
		joined += r + "|"
	}
	for _, want := range []string{"路段为「滨江路」", "型号为「120W」", "装有光照传感器", "年 < 3 年"} {
		if !contains(joined, want) {
			t.Errorf("reason %q not in %v", want, reasons)
		}
	}

	// Wrong model -> no match.
	lamp.ModelID = "MOTHER"
	if ok, _ := Matches(g, lamp, ctx); ok {
		t.Fatal("must not match when model differs")
	}
}

func TestManualMembershipAndPrecedenceOrder(t *testing.T) {
	g1 := &domain.Group{ID: "G1", Precedence: 10, ManualMembers: []string{"L1"}}
	g2 := &domain.Group{ID: "G2", Precedence: 5, ManualMembers: []string{"L1"}}
	lamp := &domain.Lamp{ID: "L1"}
	ms := MembershipsForLamp([]*domain.Group{g1, g2}, lamp, EvalCtx{At: time.Now()})
	if len(ms) != 2 || ms[0].Group.ID != "G2" {
		t.Fatalf("expected G2 (precedence 5) first, got %+v", ms)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
