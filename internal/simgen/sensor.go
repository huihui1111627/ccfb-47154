package simgen

import (
	"hash/fnv"
	"math"
	"math/rand"
	"strconv"
	"time"

	"streetlight/internal/astro"
	"streetlight/internal/domain"
	"streetlight/internal/schedule"
)

// SensorModel generates deterministic per-lamp-per-night ambient lux curves
// (clear vs cloudy weather) so the self-test can feed the same readings to
// the simulated controller and to the server report pipeline.
type SensorModel struct {
	params map[string]nightParams
}

type nightParams struct {
	crossMin float64
	scale    float64
	cloudy   bool
}

// NewSensorModel returns the stateless sensor model (all randomness is derived
// from lamp id + date, so results are reproducible).
func NewSensorModel() *SensorModel { return &SensorModel{params: map[string]nightParams{}} }

func seedFor(lampID, dateStr string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(lampID + "|" + dateStr))
	return int64(h.Sum64())
}

// NightParams returns the threshold-crossing minute (local, minutes after
// midnight) and curve steepness for one lamp-night.
func (s *SensorModel) NightParams(lampID, dateStr string, sunsetMin float64) (crossMin, scale float64, cloudy bool) {
	key := lampID + "|" + dateStr
	if p, ok := s.params[key]; ok {
		return p.crossMin, p.scale, p.cloudy
	}
	r := rand.New(rand.NewSource(seedFor(lampID, dateStr)))
	cloudy = r.Float64() < 0.45
	var crossRel float64
	if cloudy {
		// Cloudy: threshold crossing can be well before sunset; the device
		// clamp (sunset - earliest) still bounds the trigger.
		crossRel = -50 + r.Float64()*45 // sunset-50 .. sunset-5
	} else {
		// Clear: crossing around/after sunset -> schedule wins ("按时开").
		crossRel = 8 + r.Float64()*14 // sunset+8 .. sunset+22
	}
	crossMin = sunsetMin + crossRel
	scale = 6.5 + r.Float64()*3.0
	s.params[key] = nightParams{crossMin: crossMin, scale: scale, cloudy: cloudy}
	return crossMin, scale, cloudy
}

// LuxAt returns the ambient lux at local minute `minute` for a lamp-night.
// The parametric dusk curve is defined around the evening crossing; outside
// the evening window it returns plausible day/night baselines (the controller
// only acts on the evening condition, and reported samples only cover the
// evening window).
func (s *SensorModel) LuxAt(lampID, dateStr string, sunsetMin, minute float64) float64 {
	cross, scale, _ := s.NightParams(lampID, dateStr, sunsetMin)
	windowLo := sunsetMin - 120
	windowHi := sunsetMin + 240
	if minute < windowLo {
		// Before the dusk window: deep night in the early hours, bright day
		// after sunrise (approx 06:00).
		if minute < 360 {
			return 0.08 + float64(hash01(lampID+dateStr+"n"))/1000*0.2
		}
		return 18000 + float64(hash01(lampID+dateStr+"d"))/1000*40000
	}
	if minute > windowHi {
		return 0.05 + float64(hash01(lampID+dateStr+"m"))/1000*0.15
	}
	tau := minute - cross
	lux := 35 * math.Exp(-tau/scale)
	if lux > 90000 {
		lux = 90000
	}
	if lux < 0.05 {
		lux = 0.05
	}
	// Deterministic small sensor noise keyed by minute.
	h := fnv.New64a()
	_, _ = h.Write([]byte(lampID + "|" + dateStr + "|" + strconv.Itoa(int(math.Round(minute)))))
	n := float64(h.Sum64()%1000)/1000.0 - 0.5 // -0.5..0.5
	lux *= 1 + n*0.05
	return lux
}

func hash01(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64() % 1000
}

// EveningSamples produces one sample per minute over the evening window
// [sunset-90min, sunset+120min].
func (s *SensorModel) EveningSamples(lampID, dateStr string, loc *time.Location, sunsetMin float64) []domain.LuxSample {
	day, err := time.ParseInLocation("2006-01-02", dateStr, loc)
	if err != nil {
		return nil
	}
	start := int(math.Floor(sunsetMin - 90))
	end := int(math.Ceil(sunsetMin + 120))
	out := make([]domain.LuxSample, 0, end-start+1)
	for m := start; m <= end; m++ {
		t := day.Add(time.Duration(m) * time.Minute)
		out = append(out, domain.LuxSample{T: t, Lux: s.LuxAt(lampID, dateStr, sunsetMin, float64(m))})
	}
	return out
}

// SunsetMinFor computes the local sunset minute for a lamp on a date using the
// same astro kernel as the engine.
func SunsetMinFor(lamp domain.Lamp, dateStr string) float64 {
	loc := schedule.Location(lamp.Timezone)
	day, err := time.ParseInLocation("2006-01-02", dateStr, loc)
	if err != nil {
		return 1080
	}
	y, m, d := day.Date()
	ev := astro.SunEvents(y, m, d, lamp.Coord.Lat, lamp.Coord.Lon)
	if ev.SunsetUTC == nil {
		// Polar day/night: the sensor evening rule has no sunset anchor.
		return 1080
	}
	return astro.LocalClockMinutes(*ev.SunsetUTC, loc)
}
