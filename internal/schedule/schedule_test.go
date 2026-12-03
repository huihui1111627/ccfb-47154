package schedule

import (
	"math"
	"testing"
	"time"

	"streetlight/internal/astro"
	"streetlight/internal/domain"
)

func beijingDay() time.Time {
	loc := Location("Asia/Shanghai")
	return time.Date(2026, 12, 4, 0, 0, 0, 0, loc)
}

func absT(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

func TestBuildTimelineBeijingWinter(t *testing.T) {
	coord := domain.Coord{Lat: 39.9042, Lon: 116.4074}
	spec := &domain.ProgramSpec{Rows: []domain.ProgramRow{{
		ID: "t", ValidFrom: "2026-01-01", ValidTo: "2026-12-31",
		Segments: []domain.Segment{
			{ID: "late", Role: "late_off", On: true, Lux: 8,
				Start: domain.TimePoint{Kind: "clock", ClockMin: 0},
				End:   domain.TimePoint{Kind: "solar", Anchor: "sunrise", OffsetMin: 30, FallbackMin: 540}},
			{ID: "day", Role: "day", On: false,
				Start: domain.TimePoint{Kind: "solar", Anchor: "sunrise", OffsetMin: 30, FallbackMin: 540},
				End:   domain.TimePoint{Kind: "solar", Anchor: "sunset", OffsetMin: 0, FallbackMin: 1080}},
			{ID: "eve", Role: "evening", On: true, Lux: 30,
				Start: domain.TimePoint{Kind: "solar", Anchor: "sunset", OffsetMin: 0, FallbackMin: 1080},
				End:   domain.TimePoint{Kind: "clock", ClockMin: 22 * 60}},
			{ID: "mid", Role: "midnight", On: true, Lux: 18,
				Start: domain.TimePoint{Kind: "clock", ClockMin: 22 * 60},
				End:   domain.TimePoint{Kind: "clock", ClockMin: 24 * 60}},
		},
	}}}
	tl := BuildTimeline(beijingDay(), coord, "Asia/Shanghai", spec, nil, nil)
	if tl.SelectedRowID != "t" {
		t.Fatalf("row = %s", tl.SelectedRowID)
	}
	// Beijing 2026-12-04: sunrise ~07:19 (439.7min), sunset ~16:49 (1009.5min).
	if tl.SunriseLocalMin < 438 || tl.SunriseLocalMin > 442 {
		t.Errorf("sunrise min=%.1f", tl.SunriseLocalMin)
	}
	if tl.SunsetLocalMin < 1008 || tl.SunsetLocalMin > 1011 {
		t.Errorf("sunset min=%.1f", tl.SunsetLocalMin)
	}
	segs := tl.Segments
	if got := segs[0].EndMin; got < 468 || got > 472 { // sunrise+30 ~ 469.7
		t.Errorf("late end(sunrise+30)=%.1f", got)
	}
	if got := segs[2].StartMin; got != tl.SunsetLocalMin {
		t.Errorf("evening start %.1f != sunset %.1f", got, tl.SunsetLocalMin)
	}
	if segs[3].EndClock != "24:00:00" {
		t.Errorf("midnight end clock = %s", segs[3].EndClock)
	}
	if out := Evaluate(tl, EvalInput{Min: 180, LateRole: "late_off"}); !out.On || out.SegmentID != "late" {
		t.Errorf("03:00 = %+v", out)
	}
	if out := Evaluate(tl, EvalInput{Min: 720, LateRole: "late_off"}); out.On {
		t.Errorf("12:00 should be off: %+v", out)
	}
	if out := Evaluate(tl, EvalInput{Min: 1080, LateRole: "late_off"}); !out.On || out.Lux != 30 {
		t.Errorf("18:00 = %+v", out)
	}
	if out := Evaluate(tl, EvalInput{Min: 180, OffForced: true, LateRole: "late_off"}); out.On || out.Source != "offplan" {
		t.Errorf("offplan 03:00 = %+v", out)
	}
	if out := Evaluate(tl, EvalInput{Min: 1080, Faulted: true}); out.On || out.Source != "fault" {
		t.Errorf("fault = %+v", out)
	}
}

func TestSensorRuleClearCloudyClamp(t *testing.T) {
	day := beijingDay()
	sunset := 1009.5
	ev := astro.SunEvents(2026, time.December, 4, 39.9042, 116.4074)
	tl := &DayTimeline{Date: "2026-12-04", Timezone: "Asia/Shanghai", SunsetLocalMin: sunset, Solar: ev,
		Segments: []ResolvedSegment{{ID: "eve", Role: "evening", StartMin: sunset - 20, EndMin: 1320, On: true, Lux: 38}}}
	sp := &domain.SensorPolicy{Enabled: true, LuxThreshold: 35, EarliestBeforeSunsetMin: 30}
	mkSamples := func(crossMin float64) []domain.LuxSample {
		var out []domain.LuxSample
		for m := int(crossMin - 60); m <= int(crossMin+60); m++ {
			lux := 35 * math.Exp(-(float64(m)-crossMin)/8)
			out = append(out, domain.LuxSample{T: day.Add(time.Duration(m) * time.Minute), Lux: lux})
		}
		return out
	}
	// Clear day: crossing after sunset (1020) but schedule at sunset-20=989.5
	// wins -> effective = schedule.
	p := PredictEveningOn(tl, sp, true, mkSamples(1020))
	if p.EffectiveOnMin != tl.Segments[0].StartMin || p.Reason != "schedule_after_sensor" {
		t.Errorf("clear: eff=%.1f reason=%s", p.EffectiveOnMin, p.Reason)
	}
	// Cloudy: crossing at sunset-45=964.5 is earlier than the clamp 979.5;
	// trigger clamps to 979.5; schedule 989.5 -> effective 979.5.
	p = PredictEveningOn(tl, sp, true, mkSamples(sunset-45))
	if absT(p.EffectiveOnMin-(sunset-30)) > 0.5 {
		t.Errorf("cloudy clamped eff=%.1f want %.1f", p.EffectiveOnMin, sunset-30)
	}
	if p.Reason != "sensor_early_clamped" {
		t.Errorf("cloudy reason=%s", p.Reason)
	}
	// Moderate cloudy crossing sunset-10=999.5: clamp not binding; schedule wins.
	p = PredictEveningOn(tl, sp, true, mkSamples(sunset-10))
	if p.EffectiveOnMin != tl.Segments[0].StartMin || p.Reason != "schedule_after_sensor" {
		t.Errorf("moderate: eff=%.1f reason=%s", p.EffectiveOnMin, p.Reason)
	}
	p = PredictEveningOn(tl, &domain.SensorPolicy{Enabled: false}, true, mkSamples(900))
	if p.EffectiveOnMin != tl.Segments[0].StartMin || p.Reason != "sensor_disabled" {
		t.Errorf("disabled: %+v", p)
	}
	// No samples -> schedule.
	p = PredictEveningOn(tl, sp, true, nil)
	if p.Reason != "no_samples" || p.EffectiveOnMin != tl.Segments[0].StartMin {
		t.Errorf("no samples: %+v", p)
	}
}

func TestPolarFallback(t *testing.T) {
	loc := Location("Europe/Oslo")
	day := time.Date(2026, 6, 21, 0, 0, 0, 0, loc)
	polarSpec := &domain.ProgramSpec{Rows: []domain.ProgramRow{{
		ID:        "p",
		ValidFrom: "2026-01-01",
		ValidTo:   "2026-12-31",
		Segments: []domain.Segment{{
			ID: "e", Role: "evening", On: true, Lux: 20,
			Start: domain.TimePoint{Kind: "solar", Anchor: "sunset", OffsetMin: 0, FallbackMin: 18 * 60},
			End:   domain.TimePoint{Kind: "clock", ClockMin: 1440},
		}},
	}}}
	tl := BuildTimeline(day, domain.Coord{Lat: 69.6492, Lon: 18.9553}, "Europe/Oslo", polarSpec, nil, nil)
	if !tl.PolarDay {
		t.Fatal("expected polar day for Tromsø 2026-06-21")
	}
	if tl.Segments[0].StartMin != 1080 || !tl.Segments[0].StartFallback {
		t.Errorf("fallback boundary = %.1f fb=%v", tl.Segments[0].StartMin, tl.Segments[0].StartFallback)
	}
}

func TestHolidayScalingAndRowSelection(t *testing.T) {
	holidays := []domain.Holiday{{Name: "灯光节", From: "2026-12-08", To: "2026-12-08"}}
	spec := &domain.ProgramSpec{Rows: []domain.ProgramRow{
		{ID: "generic", ValidFrom: "2026-01-01", ValidTo: "2026-12-31",
			Segments: []domain.Segment{{ID: "e", Role: "evening", On: true, Lux: 30,
				Start: domain.TimePoint{Kind: "clock", ClockMin: 1200}, End: domain.TimePoint{Kind: "clock", ClockMin: 1320}}}},
		{ID: "holiday-row", ValidFrom: "2026-12-08", ValidTo: "2026-12-08", DayKinds: []string{domain.DayHoliday},
			Segments: []domain.Segment{{ID: "e", Role: "evening", On: true, Lux: 46,
				Start: domain.TimePoint{Kind: "clock", ClockMin: 1140}, End: domain.TimePoint{Kind: "clock", ClockMin: 1380}}}},
	}}
	// Holiday date picks the holiday row and applies the brightness multiplier.
	tl := BuildTimeline(time.Date(2026, 12, 8, 0, 0, 0, 0, Location("Asia/Shanghai")),
		domain.Coord{Lat: 39.9, Lon: 116.4}, "Asia/Shanghai", spec, holidays,
		&domain.HolidayBrightness{Enabled: true, LuxScale: 1.5})
	if tl.SelectedRowID != "holiday-row" || tl.HolidayName != "灯光节" {
		t.Fatalf("row=%s holiday=%q", tl.SelectedRowID, tl.HolidayName)
	}
	if tl.Segments[0].Lux != 69 || !tl.Segments[0].HolidayScaled {
		t.Errorf("holiday lux = %v scaled=%v want 69", tl.Segments[0].Lux, tl.Segments[0].HolidayScaled)
	}
	// Ordinary Friday picks generic row, no scaling.
	tl2 := BuildTimeline(time.Date(2026, 12, 4, 0, 0, 0, 0, Location("Asia/Shanghai")),
		domain.Coord{Lat: 39.9, Lon: 116.4}, "Asia/Shanghai", spec, holidays,
		&domain.HolidayBrightness{Enabled: true, LuxScale: 1.5})
	if tl2.SelectedRowID != "generic" || tl2.Segments[0].Lux != 30 {
		t.Errorf("workday row=%s lux=%v", tl2.SelectedRowID, tl2.Segments[0].Lux)
	}
}
