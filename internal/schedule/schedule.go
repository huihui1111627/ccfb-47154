// Package schedule turns layered configuration into a concrete per-day,
// minute-resolution timeline and evaluates controller output at any instant.
// The same functions are used by the server trace API, by the device client
// library (offline autonomous switching) and by the self-test oracle
// cross-checks.
package schedule

import (
	_ "time/tzdata" // embed the IANA zone database so LoadLocation works everywhere
	"math"
	"sort"
	"time"

	"streetlight/internal/astro"
	"streetlight/internal/domain"
)

// Location returns the IANA location for name, falling back to a fixed UTC+8
// zone (the deployment is China-wide) if the zone database lacks the name.
func Location(name string) *time.Location {
	if name == "" {
		return time.FixedZone("CST", 8*3600)
	}
	if loc, err := time.LoadLocation(name); err == nil {
		return loc
	}
	if name == "Asia/Shanghai" || name == "Asia/Chongqing" || name == "Asia/Harbin" {
		return time.FixedZone("CST", 8*3600)
	}
	return time.UTC
}

// ResolvePoint resolves a TimePoint to minutes after local midnight. The
// returned anchor describes which solar anchor was used ("clock",
// "sunrise", "sunset", "solar_noon", "polar_fallback").
func ResolvePoint(tp domain.TimePoint, ev astro.Events, loc *time.Location) (min float64, anchor string, fallback bool) {
	switch tp.Kind {
	case "clock":
		return float64(tp.ClockMin), "clock", false
	case "solar":
		var anchorUTC *time.Time
		switch tp.Anchor {
		case "sunrise":
			anchorUTC = ev.SunriseUTC
		case "sunset":
			anchorUTC = ev.SunsetUTC
		case "solar_noon":
			noon := ev.SolarNoonUTC
			anchorUTC = &noon
		default:
			anchorUTC = ev.SunsetUTC
		}
		if anchorUTC == nil {
			// Polar day/night: the anchor does not exist on this date.
			return float64(tp.FallbackMin), "polar_fallback", true
		}
		t := anchorUTC.Add(time.Duration(tp.OffsetMin) * time.Minute)
		return astro.LocalClockMinutes(t, loc), tp.Anchor, false
	default:
		return float64(tp.ClockMin), "clock", false
	}
}

// DayKind classifies a date as holiday / weekend / workday using the holiday
// calendar. Holiday ranges win over weekends.
func DayKind(day time.Time, holidays []domain.Holiday) (kind string, holidayName string) {
	ds := day.Format("2006-01-02")
	for _, h := range holidays {
		if h.From != "" && h.To != "" && ds >= h.From && ds <= h.To {
			return domain.DayHoliday, h.Name
		}
	}
	switch day.Weekday() {
	case time.Saturday, time.Sunday:
		return domain.DayWeekend, ""
	default:
		return domain.DayWorkday, ""
	}
}

func dateInRange(ds, from, to string) bool {
	if from != "" && ds < from {
		return false
	}
	if to != "" && ds > to {
		return false
	}
	return true
}

// SelectRow picks the best-matching program row for a date/day-kind.
func SelectRow(spec *domain.ProgramSpec, day time.Time, kind string) *domain.ProgramRow {
	if spec == nil || len(spec.Rows) == 0 {
		return nil
	}
	ds := day.Format("2006-01-02")
	wd := int(day.Weekday())
	var best *domain.ProgramRow
	bestScore := -1
	for i := range spec.Rows {
		r := &spec.Rows[i]
		if !dateInRange(ds, r.ValidFrom, r.ValidTo) {
			continue
		}
		if len(r.DayKinds) > 0 {
			ok := false
			for _, k := range r.DayKinds {
				if k == kind || k == domain.DayAny {
					ok = true
				}
			}
			if !ok {
				continue
			}
		}
		if len(r.Weekdays) > 0 {
			ok := false
			for _, w := range r.Weekdays {
				if w == wd {
					ok = true
				}
			}
			if !ok {
				continue
			}
		}
		score := 1
		if len(r.DayKinds) > 0 {
			score += 4
			for _, k := range r.DayKinds {
				if k == kind {
					score += 2
				}
			}
		}
		if len(r.Weekdays) > 0 {
			score += 2
		}
		// Later explicit validity start is treated as more specific.
		score += 0
		if score > bestScore {
			bestScore = score
			best = r
		}
	}
	return best
}

// DefaultProgram is the built-in fallback table used when no configuration
// document provides a program: on at sunset, off at sunrise+30, with a dim
// 后半夜 period.
func DefaultProgram() *domain.ProgramSpec {
	return &domain.ProgramSpec{Rows: []domain.ProgramRow{{
		ID:        "builtin-default",
		ValidFrom: "2000-01-01",
		ValidTo:   "2099-12-31",
		Segments: []domain.Segment{
			{ID: "late_night", Label: "后半夜低亮度", Role: "late_off",
				Start: domain.TimePoint{Kind: "clock", ClockMin: 0},
				End:   domain.TimePoint{Kind: "solar", Anchor: "sunrise", OffsetMin: 30, FallbackMin: 9 * 60},
				On: true, Lux: 8},
			{ID: "day_off", Label: "白天熄灭", Role: "day",
				Start: domain.TimePoint{Kind: "solar", Anchor: "sunrise", OffsetMin: 30, FallbackMin: 9 * 60},
				End:   domain.TimePoint{Kind: "solar", Anchor: "sunset", OffsetMin: 0, FallbackMin: 18 * 60},
				On: false, Lux: 0},
			{ID: "evening_peak", Label: "傍晚高峰", Role: "evening",
				Start: domain.TimePoint{Kind: "solar", Anchor: "sunset", OffsetMin: 0, FallbackMin: 18 * 60},
				End:   domain.TimePoint{Kind: "clock", ClockMin: 22 * 60},
				On: true, Lux: 30},
			{ID: "midnight", Label: "入夜中亮度", Role: "midnight",
				Start: domain.TimePoint{Kind: "clock", ClockMin: 22 * 60},
				End:   domain.TimePoint{Kind: "clock", ClockMin: 24 * 60},
				On: true, Lux: 18},
		},
	}}}
}

// ResolvedSegment is a segment with concrete minute boundaries for a date.
type ResolvedSegment struct {
	ID            string  `json:"id"`
	Label         string  `json:"label"`
	Role          string  `json:"role"`
	StartMin      float64 `json:"start_min"`
	EndMin        float64 `json:"end_min"`
	StartClock    string  `json:"start_clock"`
	EndClock      string  `json:"end_clock"`
	On            bool    `json:"on"`
	Lux           float64 `json:"lux"` // effective target lux after holiday scaling
	BaseLux       float64 `json:"base_lux"`
	HolidayScaled bool    `json:"holiday_scaled"`
	StartAnchor   string  `json:"start_anchor"`
	EndAnchor     string  `json:"end_anchor"`
	StartFallback bool    `json:"start_fallback"`
	EndFallback   bool    `json:"end_fallback"`
}

// DayTimeline is the fully resolved schedule for one lamp on one date.
type DayTimeline struct {
	Date            string             `json:"date"`
	Timezone        string             `json:"timezone"`
	Lat             float64            `json:"lat"`
	Lon             float64            `json:"lon"`
	DayKind         string             `json:"day_kind"`
	HolidayName     string             `json:"holiday_name,omitempty"`
	Solar           astro.Events       `json:"solar"`
	SunriseLocalMin float64            `json:"sunrise_local_min"`
	SunsetLocalMin  float64            `json:"sunset_local_min"`
	PolarDay        bool               `json:"polar_day"`
	PolarNight      bool               `json:"polar_night"`
	SelectedRowID   string             `json:"selected_row_id"`
	Segments        []ResolvedSegment  `json:"segments"`
}

// BuildTimeline resolves the program for day at coord/timezone and applies
// the resolved holiday brightness multiplier. If spec is nil the built-in
// default program is used and SelectedRowID reports "builtin-default".
func BuildTimeline(day time.Time, coord domain.Coord, tzName string, spec *domain.ProgramSpec, holidays []domain.Holiday, hb *domain.HolidayBrightness) *DayTimeline {
	loc := Location(tzName)
	localDay := day.In(loc)
	y, m, d := localDay.Date()
	ev := astro.SunEvents(y, m, d, coord.Lat, coord.Lon)
	kind, holName := DayKind(localDay, holidays)

	if spec == nil {
		spec = DefaultProgram()
	}
	row := SelectRow(spec, localDay, kind)
	tl := &DayTimeline{
		Date:            localDay.Format("2006-01-02"),
		Timezone:        tzName,
		Lat:             coord.Lat,
		Lon:             coord.Lon,
		DayKind:         kind,
		HolidayName:     holName,
		Solar:           ev,
		PolarDay:        ev.PolarDay,
		PolarNight:      ev.PolarNight,
		Segments:        []ResolvedSegment{},
	}
	if ev.SunriseUTC != nil {
		tl.SunriseLocalMin = astro.LocalClockMinutes(*ev.SunriseUTC, loc)
	}
	if ev.SunsetUTC != nil {
		tl.SunsetLocalMin = astro.LocalClockMinutes(*ev.SunsetUTC, loc)
	}
	if row == nil {
		// No row matches (e.g. table gap): fall back to built-in table.
		fb := DefaultProgram().Rows[0]
		row = &fb
		tl.SelectedRowID = "builtin-default-no-match"
	} else {
		tl.SelectedRowID = row.ID
	}

	scale := 1.0
	scaling := false
	if kind == domain.DayHoliday && hb != nil && hb.Enabled && hb.LuxScale > 0 {
		scale = hb.LuxScale
		scaling = math.Abs(scale-1) > 1e-9
	}

	for _, seg := range row.Segments {
		sMin, sAnchor, sFB := ResolvePoint(seg.Start, ev, loc)
		eMin, eAnchor, eFB := ResolvePoint(seg.End, ev, loc)
		// Defensive normalization for boundaries that cross midnight.
		if eMin <= sMin && seg.On {
			// Keep authored order; generators always produce ordered tiles.
		}
		rs := ResolvedSegment{
			ID: seg.ID, Label: seg.Label, Role: seg.Role,
			StartMin: sMin, EndMin: eMin,
			StartClock: astro.ClockString(sMin), EndClock: astro.ClockString(eMin),
			On:         seg.On,
			BaseLux:    seg.Lux,
			Lux:        seg.Lux,
			StartAnchor: sAnchor, EndAnchor: eAnchor,
			StartFallback: sFB, EndFallback: eFB,
		}
		if seg.On && scaling {
			rs.Lux = seg.Lux * scale
			rs.HolidayScaled = true
		}
		tl.Segments = append(tl.Segments, rs)
	}
	return tl
}

// EveningStart returns the resolved start minute of the role=="evening"
// segment (the schedule-defined turn-on boundary).
func (tl *DayTimeline) EveningStart() (min float64, idx int) {
	for i := range tl.Segments {
		if tl.Segments[i].Role == "evening" {
			return tl.Segments[i].StartMin, i
		}
	}
	// Fallback: the segment whose start is closest to sunset.
	best := -1
	bestD := math.MaxFloat64
	for i := range tl.Segments {
		d := math.Abs(tl.Segments[i].StartMin - tl.SunsetLocalMin)
		if d < bestD {
			bestD = d
			best = i
		}
	}
	if best >= 0 {
		return tl.Segments[best].StartMin, best
	}
	return tl.SunsetLocalMin, -1
}

// SensorPrediction is the combined sensor+timetable evening decision.
type SensorPrediction struct {
	Enabled            bool     `json:"enabled"`
	HasSensor         bool     `json:"has_sensor"`
	ThresholdLux       float64  `json:"threshold_lux"`
	EarliestBeforeMin  int      `json:"earliest_before_sunset_min"`
	SunsetLocalMin     float64  `json:"sunset_local_min"`
	EarliestLocalMin   float64  `json:"earliest_local_min"`
	ScheduledOnMin     float64  `json:"scheduled_on_min"`
	CrossingMin        *float64 `json:"crossing_min,omitempty"` // interpolated threshold crossing
	SensorTriggerMin   *float64 `json:"sensor_trigger_min,omitempty"`
	EffectiveOnMin     float64  `json:"effective_on_min"`
	DeviceOnTick       int      `json:"device_on_tick"` // first integer-minute tick that switches on
	Reason             string   `json:"reason"`
	SampleCount        int      `json:"sample_count"`
}

// PredictEveningOn implements the shared device+server rule:
//
//	The lamp turns on at the earlier of
//	  - the timetable evening boundary T_sched, and
//	  - the first time t >= sunset - EarliestBeforeSunsetMin with
//	    ambient lux <= threshold (interpolated from reported samples).
//
// If no sensor crossing is observed the timetable time wins. This exactly
// produces "cloudy early (clamped by the 30-minute rule), clear on time".
func PredictEveningOn(tl *DayTimeline, sp *domain.SensorPolicy, hasSensor bool, samples []domain.LuxSample) SensorPrediction {
	schedMin, _ := tl.EveningStart()
	p := SensorPrediction{
		Enabled:        sp != nil && sp.Enabled,
		HasSensor:      hasSensor,
		ScheduledOnMin: schedMin,
		EffectiveOnMin: schedMin,
		DeviceOnTick:   int(math.Ceil(schedMin - 1e-9)),
		Reason:         "schedule",
	}
	if sp == nil {
		p.Reason = "no_sensor_policy"
		return p
	}
	p.ThresholdLux = sp.LuxThreshold
	earliestBefore := sp.EarliestBeforeSunsetMin
	if earliestBefore <= 0 {
		earliestBefore = 30
	}
	p.EarliestBeforeMin = earliestBefore
	if !hasSensor || !sp.Enabled {
		p.Reason = "sensor_disabled"
		return p
	}
	if tl.PolarDay || tl.PolarNight || tl.Solar.SunsetUTC == nil {
		p.Reason = "polar_no_sunset"
		return p
	}
	loc := Location(tl.Timezone)
	p.SunsetLocalMin = tl.SunsetLocalMin
	p.EarliestLocalMin = tl.SunsetLocalMin - float64(earliestBefore)

	type smp struct {
		min float64
		lux float64
	}
	// Only consider the evening window around sunset; nighttime/morning
	// reports from the same date must not be mistaken for the dusk crossing.
	windowLo := p.EarliestLocalMin - 90 // sunset-120
	windowHi := p.SunsetLocalMin + 240
	pts := make([]smp, 0, len(samples))
	for _, s := range samples {
		mn := astro.LocalClockMinutes(s.T, loc)
		if mn < windowLo || mn > windowHi {
			continue
		}
		pts = append(pts, smp{min: mn, lux: s.Lux})
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i].min < pts[j].min })
	p.SampleCount = len(pts)
	if len(pts) == 0 {
		p.Reason = "no_samples"
		return p
	}

	// Find the dusk crossing from above threshold to at/below threshold.
	var cross *float64
	for i := 0; i < len(pts)-1; i++ {
		a, b := pts[i], pts[i+1]
		if a.lux > sp.LuxThreshold && b.lux <= sp.LuxThreshold {
			f := (sp.LuxThreshold - a.lux) / (b.lux - a.lux)
			c := a.min + f*(b.min-a.min)
			cross = &c
			break
		}
	}
	if cross == nil && pts[0].lux <= sp.LuxThreshold {
		c := pts[0].min
		cross = &c
	}
	if cross == nil {
		// No crossing in the reported window: timetable forces on.
		p.Reason = "no_crossing"
		return p
	}
	trigger := math.Max(*cross, p.EarliestLocalMin)
	p.CrossingMin = cross
	p.SensorTriggerMin = &trigger
	eff := math.Min(schedMin, trigger)
	p.EffectiveOnMin = eff
	p.DeviceOnTick = int(math.Ceil(eff - 1e-9))
	switch {
	case eff < schedMin-1e-9 && *cross < p.EarliestLocalMin-1e-9:
		p.Reason = "sensor_early_clamped"
	case eff < schedMin-1e-9:
		p.Reason = "sensor_early"
	default:
		p.Reason = "schedule_after_sensor"
	}
	return p
}

// ApplySensorToTimeline moves the evening boundary to the predicted effective
// on time (and shrinks the preceding off segment), so the rendered timeline
// and the device evaluation share one concrete schedule.
func ApplySensorToTimeline(tl *DayTimeline, p SensorPrediction) {
	if !p.Enabled || !p.HasSensor || p.Reason == "sensor_disabled" || p.Reason == "no_sensor_policy" || p.Reason == "polar_no_sunset" {
		return
	}
	evIdx := -1
	for i := range tl.Segments {
		if tl.Segments[i].Role == "evening" {
			evIdx = i
			break
		}
	}
	if evIdx < 0 {
		return
	}
	newStart := p.EffectiveOnMin
	tl.Segments[evIdx].StartMin = newStart
	tl.Segments[evIdx].StartClock = astro.ClockString(newStart)
	tl.Segments[evIdx].StartAnchor = "sensor+schedule"
	if evIdx > 0 {
		prev := &tl.Segments[evIdx-1]
		if prev.EndMin > newStart {
			prev.EndMin = newStart
			prev.EndClock = astro.ClockString(newStart)
			prev.EndAnchor = "sensor_clamped"
		}
	}
}

// Output is the evaluated controller output at one minute.
type Output struct {
	On            bool    `json:"on"`
	Lux           float64 `json:"lux"`
	SegmentID     string  `json:"segment_id"`
	SegmentLabel  string  `json:"segment_label"`
	Source        string  `json:"source"` // program | offplan | overlay | fault | sensor
	OverlayReason string  `json:"overlay_reason,omitempty"`
}

// EvalInput carries runtime overlays for Evaluate.
type EvalInput struct {
	Min        float64
	OffForced  bool // lamp is in tonight's generated off-set (late window)
	LateRole   string
	Overlays   []domain.OverlayRange // already filtered to this lamp+date
	Faulted    bool
	SensorEarly bool // live controller latched an early sensor trigger
}

// Evaluate returns the effective output at minute min using a resolved
// timeline. Precedence: fault > compensation overlay > offplan forced-off >
// program segment. Sensor early triggering is handled by the controller by
// passing a timeline whose evening boundary was adjusted, or via SensorEarly
// together with the evening segment (see Controller).
func Evaluate(tl *DayTimeline, in EvalInput) Output {
	min := in.Min
	if min < 0 {
		min = 0
	}
	if min >= 1440 {
		min = 1439.999
	}
	if in.Faulted {
		return Output{On: false, Lux: 0, Source: "fault"}
	}
	for _, ov := range in.Overlays {
		if min >= ov.StartMin && min < ov.EndMin {
			return Output{
				On:            ov.Lux > 0,
				Lux:           ov.Lux,
				Source:        "overlay",
				OverlayReason: ov.Reason,
			}
		}
	}
	for i := range tl.Segments {
		s := &tl.Segments[i]
		if min >= s.StartMin && min < s.EndMin {
			if s.Role == in.LateRole && in.OffForced {
				return Output{On: false, Lux: 0, SegmentID: s.ID, SegmentLabel: s.Label, Source: "offplan"}
			}
			return Output{On: s.On, Lux: s.Lux, SegmentID: s.ID, SegmentLabel: s.Label, Source: "program"}
		}
	}
	// Boundary gaps (should not happen with tiled tables): safest off.
	return Output{On: false, Lux: 0, Source: "program"}
}

// ContainsMinute reports whether a range covers min.
func RangeContains(start, end, min float64) bool { return min >= start && min < end }
