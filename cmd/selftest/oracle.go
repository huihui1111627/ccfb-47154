package main

// oracle.go is the deliberately dumb, from-scratch recomputation used by the
// self-test. It does NOT call engine.Resolve / schedule.BuildTimeline /
// engine recruitment: it walks the raw documents and entities itself and
// re-implements the composition rules. The only shared kernels are astro
// (independently checked against published data) and decay (pure physics).

import (
	"fmt"
	"math"
	"sort"
	"time"

	"streetlight/internal/astro"
	"streetlight/internal/domain"
	"streetlight/internal/engine"
	"streetlight/internal/schedule"
	"streetlight/internal/simgen"
)

type oCandidate struct {
	layer   domain.Layer
	scopeID string
	doc     *domain.ConfigDoc
	rank    float64
}

type oResolved struct {
	program      *domain.ProgramSpec
	sensor       *domain.SensorPolicy
	comp         *domain.CompensationPolicy
	off          *domain.OffPlanPolicy
	holiday      *domain.HolidayBrightness
	winScope     map[string]string
	winDoc       map[string]*domain.ConfigDoc
	memberships  []oMembership
}

type oMembership struct {
	group   *domain.Group
	reasons []string
}

type oSeg struct {
	id, role, label   string
	startMin, endMin  float64
	on                bool
	lux               float64
}

type oDay struct {
	date       string
	res        *oResolved
	segments   []oSeg // base, holiday-scaled
	adj        []oSeg // sensor-adjusted
	offForced  bool
	overlays   []domain.OverlayRange
	predEff    float64
	predTick   int
	sensorReason string
	sunsetMin  float64
}

// Oracle recomputes expected values.
type Oracle struct {
	eng   *engine.Engine
	sm    *simgen.SensorModel
	at    time.Time
	cache map[string]*oDay
}

func NewOracle(eng *engine.Engine, sm *simgen.SensorModel) *Oracle {
	return &Oracle{eng: eng, sm: sm, cache: map[string]*oDay{}}
}

// Reset drops cached day models for a new scenario state.
func (o *Oracle) Reset(at time.Time) {
	o.at = at
	o.cache = map[string]*oDay{}
}

func (o *Oracle) locOf(l *domain.Lamp) *time.Location { return schedule.Location(l.Timezone) }

// ---- independent group matching ----

func (o *Oracle) groupMatches(g *domain.Group, l *domain.Lamp, at time.Time) (bool, []string) {
	var reasons []string
	manual := false
	for _, id := range g.ManualMembers {
		if id == l.ID {
			manual = true
		}
	}
	if g.Rule == nil {
		return manual, mapIf(manual, "手工名单")
	}
	r := g.Rule
	ok := true
	road := o.eng.Roads[l.RoadID]
	if r.RoadID != "" {
		if road == nil || road.ID != r.RoadID {
			ok = false
		} else {
			reasons = append(reasons, "路段="+r.RoadID)
		}
	}
	if r.DistrictID != "" {
		if road == nil || road.DistrictID != r.DistrictID {
			ok = false
		} else {
			reasons = append(reasons, "区="+r.DistrictID)
		}
	}
	if r.ModelID != "" {
		if l.ModelID != r.ModelID {
			ok = false
		} else {
			reasons = append(reasons, "型号="+r.ModelID)
		}
	}
	if r.HasSensor != nil {
		if l.HasSensor != *r.HasSensor {
			ok = false
		} else if *r.HasSensor {
			reasons = append(reasons, "有传感器")
		}
	}
	// Calendar-anniversary age rule (matches groups.ageBeforeLimit): an
	// integral year limit is measured by AddDate, not the 365.25 average.
	youngerThan := func(years float64) bool {
		if years <= 0 {
			return true
		}
		if years == math.Trunc(years) {
			return at.Before(l.InstalledAt.AddDate(int(years), 0, 0))
		}
		age := at.Sub(l.InstalledAt).Hours() / (24 * 365.25)
		return age < years
	}
	if r.MaxAgeYears > 0 && !youngerThan(r.MaxAgeYears) {
		ok = false
	}
	if r.MinAgeYears > 0 && youngerThan(r.MinAgeYears) {
		ok = false
	}
	if r.TagKey != "" {
		v, exists := l.Tags[r.TagKey]
		if !exists || (r.TagValue != "" && v != r.TagValue) {
			ok = false
		}
	}
	if !ok {
		return false, nil
	}
	if manual {
		reasons = append([]string{"手工名单"}, reasons...)
	}
	return true, reasons
}

func mapIf(ok bool, s string) []string {
	if ok {
		return []string{s}
	}
	return nil
}

func (o *Oracle) memberships(l *domain.Lamp) []oMembership {
	var out []oMembership
	for _, g := range o.eng.Groups {
		if ok, rs := o.groupMatches(g, l, o.at); ok {
			out = append(out, oMembership{group: g, reasons: rs})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].group.Precedence < out[j].group.Precedence })
	return out
}

// ---- independent layered resolution ----

func (o *Oracle) candidates(l *domain.Lamp) []oCandidate {
	var cs []oCandidate
	add := func(layer domain.Layer, scope string, g *domain.Group) {
		doc := o.eng.DocsByScope[engine.ScopeKey(layer, scope)]
		rank := float64(domain.LayerRank(layer))
		if g != nil {
			rank -= float64(g.Precedence) * 1e-6
		}
		cs = append(cs, oCandidate{layer: layer, scopeID: scope, doc: doc, rank: rank})
	}
	add(domain.LayerCity, "city", nil)
	if road := o.eng.Roads[l.RoadID]; road != nil {
		if road.DistrictID != "" {
			add(domain.LayerDistrict, road.DistrictID, nil)
		}
		add(domain.LayerRoad, road.ID, nil)
	}
	for _, m := range o.memberships(l) {
		add(domain.LayerGroup, m.group.ID, m.group)
	}
	add(domain.LayerLight, l.ID, nil)
	return cs
}

func pickWinner(cs []oCandidate, key string) *oCandidate {
	var best *oCandidate
	bestRank := math.Inf(-1)
	for i := range cs {
		c := &cs[i]
		if c.doc == nil {
			continue
		}
		present := false
		switch key {
		case engine.ItemProgram:
			present = c.doc.Values.Program != nil
		case engine.ItemSensor:
			present = c.doc.Values.Sensor != nil
		case engine.ItemCompensation:
			present = c.doc.Values.Compensation != nil
		case engine.ItemOffPlan:
			present = c.doc.Values.OffPlan != nil
		case engine.ItemHoliday:
			present = c.doc.Values.HolidayBrightness != nil
		}
		if present && c.rank > bestRank {
			bestRank = c.rank
			best = c
		}
	}
	return best
}

func (o *Oracle) resolve(l *domain.Lamp) *oResolved {
	cs := o.candidates(l)
	r := &oResolved{winScope: map[string]string{}, winDoc: map[string]*domain.ConfigDoc{}, memberships: o.memberships(l)}
	set := func(key string, apply func(w *oCandidate)) {
		w := pickWinner(cs, key)
		if w != nil {
			r.winScope[key] = string(w.layer) + "/" + w.scopeID
			r.winDoc[key] = w.doc
			apply(w)
		}
	}
	set(engine.ItemProgram, func(w *oCandidate) { r.program = w.doc.Values.Program })
	set(engine.ItemSensor, func(w *oCandidate) { r.sensor = w.doc.Values.Sensor })
	set(engine.ItemCompensation, func(w *oCandidate) { r.comp = w.doc.Values.Compensation })
	set(engine.ItemOffPlan, func(w *oCandidate) { r.off = w.doc.Values.OffPlan })
	set(engine.ItemHoliday, func(w *oCandidate) { r.holiday = w.doc.Values.HolidayBrightness })
	if r.program == nil {
		r.program = schedule.DefaultProgram()
	}
	if r.sensor == nil {
		r.sensor = engine.DefaultSensor()
	}
	if r.comp == nil {
		r.comp = engine.DefaultCompensation()
	}
	if r.off == nil {
		r.off = engine.DefaultOffPlanPolicy()
	}
	if r.holiday == nil {
		r.holiday = engine.DefaultHoliday()
	}
	return r
}

// ---- independent time/row resolution ----

func (o *Oracle) resolvePoint(tp domain.TimePoint, ev astro.Events, loc *time.Location) (float64, bool) {
	if tp.Kind == "clock" {
		return float64(tp.ClockMin), false
	}
	var anc *time.Time
	switch tp.Anchor {
	case "sunrise":
		anc = ev.SunriseUTC
	case "sunset":
		anc = ev.SunsetUTC
	case "solar_noon":
		n := ev.SolarNoonUTC
		anc = &n
	}
	if anc == nil {
		return float64(tp.FallbackMin), true
	}
	t := anc.Add(time.Duration(tp.OffsetMin) * time.Minute)
	return astro.LocalClockMinutes(t, loc), false
}

func (o *Oracle) dayKind(day time.Time) (string, string) {
	ds := day.Format("2006-01-02")
	for _, h := range o.eng.Holidays {
		if ds >= h.From && ds <= h.To {
			return domain.DayHoliday, h.Name
		}
	}
	if day.Weekday() == time.Saturday || day.Weekday() == time.Sunday {
		return domain.DayWeekend, ""
	}
	return domain.DayWorkday, ""
}

func (o *Oracle) selectRow(spec *domain.ProgramSpec, day time.Time, kind string) *domain.ProgramRow {
	ds := day.Format("2006-01-02")
	wd := int(day.Weekday())
	best := -1
	var bestRow *domain.ProgramRow
	for i := range spec.Rows {
		r := &spec.Rows[i]
		if r.ValidFrom != "" && ds < r.ValidFrom {
			continue
		}
		if r.ValidTo != "" && ds > r.ValidTo {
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
			score += 6
		}
		if len(r.Weekdays) > 0 {
			score += 2
		}
		if score > best {
			best = score
			bestRow = r
		}
	}
	if bestRow == nil {
		fb := schedule.DefaultProgram().Rows[0]
		return &fb
	}
	return bestRow
}

func (o *Oracle) offSetFor(roadID, dateStr string) map[string]bool {
	out := map[string]bool{}
	for _, p := range o.eng.Plans[roadID] {
		for _, n := range p.Nights {
			if n.Date == dateStr {
				for _, id := range n.OffLampIDs {
					out[id] = true
				}
				return out
			}
		}
	}
	return out
}

// ---- independent compensation recruitment ----

type oRawRange struct {
	rng domain.OverlayRange
}

func (o *Oracle) recruitments() []engine.Recruitment {
	var fids []string
	for id, l := range o.eng.Lamps {
		if l.Fault {
			fids = append(fids, id)
		}
	}
	sort.Strings(fids)
	var recs []engine.Recruitment
	for _, fid := range fids {
		fl := o.eng.Lamps[fid]
		road := o.eng.Roads[fl.RoadID]
		if road == nil {
			continue
		}
		res := o.resolve(fl)
		if !res.comp.Enabled {
			continue
		}
		idx := -1
		for i, id := range road.PoleIDs {
			if id == fid {
				idx = i
			}
		}
		if idx < 0 {
			continue
		}
		rec := engine.Recruitment{FaultLampID: fid, RoadID: road.ID, BoostLux: res.comp.BoostLux}
		search := func(dir int) string {
			limit := len(road.PoleIDs)
			if res.comp.MaxSearch > 0 {
				limit = res.comp.MaxSearch
			}
			for d := 1; d <= limit; d++ {
				pi := idx + dir*d
				if pi < 0 || pi >= len(road.PoleIDs) {
					return ""
				}
				lid := road.PoleIDs[pi]
				if l := o.eng.Lamps[lid]; l != nil && !l.Fault {
					return lid
				}
			}
			return ""
		}
		rec.LeftID = search(-1)
		rec.RightID = search(+1)
		if rec.LeftID != "" {
			rec.RecruitIDs = append(rec.RecruitIDs, rec.LeftID)
		}
		if rec.RightID != "" {
			rec.RecruitIDs = append(rec.RecruitIDs, rec.RightID)
		}
		recs = append(recs, rec)
	}
	return recs
}

func (o *Oracle) overlaysFor(lampID, dateStr string) []domain.OverlayRange {
	var raws []domain.OverlayRange
	for _, rec := range o.recruitments() {
		isRecruit := false
		for _, rid := range rec.RecruitIDs {
			if rid == lampID {
				isRecruit = true
			}
		}
		if !isRecruit {
			continue
		}
		fd := o.Day(rec.FaultLampID, dateStr)
		fOff := fd.offForced
		for _, s := range fd.segments {
			if !s.on {
				continue
			}
			if fOff && s.role == "late_off" {
				continue
			}
			raws = append(raws, domain.OverlayRange{
				Date: dateStr, StartMin: s.startMin, EndMin: s.endMin, Lux: rec.BoostLux,
				Reason: fmt.Sprintf("故障灯 %s 熄灭，相邻补光", rec.FaultLampID), SourceLampID: rec.FaultLampID,
			})
		}
	}
	sort.SliceStable(raws, func(i, j int) bool { return raws[i].StartMin < raws[j].StartMin })
	var out []domain.OverlayRange
	for _, r := range raws {
		if len(out) == 0 || r.StartMin > out[len(out)-1].EndMin+1e-6 {
			out = append(out, r)
			continue
		}
		last := &out[len(out)-1]
		if r.EndMin > last.EndMin {
			last.EndMin = r.EndMin
		}
		if r.Lux > last.Lux {
			last.Lux = r.Lux
		}
		if r.SourceLampID != "" && last.SourceLampID != r.SourceLampID {
			last.Reason += "；" + r.Reason
			last.SourceLampID += "," + r.SourceLampID
		}
	}
	if out == nil {
		out = []domain.OverlayRange{}
	}
	return out
}

// Day builds (cached) the complete expected day model.
func (o *Oracle) Day(lampID, dateStr string) *oDay {
	key := lampID + "|" + dateStr
	if d, ok := o.cache[key]; ok {
		return d
	}
	l := o.eng.Lamps[lampID]
	loc := o.locOf(l)
	day, _ := time.ParseInLocation("2006-01-02", dateStr, loc)
	y, m, dd := day.Date()
	ev := astro.SunEvents(y, m, dd, l.Coord.Lat, l.Coord.Lon)
	kind, _ := o.dayKind(day)
	res := o.resolve(l)
	row := o.selectRow(res.program, day, kind)

	d := &oDay{date: dateStr, res: res}
	if ev.SunsetUTC != nil {
		d.sunsetMin = astro.LocalClockMinutes(*ev.SunsetUTC, loc)
	}
	scale := 1.0
	if kind == domain.DayHoliday && res.holiday.Enabled && res.holiday.LuxScale > 0 {
		scale = res.holiday.LuxScale
	}
	for _, seg := range row.Segments {
		sm, _ := o.resolvePoint(seg.Start, ev, loc)
		em, _ := o.resolvePoint(seg.End, ev, loc)
		lux := seg.Lux
		if seg.On {
			lux *= scale
		}
		d.segments = append(d.segments, oSeg{
			id: seg.ID, role: seg.Role, label: seg.Label,
			startMin: sm, endMin: em, on: seg.On, lux: lux,
		})
	}
	offSet := o.offSetFor(l.RoadID, dateStr)
	d.offForced = res.off.Enabled && offSet[lampID]
	d.overlays = o.overlaysFor(lampID, dateStr)

	// Independent sensor + timetable evening decision from the deterministic
	// sensor fixture curve (the same readings the controller consumes).
	d.adj = append([]oSeg(nil), d.segments...)
	schedStart := 0.0
	for _, s := range d.segments {
		if s.role == "evening" {
			schedStart = s.startMin
		}
	}
	d.predEff = schedStart
	d.predTick = int(math.Ceil(schedStart - 1e-9))
	d.sensorReason = "schedule"
	if l.HasSensor && res.sensor.Enabled && !ev.PolarDay && !ev.PolarNight && ev.SunsetUTC != nil {
		samples := o.sm.EveningSamples(lampID, dateStr, loc, d.sunsetMin)
		earliestBefore := res.sensor.EarliestBeforeSunsetMin
		if earliestBefore <= 0 {
			earliestBefore = 30
		}
		earliest := d.sunsetMin - float64(earliestBefore)
		// Filter to the evening window and find the threshold crossing.
		type sp struct{ min, lux float64 }
		var pts []sp
		for _, s := range samples {
			mn := astro.LocalClockMinutes(s.T, loc)
			if mn < earliest-90 || mn > d.sunsetMin+240 {
				continue
			}
			pts = append(pts, sp{mn, s.Lux})
		}
		sort.Slice(pts, func(i, j int) bool { return pts[i].min < pts[j].min })
		var cross *float64
		for i := 0; i < len(pts)-1; i++ {
			a, b := pts[i], pts[i+1]
			if a.lux > res.sensor.LuxThreshold && b.lux <= res.sensor.LuxThreshold {
				c := a.min + (res.sensor.LuxThreshold-a.lux)/(b.lux-a.lux)*(b.min-a.min)
				cross = &c
				break
			}
		}
		if cross != nil {
			trigger := math.Max(*cross, earliest)
			eff := math.Min(schedStart, trigger)
			d.predEff = eff
			d.predTick = int(math.Ceil(eff - 1e-9))
			if eff < schedStart-1e-9 {
				d.sensorReason = "sensor_early"
			} else {
				d.sensorReason = "schedule_after_sensor"
			}
			// Move the evening boundary exactly like the server trace does.
			for i := range d.adj {
				if d.adj[i].role == "evening" {
					d.adj[i].startMin = eff
					if i > 0 && d.adj[i-1].endMin > eff {
						d.adj[i-1].endMin = eff
					}
					break
				}
			}
		}
	}
	o.cache[key] = d
	return d
}

// EvalAt evaluates the expected output at instant t using adjusted segments.
func (o *Oracle) EvalAt(lampID string, t time.Time) schedule.Output {
	l := o.eng.Lamps[lampID]
	loc := o.locOf(l)
	lt := t.In(loc)
	dateStr := lt.Format("2006-01-02")
	min := float64(lt.Hour()*60 + lt.Minute()) + float64(lt.Second())/60
	d := o.Day(lampID, dateStr)
	if l.Fault {
		return schedule.Output{On: false, Lux: 0, Source: "fault"}
	}
	for _, ov := range d.overlays {
		if min >= ov.StartMin && min < ov.EndMin {
			return schedule.Output{On: ov.Lux > 0, Lux: ov.Lux, Source: "overlay", OverlayReason: ov.Reason}
		}
	}
	for i := range d.adj {
		s := &d.adj[i]
		if min >= s.startMin && min < s.endMin {
			if s.role == "late_off" && d.offForced {
				return schedule.Output{On: false, Lux: 0, SegmentID: s.id, Source: "offplan"}
			}
			return schedule.Output{On: s.on, Lux: s.lux, SegmentID: s.id, Source: "program"}
		}
	}
	return schedule.Output{On: false, Lux: 0, Source: "program"}
}
