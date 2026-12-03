package deviceclient

import (
	"context"
	"sync"
	"time"

	"streetlight/internal/astro"
	"streetlight/internal/decay"
	"streetlight/internal/domain"
	"streetlight/internal/offplan"
	"streetlight/internal/schedule"
)

// Transition records an on/off switch the controller made locally.
type Transition struct {
	Date   string    `json:"date"`
	Minute float64   `json:"minute"` // local minutes after midnight of the switch tick
	Clock  string    `json:"clock"`
	From   bool      `json:"from"`
	To     bool      `json:"to"`
	Source string    `json:"source"`
	Lux    float64   `json:"lux"`
	At     time.Time `json:"at"`
}

// Controller is the simulated lamp controller. It is the device-side
// counterpart of the server engine: it holds the last bundle, evaluates the
// day table entirely locally (offline-capable), runs the sensor+timetable
// evening rule, applies off-plan and compensation overlays, and converts the
// target illuminance to power through the model decay curve.
type Controller struct {
	client *Client

	mu sync.Mutex

	bundle *domain.DeviceBundle
	loc    *time.Location

	hoursLit float64
	fault    bool

	lastTick time.Time
	lastOn   bool
	haveLast bool
	lastOut  schedule.Output
	powerW   float64

	transitions   []Transition
	sensorLatched map[string]bool
	tlCache       map[string]*schedule.DayTimeline
}

// NewController wraps a client.
func NewController(c *Client) *Controller {
	return &Controller{
		client:        c,
		sensorLatched: map[string]bool{},
		tlCache:       map[string]*schedule.DayTimeline{},
	}
}

// Client exposes the underlying client (for reporting).
func (c *Controller) Client() *Client { return c.client }

// Sync pulls a new bundle and drops cached day timelines.
func (c *Controller) Sync(ctx context.Context, weekStart string) (*domain.DeviceBundle, error) {
	return c.SyncAt(ctx, weekStart, time.Now())
}

// SyncAt syncs with an explicit resolution instant (virtual-clock harness).
func (c *Controller) SyncAt(ctx context.Context, weekStart string, at time.Time) (*domain.DeviceBundle, error) {
	b, err := c.client.SyncAt(ctx, weekStart, at)
	if err != nil {
		// Keep running on the last cached bundle (offline autonomy).
		return c.client.Bundle(), err
	}
	c.mu.Lock()
	c.bundle = b
	if b != nil {
		c.loc = schedule.Location(b.Timezone)
	}
	c.tlCache = map[string]*schedule.DayTimeline{}
	c.sensorLatched = map[string]bool{}
	c.mu.Unlock()
	return b, nil
}

// Bundle returns the active bundle.
func (c *Controller) Bundle() *domain.DeviceBundle {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.bundle != nil {
		return c.bundle
	}
	return c.client.Bundle()
}

// SetFault injects/clears the controller's own hardware fault state.
func (c *Controller) SetFault(f bool) {
	c.mu.Lock()
	c.fault = f
	c.mu.Unlock()
}

// Fault returns the current fault flag.
func (c *Controller) Fault() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fault
}

// ResetMeter zeroes the cumulative hour meter (after luminaire replacement).
func (c *Controller) ResetMeter() {
	c.mu.Lock()
	c.hoursLit = 0
	c.mu.Unlock()
}

// SetHours initializes the cumulative hour meter (used by the harness to
// start a simulated controller at the lamp's generated runtime age).
func (c *Controller) SetHours(h float64) {
	c.mu.Lock()
	c.hoursLit = h
	c.mu.Unlock()
}

// HoursLit returns the device-meter cumulative hours.
func (c *Controller) HoursLit() float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hoursLit
}

// PowerW returns the last computed power.
func (c *Controller) PowerW() float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.powerW
}

// LastOutput returns the last evaluated output.
func (c *Controller) LastOutput() schedule.Output {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastOut
}

// Transitions returns a copy of the local switch log.
func (c *Controller) Transitions() []Transition {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Transition, len(c.transitions))
	copy(out, c.transitions)
	return out
}

// Status builds a status report from the controller's current state.
func (c *Controller) Status(at time.Time, sensorLux *float64) domain.DeviceStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	return domain.DeviceStatus{
		LampID:    c.client.LampID,
		At:        at,
		On:        c.lastOut.On,
		TargetLux: c.lastOut.Lux,
		PowerW:    c.powerW,
		HoursLit:  c.hoursLit,
		Fault:     c.fault,
		SensorLux: sensorLux,
	}
}

func localMinute(t time.Time, loc *time.Location) float64 {
	lt := t.In(loc)
	return float64(lt.Hour()*60+lt.Minute()) + float64(lt.Second())/60.0
}

// DayTimeline builds (and caches) the resolved base timeline for dateStr from
// the active bundle.
func (c *Controller) DayTimeline(dateStr string) *schedule.DayTimeline {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dayTimelineLocked(dateStr)
}

func (c *Controller) dayTimelineLocked(dateStr string) *schedule.DayTimeline {
	if tl, ok := c.tlCache[dateStr]; ok {
		return tl
	}
	b := c.bundle
	if b == nil {
		b = c.client.Bundle()
	}
	if b == nil {
		return nil
	}
	loc := c.loc
	if loc == nil {
		loc = schedule.Location(b.Timezone)
		c.loc = loc
	}
	day, err := time.ParseInLocation("2006-01-02", dateStr, loc)
	if err != nil {
		day = time.Now().In(loc)
		dateStr = day.Format("2006-01-02")
	}
	tl := schedule.BuildTimeline(day, b.Coord, b.Timezone, b.Program, b.Holidays, b.Holiday)
	c.tlCache[dateStr] = tl
	return tl
}

// Tick evaluates the controller at time t. lux is the current ambient sensor
// reading (nil when the lamp has no sensor / no reading). The caller drives
// ticks at the simulation or real sampling cadence; hour accumulation uses
// the elapsed time between ticks.
func (c *Controller) Tick(t time.Time, lux *float64) schedule.Output {
	c.mu.Lock()
	defer c.mu.Unlock()

	b := c.bundle
	if b == nil {
		b = c.client.Bundle()
	}
	if b == nil {
		return schedule.Output{Source: "no_bundle"}
	}
	loc := c.loc
	if loc == nil {
		loc = schedule.Location(b.Timezone)
		c.loc = loc
	}
	lt := t.In(loc)
	dateStr := lt.Format("2006-01-02")
	min := localMinute(t, loc)
	tl := c.dayTimelineLocked(dateStr)

	offForced := false
	if b.OffPlanPolicy != nil && b.OffPlanPolicy.Enabled && b.OffPlan != nil {
		offForced = offplan.IsOffTonight(b.OffPlan, dateStr, b.LampID)
	}
	var ovDate []domain.OverlayRange
	for _, ov := range b.Overlays {
		if ov.Date == dateStr {
			ovDate = append(ovDate, ov)
		}
	}

	out := schedule.Evaluate(tl, schedule.EvalInput{
		Min:       min,
		OffForced: offForced,
		LateRole:  "late_off",
		Overlays:  ovDate,
		Faulted:   c.fault,
	})

	// Live sensor + timetable evening rule (device-side judgment).
	if !c.fault && b.Sensor != nil && b.Sensor.Enabled && b.HasSensor && lux != nil && tl != nil &&
		!tl.PolarDay && !tl.PolarNight && tl.Solar.SunsetUTC != nil {
		schedMin, evIdx := tl.EveningStart()
		earliestBefore := b.Sensor.EarliestBeforeSunsetMin
		if earliestBefore <= 0 {
			earliestBefore = 30
		}
		earliest := tl.SunsetLocalMin - float64(earliestBefore)
		if min >= earliest && *lux <= b.Sensor.LuxThreshold {
			c.sensorLatched[dateStr] = true
		}
		if c.sensorLatched[dateStr] && out.Source == "program" && min < schedMin && evIdx >= 0 {
			es := &tl.Segments[evIdx]
			// Sensor advanced the evening turn-on: take the evening
			// segment's target value for the early interval.
			out = schedule.Output{
				On: es.On, Lux: es.Lux, SegmentID: es.ID, SegmentLabel: es.Label,
				Source: "sensor",
			}
		}
	}

	// Meter hours accrue over the elapsed tick interval while output is on.
	if !c.lastTick.IsZero() {
		dt := t.Sub(c.lastTick).Hours()
		if dt > 0 && dt < 1 { // guard against long gaps / clock jumps
			if out.On {
				c.hoursLit += dt
			}
		} else if dt >= 1 && dt <= 24 {
			// Coarse catch-up (e.g. resumed loop): count the whole interval.
			if out.On {
				c.hoursLit += dt
			}
		}
	}
	c.lastTick = t

	// Power conversion through the model decay curve.
	if out.On && out.Lux > 0 {
		pw, _, _ := decay.PowerForLux(b.Model, c.hoursLit, out.Lux)
		c.powerW = pw
	} else {
		c.powerW = 0
	}
	c.lastOut = out

	// Transition log (on/off edges only).
	if c.haveLast && out.On != c.lastOn {
		c.transitions = append(c.transitions, Transition{
			Date: dateStr, Minute: min, Clock: astro.ClockShort(min),
			From: c.lastOn, To: out.On, Source: out.Source, Lux: out.Lux, At: t,
		})
	}
	c.lastOn = out.On
	c.haveLast = true
	return out
}

// ExpectedEveningTick returns the server-shared prediction for this lamp's
// date from a full sample series (used by the harness to verify switch times).
func (c *Controller) ExpectedEveningPrediction(dateStr string, samples []domain.LuxSample) *schedule.SensorPrediction {
	c.mu.Lock()
	b := c.bundle
	c.mu.Unlock()
	if b == nil {
		return nil
	}
	loc := schedule.Location(b.Timezone)
	day, err := time.ParseInLocation("2006-01-02", dateStr, loc)
	if err != nil {
		return nil
	}
	tl := schedule.BuildTimeline(day, b.Coord, b.Timezone, b.Program, b.Holidays, b.Holiday)
	p := schedule.PredictEveningOn(tl, b.Sensor, b.HasSensor, samples)
	return &p
}
