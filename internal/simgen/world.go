// Package simgen builds deterministic, seed-controlled demonstration and
// self-test worlds for the configuration center: Chinese city coordinates,
// lamp models with depreciation curves, the full city/district/road/group/
// light configuration hierarchy, yearly date/period tables, dynamic groups,
// crosswalks, holiday calendars and the weekly off-plan.
package simgen

import (
	"fmt"
	"math/rand"
	"time"

	"streetlight/internal/domain"
	"streetlight/internal/engine"
)

// Config controls generation scale.
type Config struct {
	Seed            int64
	Start           time.Time // scenario/demo "today" (a Monday for plan weeks)
	RoadsPerCity    int
	PolesMin        int
	PolesMax        int
	SensorRatio     float64
	LightOverrideN  int
	AnniversaryLamp bool // plant two lamps hitting their 3-year anniversary in-window
}

// Built is the generated world plus handles the harness needs.
type Built struct {
	Engine            *engine.Engine
	Rng               *rand.Rand
	MainRoadIDs       []string
	SpecialYoungIDs   []string // anniversary lamps (membership flips in-window)
	SensorLampIDs     []string
	AllLampIDs        []string
	WeekStart         time.Time
	NextWeekStart     time.Time
}

type cityAnchor struct {
	ID, Name, TZ string
	Lat, Lon     float64
	Districts    []string
	RoadNames    []string
}

var cities = []cityAnchor{
	{"bj", "北京市", "Asia/Shanghai", 39.9042, 116.4074,
		[]string{"城东区", "城西区"},
		[]string{"长安大道", "中关村大街", "奥林匹克路"}},
	{"sh", "上海市", "Asia/Shanghai", 31.2304, 121.4737,
		[]string{"浦东新区", "徐汇区"},
		[]string{"世纪大道", "南京东路", "浦东大道"}},
	{"gz", "广州市", "Asia/Shanghai", 23.1291, 113.2644,
		[]string{"天河区", "越秀区"},
		[]string{"天河路", "中山大道", "滨江路"}},
	{"hrb", "哈尔滨市", "Asia/Shanghai", 45.8033, 126.5350,
		[]string{"道里区", "南岗区"},
		[]string{"中央大街", "友谊路", "哈站前路"}},
	{"mh", "漠河市", "Asia/Shanghai", 53.4833, 122.5330,
		[]string{"西林吉镇"},
		[]string{"北极星路", "漠河大街"}},
	{"sy", "三亚市", "Asia/Shanghai", 18.2528, 109.5119,
		[]string{"吉阳区"},
		[]string{"三亚湾路", "解放路"}},
}

// polarRoad is the extreme-latitude test road (Tromsø, Norway).
var polarRoad = cityAnchor{
	"tr", "北极圈试验段", "Europe/Oslo", 69.6492, 18.9553,
	[]string{"北极试验区"},
	[]string{"特罗姆瑟极光路"},
}

func decayCurve(pairs ...[2]float64) []domain.DecayPoint {
	out := make([]domain.DecayPoint, 0, len(pairs))
	for _, p := range pairs {
		out = append(out, domain.DecayPoint{Hours: p[0], Retention: p[1]})
	}
	return out
}

func models() []*domain.LampModel {
	p := func(a, b float64) [2]float64 { return [2]float64{a, b} }
	return []*domain.LampModel{
		{ID: "M-LED-60", Name: "LED 60W 支路暖光", RatedPowerW: 80, LuxPerWatt: 0.34,
			Decay: decayCurve(p(0, 1), p(4000, 0.97), p(8000, 0.93), p(12000, 0.89), p(20000, 0.82), p(30000, 0.74), p(50000, 0.66))},
		{ID: "M-LED-120", Name: "LED 120W 主干道", RatedPowerW: 150, LuxPerWatt: 0.30,
			Decay: decayCurve(p(0, 1), p(5000, 0.96), p(10000, 0.91), p(15000, 0.86), p(25000, 0.78), p(40000, 0.70))},
		{ID: "M-LED-200", Name: "LED 200W 高杆灯", RatedPowerW: 240, LuxPerWatt: 0.26,
			Decay: decayCurve(p(0, 1), p(4000, 0.95), p(8000, 0.90), p(14000, 0.84), p(22000, 0.76), p(35000, 0.68))},
		{ID: "M-LED-90-OLD", Name: "旧型 LED 90W（光衰明显）", RatedPowerW: 120, LuxPerWatt: 0.22,
			Decay: decayCurve(p(0, 1), p(2000, 0.92), p(5000, 0.82), p(10000, 0.70), p(18000, 0.58), p(30000, 0.48))},
		{ID: "M-LED-150-NEW", Name: "新一代高效 LED 150W", RatedPowerW: 160, LuxPerWatt: 0.42,
			Decay: decayCurve(p(0, 1), p(8000, 0.98), p(16000, 0.95), p(24000, 0.91), p(40000, 0.85), p(60000, 0.78))},
		{ID: "M-LED-40", Name: "LED 40W 街巷灯", RatedPowerW: 55, LuxPerWatt: 0.30,
			Decay: decayCurve(p(0, 1), p(3000, 0.96), p(6000, 0.92), p(12000, 0.86), p(20000, 0.79), p(30000, 0.72))},
	}
}

// seasonalProgram builds the yearly date/period table: 3 years of monthly
// rows whose solar offsets and brightness vary by season, plus holiday rows.
func seasonalProgram(rng *rand.Rand) *domain.ProgramSpec {
	spec := &domain.ProgramSpec{}
	// Monthly seasonal parameters: [onOffset vs sunset (min), offOffset vs sunrise (min), peakLux, lateLux]
	monthly := [][4]float64{
		{-20, 35, 38, 10}, // Jan
		{-15, 30, 36, 10}, // Feb
		{-10, 25, 34, 9},  // Mar
		{0, 20, 32, 8},    // Apr
		{10, 15, 30, 7},   // May
		{15, 10, 28, 6},   // Jun
		{15, 10, 28, 6},   // Jul
		{10, 15, 30, 7},   // Aug
		{0, 20, 32, 8},    // Sep
		{-10, 25, 34, 9},  // Oct
		{-15, 30, 36, 10}, // Nov
		{-20, 35, 38, 10}, // Dec
	}
	for _, year := range []int{2025, 2026, 2027} {
		for m := 1; m <= 12; m++ {
			p := monthly[m-1]
			from := time.Date(year, time.Month(m), 1, 0, 0, 0, 0, time.UTC)
			to := from.AddDate(0, 1, -1)
			peak := p[2] * (0.95 + rng.Float64()*0.1)
			late := p[3] * (0.9 + rng.Float64()*0.2)
			mid := peak * 0.55
			onOff := int(p[0]) + rng.Intn(7) - 3
			offOff := int(p[1]) + rng.Intn(7) - 3
			row := domain.ProgramRow{
				ID:        fmt.Sprintf("ROW-M%04d-%02d", year, m),
				ValidFrom: from.Format("2006-01-02"),
				ValidTo:   to.Format("2006-01-02"),
				Segments: []domain.Segment{
					{ID: "late_night", Label: "后半夜低亮度", Role: "late_off",
						Start: domain.TimePoint{Kind: "clock", ClockMin: 0},
						End:   domain.TimePoint{Kind: "solar", Anchor: "sunrise", OffsetMin: offOff, FallbackMin: 9 * 60},
						On: true, Lux: late},
					{ID: "day_off", Label: "白天熄灭", Role: "day",
						Start: domain.TimePoint{Kind: "solar", Anchor: "sunrise", OffsetMin: offOff, FallbackMin: 9 * 60},
						End:   domain.TimePoint{Kind: "solar", Anchor: "sunset", OffsetMin: onOff, FallbackMin: 18 * 60},
						On: false, Lux: 0},
					{ID: "evening_peak", Label: "傍晚高峰", Role: "evening",
						Start: domain.TimePoint{Kind: "solar", Anchor: "sunset", OffsetMin: onOff, FallbackMin: 18 * 60},
						End:   domain.TimePoint{Kind: "clock", ClockMin: 22 * 60},
						On: true, Lux: peak},
					{ID: "midnight", Label: "入夜中亮度", Role: "midnight",
						Start: domain.TimePoint{Kind: "clock", ClockMin: 22 * 60},
						End:   domain.TimePoint{Kind: "clock", ClockMin: 24 * 60},
						On: true, Lux: mid},
				},
			}
			spec.Rows = append(spec.Rows, row)
		}
	}
	// Holiday override rows (brighter evening table; the holiday brightness
	// item additionally scales lux).
	holRows := []struct{ id, from, to, name string }{
		{"ROW-HOL-YD2027", "2027-01-01", "2027-01-03", "元旦"},
		{"ROW-HOL-CNY2026", "2026-02-16", "2026-02-22", "春节"},
		{"ROW-HOL-QM2026", "2026-04-04", "2026-04-06", "清明"},
		{"ROW-HOL-NAT2026", "2026-10-01", "2026-10-07", "国庆"},
		{"ROW-HOL-LIGHTFEST", "2026-12-08", "2026-12-08", "城市灯光节"},
	}
	for _, h := range holRows {
		spec.Rows = append(spec.Rows, domain.ProgramRow{
			ID: h.id, ValidFrom: h.from, ValidTo: h.to, DayKinds: []string{domain.DayHoliday},
			Segments: []domain.Segment{
				{ID: "late_night", Label: "节日后半夜", Role: "late_off",
					Start: domain.TimePoint{Kind: "clock", ClockMin: 0},
					End:   domain.TimePoint{Kind: "solar", Anchor: "sunrise", OffsetMin: 40, FallbackMin: 9 * 60},
					On: true, Lux: 12},
				{ID: "day_off", Label: "白天熄灭", Role: "day",
					Start: domain.TimePoint{Kind: "solar", Anchor: "sunrise", OffsetMin: 40, FallbackMin: 9 * 60},
					End:   domain.TimePoint{Kind: "solar", Anchor: "sunset", OffsetMin: -25, FallbackMin: 17 * 60 + 30},
					On: false},
				{ID: "evening_peak", Label: "节日傍晚", Role: "evening",
					Start: domain.TimePoint{Kind: "solar", Anchor: "sunset", OffsetMin: -25, FallbackMin: 17*60 + 30},
					End:   domain.TimePoint{Kind: "clock", ClockMin: 23 * 60},
					On: true, Lux: 46},
				{ID: "midnight", Label: "节日入夜", Role: "midnight",
					Start: domain.TimePoint{Kind: "clock", ClockMin: 23 * 60},
					End:   domain.TimePoint{Kind: "clock", ClockMin: 24 * 60},
					On: true, Lux: 26},
			},
		})
	}
	return spec
}

func cloneProgramScale(in *domain.ProgramSpec, luxFactor float64, offsetShift int) *domain.ProgramSpec {
	out := &domain.ProgramSpec{}
	for _, row := range in.Rows {
		nr := row
		nr.Segments = make([]domain.Segment, len(row.Segments))
		for i, s := range row.Segments {
			ns := s
			ns.Lux = s.Lux * luxFactor
			ns.Start = shiftPoint(s.Start, offsetShift)
			ns.End = shiftPoint(s.End, offsetShift)
			nr.Segments[i] = ns
		}
		out.Rows = append(out.Rows, nr)
	}
	return out
}

func shiftPoint(tp domain.TimePoint, shift int) domain.TimePoint {
	if tp.Kind == "solar" {
		tp.OffsetMin += shift
	}
	return tp
}

// Build constructs the world. start is the scenario anchor (the Monday of
// the first plan week).
func Build(cfg Config) *Built {
	rng := rand.New(rand.NewSource(cfg.Seed))
	e := engine.New()
	e.Clock = func() time.Time { return cfg.Start }

	for _, m := range models() {
		e.AddModel(m)
	}
	holidays := []domain.Holiday{
		{Name: "元旦", From: "2027-01-01", To: "2027-01-03"},
		{Name: "春节", From: "2026-02-16", To: "2026-02-22"},
		{Name: "清明", From: "2026-04-04", To: "2026-04-06"},
		{Name: "国庆", From: "2026-10-01", To: "2026-10-07"},
		{Name: "城市灯光节", From: "2026-12-08", To: "2026-12-08"},
	}
	e.SetHolidays(holidays)

	weekStart := cfg.Start
	if wd := int(cfg.Start.Weekday()); wd != 1 {
		weekStart = cfg.Start.AddDate(0, 0, -((wd+6)%7))
	}
	nextWeek := weekStart.AddDate(0, 0, 7)

	cityProgram := seasonalProgram(rng)

	// ---- city document (the single city-wide default) ----
	cityDoc := &domain.ConfigDoc{
		ID: "DOC-CITY", Layer: domain.LayerCity, ScopeID: "city",
		Title: "全市默认配置 · 市城市路灯管理所",
		Values: domain.ConfigValues{
			Program:            cityProgram,
			Sensor:             &domain.SensorPolicy{Enabled: true, LuxThreshold: 35, EarliestBeforeSunsetMin: 30},
			Compensation:       &domain.CompensationPolicy{Enabled: true, BoostLux: 45, MaxSearch: 0},
			OffPlan:            &domain.OffPlanPolicy{Enabled: true, MaxConsecutiveOff: 2, ProtectCrosswalk: true, RotateWeekly: true},
			HolidayBrightness:  &domain.HolidayBrightness{Enabled: true, LuxScale: 1.25},
		},
	}
	e.UpsertDoc(cityDoc)

	var allLamps []string
	var sensorIDs []string
	var mainRoads []string
	var specialYoung []string
	seq := 0
	anniversaryPlanted := 0

	anchors := append([]cityAnchor{}, cities...)
	anchors = append(anchors, polarRoad)

	for ci, city := range anchors {
		for di, dn := range city.Districts {
			did := fmt.Sprintf("D-%s-%d", city.ID, di+1)
			e.AddDistrict(&domain.District{ID: did, Name: city.Name + "·" + dn})
			// District-level sensor threshold variation.
			thr := 28 + rng.Float64()*18
			dDoc := &domain.ConfigDoc{
				ID: fmt.Sprintf("DOC-DIST-%s-%d", city.ID, di+1),
				Layer: domain.LayerDistrict, ScopeID: did,
				Title: fmt.Sprintf("区配置 · %s%s", city.Name, dn),
				Values: domain.ConfigValues{
					Sensor: &domain.SensorPolicy{Enabled: true, LuxThreshold: round1(thr), EarliestBeforeSunsetMin: 30},
				},
			}
			e.UpsertDoc(dDoc)
		}

		nRoads := cfg.RoadsPerCity
		if city.ID == "tr" {
			nRoads = 1
		}
		for ri := 0; ri < nRoads && ri < len(city.RoadNames); ri++ {
			roadID := fmt.Sprintf("R-%s-%d", city.ID, ri+1)
			districtID := fmt.Sprintf("D-%s-%d", city.ID, (ri%len(city.Districts))+1)
			roadName := city.RoadNames[ri]
			isMain := ri == 0 && city.ID != "tr" // first road of each city is a 主干道
			if isMain {
				mainRoads = append(mainRoads, roadID)
			}
			nPoles := cfg.PolesMin + rng.Intn(cfg.PolesMax-cfg.PolesMin+1)
			if city.ID == "tr" {
				nPoles = 14 + rng.Intn(8)
			}
			lat0 := city.Lat + (rng.Float64()-0.5)*0.02
			lon0 := city.Lon + (rng.Float64()-0.5)*0.02
			road := &domain.Road{
				ID: roadID, Name: roadName, DistrictID: districtID,
				Coord: domain.Coord{Lat: lat0, Lon: lon0}, Timezone: city.TZ,
				TopoVersion: 1, CreatedAt: cfg.Start.AddDate(-2, 0, 0),
			}
			// Crosswalks: 0..3, placed between poles.
			nCW := rng.Intn(4)
			cwUsed := map[int]bool{}
			for c := 0; c < nCW; c++ {
				b := 1 + rng.Intn(maxInt(1, nPoles-3))
				if cwUsed[b] {
					continue
				}
				cwUsed[b] = true
				road.Crosswalks = append(road.Crosswalks, domain.Crosswalk{
					ID: fmt.Sprintf("CW-%s-%d-%d", city.ID, ri+1, c+1), Between: b,
				})
			}
			for p := 0; p < nPoles; p++ {
				seq++
				lid := fmt.Sprintf("L%04d", seq)
				// Each lamp has its own coordinate along/around the road.
				lat := lat0 + float64(p-nPoles/2)*0.0009 + (rng.Float64()-0.5)*0.0004
				lon := lon0 + float64(p-nPoles/2)*0.0014 + (rng.Float64()-0.5)*0.0004
				modelID := models()[rng.Intn(len(models()))].ID
				// Weight main roads toward 120/150/200 models.
				if isMain {
					modelID = []string{"M-LED-120", "M-LED-150-NEW", "M-LED-200"}[rng.Intn(3)]
				}
				installYears := 0.2 + rng.Float64()*7.8
				installed := cfg.Start.AddDate(0, 0, -int(installYears*365.25))
				// Plant anniversary lamps inside the scenario window.
				if cfg.AnniversaryLamp && anniversaryPlanted < 2 && p == nPoles/2 && (ci+ri)%2 == 0 {
					if anniversaryPlanted == 0 {
						installed = time.Date(2023, 12, 1, 10, 0, 0, 0, time.UTC) // turns 3 on 2026-12-01
						specialYoung = append(specialYoung, lid)
					} else {
						installed = time.Date(2023, 12, 8, 10, 0, 0, 0, time.UTC) // turns 3 on 2026-12-08 (light festival)
						specialYoung = append(specialYoung, lid)
					}
					anniversaryPlanted++
					modelID = "M-LED-120"
				}
				ageY := cfg.Start.Sub(installed).Hours() / (24 * 365.25)
				hours := ageY * 3800 * (0.7 + rng.Float64()*0.6)
				if hours > 60000 {
					hours = 60000
				}
				hasSensor := rng.Float64() < cfg.SensorRatio
				tags := map[string]string{}
				if rng.Float64() < 0.08 {
					tags["inspect"] = "weekly"
				}
				lamp := &domain.Lamp{
					ID: lid, Name: fmt.Sprintf("%s-%03d号杆", roadName, p+1),
					RoadID: roadID, PoleIndex: p,
					Coord: domain.Coord{Lat: lat, Lon: lon}, Timezone: city.TZ,
					ModelID: modelID, InstalledAt: installed, HoursLit: round1(hours),
					HasSensor: hasSensor, Tags: tags,
				}
				e.AddLamp(lamp)
				road.PoleIDs = append(road.PoleIDs, lid)
				allLamps = append(allLamps, lid)
				if hasSensor {
					sensorIDs = append(sensorIDs, lid)
				}
			}
			e.AddRoad(road)

			// ---- road document: random overrides; main roads pin holiday scale ----
			rdoc := &domain.ConfigDoc{
				ID: fmt.Sprintf("DOC-ROAD-%s-%d", city.ID, ri+1),
				Layer: domain.LayerRoad, ScopeID: roadID,
				Title: "路段配置 · " + roadName,
				Values: domain.ConfigValues{},
			}
			if isMain {
				// 主干道单独调过：节日亮度固定 1.0，不跟随全市节日系数改动。
				rdoc.Values.HolidayBrightness = &domain.HolidayBrightness{Enabled: true, LuxScale: 1.0}
				rdoc.Values.Compensation = &domain.CompensationPolicy{Enabled: true, BoostLux: 60, MaxSearch: 0}
				rdoc.Values.Program = cloneProgramScale(cityProgram, 1.18, -5)
			} else if rng.Float64() < 0.6 {
				rdoc.Values.Program = cloneProgramScale(cityProgram, 0.9 + rng.Float64()*0.35, rng.Intn(11)-5)
			}
			if rng.Float64() < 0.35 {
				rdoc.Values.Sensor = &domain.SensorPolicy{Enabled: true, LuxThreshold: round1(25 + rng.Float64()*25), EarliestBeforeSunsetMin: 25 + rng.Intn(16)}
			}
			if rng.Float64() < 0.3 {
				rdoc.Values.Compensation = &domain.CompensationPolicy{Enabled: true, BoostLux: float64(40 + rng.Intn(25)), MaxSearch: 0}
			}
			if rng.Float64() < 0.5 {
				rdoc.Values.OffPlan = &domain.OffPlanPolicy{Enabled: true, MaxConsecutiveOff: 2, ProtectCrosswalk: true, RotateWeekly: true}
			}
			if rdoc.Values.Program == nil && rdoc.Values.Sensor == nil && rdoc.Values.Compensation == nil && rdoc.Values.OffPlan == nil && rdoc.Values.HolidayBrightness == nil {
				rdoc.Values.OffPlan = &domain.OffPlanPolicy{Enabled: true, MaxConsecutiveOff: 2, ProtectCrosswalk: true, RotateWeekly: true}
			}
			e.UpsertDoc(rdoc)
		}
	}

	// ---- groups (manual + dynamic rules) with explicit precedence ----
	mainSet := map[string]bool{}
	for _, rid := range mainRoads {
		if r := e.GetRoad(rid); r != nil {
			for _, id := range r.PoleIDs {
				mainSet[id] = true
			}
		}
	}
	mainMembers := make([]string, 0, len(mainSet))
	for id := range mainSet {
		mainMembers = append(mainMembers, id)
	}
	sortStrings(mainMembers)

	groups := []*domain.Group{
		{ID: "G-MANUAL-EDGE", Name: "重点路口手工组", Precedence: 5,
			ManualMembers: pickRandomLamps(rng, allLamps, 12),
		},
		{ID: "G-MAIN", Name: "主干道示范组（手工名单）", Precedence: 10, ManualMembers: mainMembers},
		{ID: "G-YOUNG-LED120", Name: "长安大道年轻LED120组", Precedence: 20,
			Rule: &domain.GroupRule{RoadID: "R-bj-1", ModelID: "M-LED-120", MaxAgeYears: 3}},
		{ID: "G-NEW3Y", Name: "全市新装不满三年组", Precedence: 30,
			Rule: &domain.GroupRule{MaxAgeYears: 3}},
		{ID: "G-LED200", Name: "大功率200W灯具组", Precedence: 40,
			Rule: &domain.GroupRule{ModelID: "M-LED-200"}},
		{ID: "G-SENSOR-D1", Name: "城东传感器组", Precedence: 50,
			Rule: &domain.GroupRule{DistrictID: "D-bj-1", HasSensor: boolPtr(true)}},
		{ID: "G-TAG-WEEKLY", Name: "周巡检标签组", Precedence: 60,
			Rule: &domain.GroupRule{TagKey: "inspect", TagValue: "weekly"}},
		{ID: "G-OLD", Name: "老旧光衰灯具组", Precedence: 70,
			Rule: &domain.GroupRule{ModelID: "M-LED-90-OLD"}},
	}
	groupDocs := map[string]domain.ConfigValues{
		"G-MANUAL-EDGE": {HolidayBrightness: &domain.HolidayBrightness{Enabled: true, LuxScale: 1.5}},
		"G-MAIN":        {Program: cloneProgramScale(cityProgram, 1.25, -8)},
		"G-YOUNG-LED120": {Sensor: &domain.SensorPolicy{Enabled: true, LuxThreshold: 28, EarliestBeforeSunsetMin: 30}},
		"G-NEW3Y":       {HolidayBrightness: &domain.HolidayBrightness{Enabled: true, LuxScale: 1.35}},
		"G-LED200":      {Compensation: &domain.CompensationPolicy{Enabled: true, BoostLux: 55, MaxSearch: 0}},
		"G-SENSOR-D1":   {Sensor: &domain.SensorPolicy{Enabled: true, LuxThreshold: 25, EarliestBeforeSunsetMin: 30}},
		"G-TAG-WEEKLY":  {Sensor: &domain.SensorPolicy{Enabled: true, LuxThreshold: 45, EarliestBeforeSunsetMin: 30}},
		"G-OLD":         {Compensation: &domain.CompensationPolicy{Enabled: true, BoostLux: 50, MaxSearch: 0}},
	}
	for _, g := range groups {
		e.AddGroup(g)
		vals := groupDocs[g.ID]
		e.UpsertDoc(&domain.ConfigDoc{
			ID: "DOC-GROUP-" + g.ID, Layer: domain.LayerGroup, ScopeID: g.ID,
			Title: "分组配置 · " + g.Name, Values: vals,
		})
	}

	// ---- per-light overrides on a random subset ----
	overrideKeys := []string{"program", "sensor", "holiday", "comp"}
	for i := 0; i < cfg.LightOverrideN && i < len(allLamps); i++ {
		lid := allLamps[rng.Intn(len(allLamps))]
		key := overrideKeys[rng.Intn(len(overrideKeys))]
		doc := &domain.ConfigDoc{
			ID: fmt.Sprintf("DOC-LIGHT-%s", lid), Layer: domain.LayerLight, ScopeID: lid,
			Title: "单灯配置 · " + lid,
		}
		switch key {
		case "program":
			doc.Values.Program = cloneProgramScale(cityProgram, 1.05+rng.Float64()*0.2, rng.Intn(13)-6)
		case "sensor":
			doc.Values.Sensor = &domain.SensorPolicy{Enabled: true, LuxThreshold: round1(20 + rng.Float64()*30), EarliestBeforeSunsetMin: 20 + rng.Intn(21)}
		case "holiday":
			doc.Values.HolidayBrightness = &domain.HolidayBrightness{Enabled: true, LuxScale: 0.8 + rng.Float64()*0.4}
		case "comp":
			doc.Values.Compensation = &domain.CompensationPolicy{Enabled: true, BoostLux: float64(65 + rng.Intn(20)), MaxSearch: 0}
		}
		e.UpsertDoc(doc)
	}

	// ---- generate plans for both scenario weeks on every road ----
	for rid := range e.Roads {
		e.GetPlan(rid, weekStart)
		e.GetPlan(rid, nextWeek)
	}

	return &Built{
		Engine: e, Rng: rng, MainRoadIDs: mainRoads,
		SpecialYoungIDs: specialYoung, SensorLampIDs: sensorIDs,
		AllLampIDs: allLamps, WeekStart: weekStart, NextWeekStart: nextWeek,
	}
}

// BuildDemo is the smaller fixed world used by cmd/streetlight.
func BuildDemo() *Built {
	return Build(Config{
		Seed: 20261204, Start: time.Date(2026, 12, 4, 3, 0, 0, 0, time.FixedZone("CST", 8*3600)),
		RoadsPerCity: 2, PolesMin: 12, PolesMax: 26, SensorRatio: 0.45,
		LightOverrideN: 24, AnniversaryLamp: true,
	})
}

// BuildTest is the large deterministic world for cmd/selftest.
func BuildTest() *Built {
	return Build(Config{
		Seed: 47154001, Start: time.Date(2026, 11, 30, 0, 0, 0, 0, time.FixedZone("CST", 8*3600)),
		RoadsPerCity: 3, PolesMin: 18, PolesMax: 38, SensorRatio: 0.45,
		LightOverrideN: 48, AnniversaryLamp: true,
	})
}

func pickRandomLamps(rng *rand.Rand, all []string, n int) []string {
	idx := rng.Perm(len(all))
	out := make([]string, 0, n)
	for i := 0; i < n && i < len(idx); i++ {
		out = append(out, all[idx[i]])
	}
	sortStrings(out)
	return out
}

func boolPtr(b bool) *bool { return &b }
func round1(x float64) float64 { return float64(int(x*10+0.5)) / 10 }
func maxInt(a, b int) int { if a > b { return a }; return b }
func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j-1] > s[j]; j-- {
			s[j-1], s[j] = s[j], s[j-1]
		}
	}
}
