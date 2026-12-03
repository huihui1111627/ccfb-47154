package engine

import (
	"fmt"
	"sort"
	"time"

	"streetlight/internal/domain"
	"streetlight/internal/offplan"
	"streetlight/internal/schedule"
)

// Recruitment describes one fault's neighbour search result.
type Recruitment struct {
	FaultLampID string   `json:"fault_lamp_id"`
	RoadID      string   `json:"road_id"`
	BoostLux    float64  `json:"boost_lux"`
	RecruitIDs  []string `json:"recruit_ids"` // nearest healthy lamp each side (max 2)
	LeftID      string   `json:"left_id,omitempty"`
	RightID     string   `json:"right_id,omitempty"`
}

// ComputeRecruitment performs the outward search for every currently faulty
// lamp. The immediate front/back poles are recruited when healthy; if one is
// itself faulty the search continues outward up to the policy limit
// (MaxSearch==0 means to the road end).
func (e *Engine) ComputeRecruitment(at time.Time) []Recruitment {
	e.mu.RLock()
	faultIDs := make([]string, 0)
	for id, l := range e.Lamps {
		if l.Fault {
			faultIDs = append(faultIDs, id)
		}
	}
	e.mu.RUnlock()
	sort.Strings(faultIDs)

	var out []Recruitment
	for _, fid := range faultIDs {
		rc, err := e.Resolve(fid, at)
		if err != nil || rc.Compensation == nil || !rc.Compensation.Enabled {
			continue
		}
		e.mu.RLock()
		fl := e.Lamps[fid]
		if fl == nil {
			e.mu.RUnlock()
			continue
		}
		road := e.Roads[fl.RoadID]
		e.mu.RUnlock()
		if road == nil {
			continue
		}
		idx := -1
		for i, id := range road.PoleIDs {
			if id == fid {
				idx = i
				break
			}
		}
		if idx < 0 {
			continue
		}
		policy := rc.Compensation
		rec := Recruitment{FaultLampID: fid, RoadID: road.ID, BoostLux: policy.BoostLux, RecruitIDs: []string{}}

		findSide := func(step int) string {
			// step -1 = left (decreasing index), +1 = right.
			limit := len(road.PoleIDs)
			if policy.MaxSearch > 0 {
				limit = policy.MaxSearch
			}
			for dist := 1; dist <= limit; dist++ {
				pi := idx + step*dist
				if pi < 0 || pi >= len(road.PoleIDs) {
					return ""
				}
				lid := road.PoleIDs[pi]
				e.mu.RLock()
				l := e.Lamps[lid]
				e.mu.RUnlock()
				if l != nil && !l.Fault {
					return lid
				}
				// faulty neighbour: keep searching outward.
			}
			return ""
		}
		if left := findSide(-1); left != "" {
			rec.LeftID = left
			rec.RecruitIDs = append(rec.RecruitIDs, left)
		}
		if right := findSide(+1); right != "" {
			rec.RightID = right
			rec.RecruitIDs = append(rec.RecruitIDs, right)
		}
		out = append(out, rec)
	}
	return out
}

// mergedRange is an internal interval with provenance.
type rawRange struct {
	rng    domain.OverlayRange
	source string
}

// OverlaysForLampDate returns the merged compensation overlay ranges that
// apply to lampID on dateStr (YYYY-MM-DD) given the fault state at at.
func (e *Engine) OverlaysForLampDate(lampID, dateStr string, at time.Time) []domain.OverlayRange {
	recs := e.ComputeRecruitment(at)
	var raws []rawRange
	for _, rec := range recs {
		isRecruit := false
		for _, rid := range rec.RecruitIDs {
			if rid == lampID {
				isRecruit = true
				break
			}
		}
		if !isRecruit {
			continue
		}
		// Build the faulted lamp's baseline on-periods for that date.
		rcF, err := e.Resolve(rec.FaultLampID, at)
		if err != nil {
			continue
		}
		e.mu.RLock()
		fl := e.Lamps[rec.FaultLampID]
		e.mu.RUnlock()
		if fl == nil {
			continue
		}
		loc := schedule.Location(fl.Timezone)
		day, err := time.ParseInLocation("2006-01-02", dateStr, loc)
		if err != nil {
			continue
		}
		tl := schedule.BuildTimeline(day, fl.Coord, fl.Timezone, rcF.Program, e.Holidays, rcF.Holiday)
		// If the faulted lamp itself is scheduled off in the late window,
		// that period needs no compensation.
		plan := e.PlanForDate(rec.RoadID, dateStr)
		fOff := rcF.OffPlan != nil && rcF.OffPlan.Enabled && offplan.IsOffTonight(plan, dateStr, rec.FaultLampID)
		for _, seg := range tl.Segments {
			if !seg.On {
				continue
			}
			if fOff && seg.Role == "late_off" {
				continue
			}
			raws = append(raws, rawRange{rng: domain.OverlayRange{
				Date:         dateStr,
				StartMin:     seg.StartMin,
				EndMin:       seg.EndMin,
				Lux:          rec.BoostLux,
				Reason:       fmt.Sprintf("故障灯 %s 熄灭，相邻补光", rec.FaultLampID),
				SourceLampID: rec.FaultLampID,
			}, source: rec.FaultLampID})
		}
	}
	return mergeRanges(raws)
}

// mergeRanges sorts and unions overlapping/adjacent ranges. When several
// faults recruit the same lamp, the higher boost wins and reasons are joined.
func mergeRanges(raws []rawRange) []domain.OverlayRange {
	if len(raws) == 0 {
		return []domain.OverlayRange{}
	}
	sort.SliceStable(raws, func(i, j int) bool {
		if raws[i].rng.StartMin != raws[j].rng.StartMin {
			return raws[i].rng.StartMin < raws[j].rng.StartMin
		}
		return raws[i].rng.EndMin < raws[j].rng.EndMin
	})
	var out []domain.OverlayRange
	for _, rr := range raws {
		r := rr.rng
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
		// accumulate source ids/reasons
		if r.SourceLampID != "" && last.SourceLampID != r.SourceLampID {
			last.Reason = last.Reason + "；" + r.Reason
			last.SourceLampID = last.SourceLampID + "," + r.SourceLampID
		}
	}
	return out
}

// PlanForDate returns the plan covering dateStr, generating it if needed.
func (e *Engine) PlanForDate(roadID, dateStr string) *domain.OffPlan {
	day, err := time.Parse("2006-01-02", dateStr)
	if err != nil {
		return nil
	}
	monday := day.AddDate(0, 0, -int((day.Weekday()+6)%7))
	return e.GetPlan(roadID, monday)
}

// GetPlan returns (creating on demand) the plan for the week starting weekStart.
func (e *Engine) GetPlan(roadID string, weekStart time.Time) *domain.OffPlan {
	key := weekStart.Format("2006-01-02")
	e.mu.Lock()
	if m := e.Plans[roadID]; m != nil {
		if p := m[key]; p != nil {
			e.mu.Unlock()
			return p
		}
	}
	road := e.Roads[roadID]
	if road == nil {
		e.mu.Unlock()
		return nil
	}
	e.PlanVersion[roadID]++
	ver := e.PlanVersion[roadID]
	plan := offplan.GenerateWeek(road, weekStart, ver)
	if e.Plans[roadID] == nil {
		e.Plans[roadID] = map[string]*domain.OffPlan{}
	}
	e.Plans[roadID][key] = plan
	e.BundleVersion++
	e.mu.Unlock()
	return plan
}

// RegenerateRoadPlans bumps the plan version and rebuilds the weeks covering
// `at` and the following week (used after topology/crosswalk changes).
func (e *Engine) RegenerateRoadPlans(roadID string, at time.Time) []*domain.OffPlan {
	monday := at.AddDate(0, 0, -int((at.Weekday()+6)%7))
	var plans []*domain.OffPlan
	for _, w := range []time.Time{monday, monday.AddDate(0, 0, 7)} {
		key := w.Format("2006-01-02")
		e.mu.Lock()
		road := e.Roads[roadID]
		e.PlanVersion[roadID]++
		ver := e.PlanVersion[roadID]
		plan := offplan.GenerateWeek(road, w, ver)
		if e.Plans[roadID] == nil {
			e.Plans[roadID] = map[string]*domain.OffPlan{}
		}
		e.Plans[roadID][key] = plan
		e.BundleVersion++
		e.mu.Unlock()
		plans = append(plans, plan)
	}
	return plans
}

// BuildBundle assembles the offline device bundle for a lamp. weekStart selects
// the weekly off-plan (Monday date string); overlays cover that plan's dates.
func (e *Engine) BuildBundle(lampID, weekStartStr string, at time.Time) (*domain.DeviceBundle, error) {
	e.mu.RLock()
	lamp, ok := e.Lamps[lampID]
	if !ok {
		e.mu.RUnlock()
		return nil, fmt.Errorf("lamp %q not found", lampID)
	}
	model := e.Models[lamp.ModelID]
	holidays := append([]domain.Holiday(nil), e.Holidays...)
	bv := e.BundleVersion
	e.mu.RUnlock()
	if model == nil {
		return nil, fmt.Errorf("model %q not found for lamp %s", lamp.ModelID, lampID)
	}
	rc, err := e.Resolve(lampID, at)
	if err != nil {
		return nil, err
	}
	weekStart, err := time.Parse("2006-01-02", weekStartStr)
	if err != nil {
		weekStart = time.Now()
	}
	plan := e.GetPlan(lamp.RoadID, weekStart)

	var overlays []domain.OverlayRange
	if plan != nil {
		for _, night := range plan.Nights {
			overlays = append(overlays, e.OverlaysForLampDate(lampID, night.Date, at)...)
		}
	}
	if overlays == nil {
		overlays = []domain.OverlayRange{}
	}
	return &domain.DeviceBundle{
		SchemaVersion: 1,
		LampID:        lampID,
		BundleVersion:  bv,
		GeneratedAt:   at,
		Coord:         lamp.Coord,
		Timezone:      lamp.Timezone,
		HasSensor:     lamp.HasSensor,
		Model:         *model,
		Program:       rc.Program,
		Sensor:        rc.Sensor,
		Compensation:  rc.Compensation,
		OffPlanPolicy: rc.OffPlan,
		Holiday:       rc.Holiday,
		Holidays:      holidays,
		OffPlan:       plan,
		Overlays:      overlays,
	}, nil
}

// AddSensorSamples appends reported lux samples (kept sorted by time).
func (e *Engine) AddSensorSamples(lampID string, samples []domain.LuxSample) {
	if len(samples) == 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.Reports[lampID] = append(e.Reports[lampID], samples...)
	sort.Slice(e.Reports[lampID], func(i, j int) bool {
		return e.Reports[lampID][i].T.Before(e.Reports[lampID][j].T)
	})
}

// ReportStatus stores the latest device meter/status values.
func (e *Engine) ReportStatus(st domain.DeviceStatus) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if l := e.Lamps[st.LampID]; l != nil {
		l.HoursLit = st.HoursLit
	}
}
