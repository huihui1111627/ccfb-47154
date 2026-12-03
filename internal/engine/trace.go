package engine

import (
	"time"

	"streetlight/internal/decay"
	"streetlight/internal/domain"
	"streetlight/internal/offplan"
	"streetlight/internal/schedule"
)

// SegmentView is a resolved segment enriched with the power it would draw at
// the lamp's current meter hours.
type SegmentView struct {
	schedule.ResolvedSegment
	PowerW   float64 `json:"power_w"`
	Capped   bool    `json:"capped"`
	AchLux   float64 `json:"achieved_lux"`
}

// PowerView is the server-side power calculation for one lamp right now.
type PowerView struct {
	HoursLit     float64 `json:"hours_lit"`
	Retention    float64 `json:"retention"`
	TargetLux    float64 `json:"target_lux"`
	PowerW       float64 `json:"power_w"`
	RatedPowerW  float64 `json:"rated_power_w"`
	Capped       bool    `json:"capped"`
	AchievedLux  float64 `json:"achieved_lux"`
	ModelID      string  `json:"model_id"`
	ModelName    string  `json:"model_name"`
}

// Trace is the full "one lamp" payload for the web inspector.
type Trace struct {
	Lamp        *domain.Lamp            `json:"lamp"`
	Road        *domain.Road            `json:"road"`
	District    *domain.District        `json:"district,omitempty"`
	Model       *domain.LampModel       `json:"model"`
	Date        string                  `json:"date"`
	At          time.Time               `json:"at"`
	Config      *ResolvedConfig         `json:"config"`
	Timeline    *schedule.DayTimeline    `json:"timeline"` // schedule + holiday + sensor-adjusted
	Sensor      *schedule.SensorPrediction `json:"sensor,omitempty"`
	OffPlan     *domain.OffPlan         `json:"off_plan,omitempty"`
	TonightOff  bool                    `json:"tonight_off"`
	Overlays    []domain.OverlayRange    `json:"overlays"`
	Recruitment []Recruitment            `json:"recruitment"` // road-wide active recruitments
	Power       *PowerView              `json:"power"`
	Segments    []SegmentView           `json:"segments"`
	NowOutput   *schedule.Output        `json:"now_output,omitempty"`
}

// BuildTrace computes the complete inspector view for lampID on dateStr.
// at is the evaluation instant (resolution, fault state, reported samples
// cutoff and "current output").
func (e *Engine) BuildTrace(lampID, dateStr string, at time.Time) (*Trace, error) {
	if at.IsZero() {
		at = e.now()
	}
	e.mu.RLock()
	lamp := e.Lamps[lampID]
	var lampCopy domain.Lamp
	if lamp != nil {
		lampCopy = *lamp
		if lamp.Tags != nil {
			lampCopy.Tags = map[string]string{}
			for k, v := range lamp.Tags {
				lampCopy.Tags[k] = v
			}
		}
	}
	road := e.Roads[lampCopy.RoadID]
	var roadCopy *domain.Road
	if road != nil {
		rc := *road
		rc.PoleIDs = append([]string(nil), road.PoleIDs...)
		rc.Crosswalks = append([]domain.Crosswalk(nil), road.Crosswalks...)
		roadCopy = &rc
	}
	var district *domain.District
	if road != nil {
		if d := e.Districts[road.DistrictID]; d != nil {
			dc := *d
			district = &dc
		}
	}
	model := e.Models[lampCopy.ModelID]
	var modelCopy *domain.LampModel
	if model != nil {
		mc := *model
		mc.Decay = append([]domain.DecayPoint(nil), model.Decay...)
		modelCopy = &mc
	}
	holidays := append([]domain.Holiday(nil), e.Holidays...)
	allReports := e.Reports[lampID]
	e.mu.RUnlock()

	if lamp == nil {
		return nil, errLampNotFound(lampID)
	}
	rc, err := e.Resolve(lampID, at)
	if err != nil {
		return nil, err
	}

	loc := schedule.Location(lampCopy.Timezone)
	day, err := time.ParseInLocation("2006-01-02", dateStr, loc)
	if err != nil {
		day = at.In(loc)
		dateStr = day.Format("2006-01-02")
	}

	tl := schedule.BuildTimeline(day, lampCopy.Coord, lampCopy.Timezone, rc.Program, holidays, rc.Holiday)

	// Only samples belonging to this trace date and not after `at`.
	var daySamples []domain.LuxSample
	for _, s := range allReports {
		if s.T.In(loc).Format("2006-01-02") == dateStr && !s.T.After(at) {
			daySamples = append(daySamples, s)
		}
	}
	pred := schedule.PredictEveningOn(tl, rc.Sensor, lampCopy.HasSensor, daySamples)
	schedule.ApplySensorToTimeline(tl, pred)

	plan := e.PlanForDate(lampCopy.RoadID, dateStr)
	offForced := rc.OffPlan != nil && rc.OffPlan.Enabled && offplan.IsOffTonight(plan, dateStr, lampID)
	overlays := e.OverlaysForLampDate(lampID, dateStr, at)
	recs := e.ComputeRecruitment(at)

	minNow := LocalMinute(at.In(loc))
	nowOut := schedule.Evaluate(tl, schedule.EvalInput{
		Min:        minNow,
		OffForced:  offForced,
		LateRole:   "late_off",
		Overlays:   overlays,
		Faulted:    lampCopy.Fault,
	})

	// Segment power views at the device's current meter hours.
	var segs []SegmentView
	for _, rs := range tl.Segments {
		sv := SegmentView{ResolvedSegment: rs}
		if rs.On && rs.Lux > 0 && modelCopy != nil {
			pw, capped, ach := decay.PowerForLux(*modelCopy, lampCopy.HoursLit, rs.Lux)
			sv.PowerW = decay.RoundW(pw)
			sv.Capped = capped
			sv.AchLux = ach
		}
		segs = append(segs, sv)
	}

	var power *PowerView
	if modelCopy != nil {
		ret := decay.Retention(*modelCopy, lampCopy.HoursLit)
		pw, capped, ach := decay.PowerForLux(*modelCopy, lampCopy.HoursLit, nowOut.Lux)
		power = &PowerView{
			HoursLit: lampCopy.HoursLit, Retention: ret, TargetLux: nowOut.Lux,
			PowerW: decay.RoundW(pw), RatedPowerW: modelCopy.RatedPowerW,
			Capped: capped, AchievedLux: ach, ModelID: modelCopy.ID, ModelName: modelCopy.Name,
		}
	}

	return &Trace{
		Lamp: &lampCopy, Road: roadCopy, District: district, Model: modelCopy,
		Date: dateStr, At: at, Config: rc, Timeline: tl, Sensor: &pred,
		OffPlan: plan, TonightOff: offForced, Overlays: overlays,
		Recruitment: recs, Power: power, Segments: segs, NowOutput: &nowOut,
	}, nil
}

// LocalMinute returns minutes after midnight for t in its own location.
func LocalMinute(t time.Time) float64 {
	return float64(t.Hour()*60+t.Minute()) + float64(t.Second())/60.0 + float64(t.Nanosecond())/1e9/60.0
}

type lampNotFoundErr string

func (e lampNotFoundErr) Error() string { return "lamp not found: " + string(e) }
func errLampNotFound(id string) error  { return lampNotFoundErr(id) }
