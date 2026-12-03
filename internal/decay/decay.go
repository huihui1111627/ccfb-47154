// Package decay converts a target road illuminance (lux) into the power a
// luminaire must draw given its model's lumen-depreciation curve and its
// cumulative lit hours. The same pure functions are used by the server (to
// report actual power) and by the device client library/controller (to drive
// the simulated controller), guaranteeing identical numbers.
package decay

import (
	"math"
	"sort"

	"streetlight/internal/domain"
)

// Retention returns the fraction of new-luminaire flux remaining after
// hoursLit cumulative hours, using piecewise-linear interpolation over the
// model's decay points. Hours beyond the last point use the last retention;
// hours before the first use the first retention (normally 1.0 at 0).
func Retention(m domain.LampModel, hoursLit float64) float64 {
	pts := m.Decay
	if len(pts) == 0 {
		return 1
	}
	if hoursLit <= pts[0].Hours {
		return pts[0].Retention
	}
	for i := 0; i < len(pts)-1; i++ {
		a, b := pts[i], pts[i+1]
		if hoursLit >= a.Hours && hoursLit <= b.Hours {
			if b.Hours == a.Hours {
				return b.Retention
			}
			f := (hoursLit - a.Hours) / (b.Hours - a.Hours)
			return a.Retention + f*(b.Retention-a.Retention)
		}
	}
	return pts[len(pts)-1].Retention
}

// PowerForLux returns the wattage needed to deliver targetLux road illuminance
// at the given age. The physical relation is
//
//	illuminance = power * LuxPerWatt(new) * retention(hours)
//
// so power = targetLux / (LuxPerWatt * retention). The result is capped at
// the model's rated power; capped=true reports that even full power cannot
// reach the target (the controller then runs at rated power and the achieved
// illuminance is lower than requested).
func PowerForLux(m domain.LampModel, hoursLit, targetLux float64) (powerW float64, capped bool, achievedLux float64) {
	if targetLux <= 0 {
		return 0, false, 0
	}
	r := Retention(m, hoursLit)
	if r <= 0 {
		r = 1e-6
	}
	if m.LuxPerWatt <= 0 {
		return 0, false, 0
	}
	needed := targetLux / (m.LuxPerWatt * r)
	if needed > m.RatedPowerW && m.RatedPowerW > 0 {
		achieved := m.RatedPowerW * m.LuxPerWatt * r
		return m.RatedPowerW, true, achieved
	}
	return needed, false, targetLux
}

// PowerAtPower returns the illuminance actually delivered at a given power and
// age (used for diagnostics/tests).
func LuxAtPower(m domain.LampModel, hoursLit, powerW float64) float64 {
	r := Retention(m, hoursLit)
	return powerW * m.LuxPerWatt * r
}

// SortDecayPoints returns a copy of decay points sorted by hours (generators
// may emit them unordered).
func SortDecayPoints(pts []domain.DecayPoint) []domain.DecayPoint {
	out := append([]domain.DecayPoint(nil), pts...)
	sort.Slice(out, func(i, j int) bool { return out[i].Hours < out[j].Hours })
	return out
}

// EnsureSaneCurve fills missing endpoints and guarantees monotonic non-increasing
// retention (a depreciation curve never improves with age).
func EnsureSaneCurve(pts []domain.DecayPoint) []domain.DecayPoint {
	out := SortDecayPoints(pts)
	if len(out) == 0 {
		return []domain.DecayPoint{{Hours: 0, Retention: 1}}
	}
	if out[0].Hours > 0 {
		out = append([]domain.DecayPoint{{Hours: 0, Retention: 1}}, out...)
	}
	for i := 1; i < len(out); i++ {
		if out[i].Retention > out[i-1].Retention {
			out[i].Retention = out[i-1].Retention
		}
		if out[i].Retention < 0 {
			out[i].Retention = 0
		}
	}
	return out
}

// RoundW is a small helper for display/JSON stability.
func RoundW(w float64) float64 { return math.Round(w*100) / 100 }
