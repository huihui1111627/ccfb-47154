// Package astro computes sunrise/sunset and solar events for a given date and
// coordinate using the NOAA solar-position algorithm (the same family of
// formulas used by the published sunrise-sunset tables).
//
// The date arguments are the calendar date of the *local day* the schedule is
// for. Internally the calculation is anchored at UTC midnight of that date
// (the convention used by the published reference data we cross-check against):
// for China (UTC+8) the morning sunrise instant falls on the previous UTC day
// and is represented by a negative minute offset.
//
// Extreme latitudes are handled explicitly: when the Sun does not cross the
// -0.833° horizon zenith, PolarDay (sun never sets) or PolarNight (sun never
// rises) is reported instead of a fabricated time.
package astro

import (
	"math"
	"time"
)

const (
	// ZenithOfficial is the NOAA official zenith angle for sunrise/sunset:
	// 90° + 0.833° (0.566° atmospheric refraction + ~0.267° solar radius).
	ZenithOfficial = 90.833
	// J2000 Julian day.
	j2000JD = 2451545.0
	// unixToJD converts Unix seconds to Julian day.
	unixToJD = 2440587.5
)

// Events is the set of solar events for one local date at one coordinate.
type Events struct {
	Year        int
	Month       time.Month
	Day         int
	Lat         float64
	Lon         float64
	// SunriseUTC / SunsetUTC are nil when the Sun does not rise/set that day.
	SunriseUTC *time.Time
	SunsetUTC  *time.Time
	// SolarNoonUTC is the instant the Sun crosses the local meridian.
	SolarNoonUTC time.Time
	// SunriseMin / SunsetMin are minutes after the anchor date's UTC midnight;
	// sunrise may be negative (event on the previous UTC day).
	SunriseMin float64
	SunsetMin  float64
	NoonMin    float64
	// PolarDay means the Sun stays above the horizon all day (midnight sun).
	PolarDay bool
	// PolarNight means the Sun stays below the horizon all day (polar night).
	PolarNight bool
	// DeclinationDeg is the solar declination at the calculation epoch.
	DeclinationDeg float64
	// EquationOfTimeMin is the equation of time in minutes.
	EquationOfTimeMin float64
}

func rad(deg float64) float64 { return deg * math.Pi / 180 }
func deg(r float64) float64   { return r * 180 / math.Pi }

func clamp(x, lo, hi float64) float64 {
	if x < lo {
		return lo
	}
	if x > hi {
		return hi
	}
	return x
}

// SunEvents computes the solar events for the given calendar date and
// latitude/longitude (degrees; east longitude positive).
func SunEvents(year int, month time.Month, day int, lat, lon float64) Events {
	noonUTC := time.Date(year, month, day, 12, 0, 0, 0, time.UTC)
	jd := float64(noonUTC.Unix()) / 86400.0 + unixToJD
	T := (jd - j2000JD) / 36525.0

	// Geometric mean longitude of the Sun (degrees).
	L0 := math.Mod(280.46646+T*(36000.76983+0.0003032*T), 360)
	if L0 < 0 {
		L0 += 360
	}
	// Geometric mean anomaly (radians).
	M := rad(357.52911 + T*(35999.05029-0.0001537*T))
	// Eccentricity of Earth's orbit.
	e := 0.016708634 - T*(0.000042037+0.0000001267*T)
	// Equation of center.
	C := math.Sin(M)*(1.914602-0.004817*T-0.000014*T*T) +
		math.Sin(2*M)*(0.019993-0.000101*T) +
		math.Sin(3*M)*0.000289
	// True longitude.
	trueLon := L0 + C
	// Longitude of the Moon's ascending node (for nutation/aberration).
	omega := rad(125.04 - 1934.136*T)
	// Apparent longitude.
	lambda := rad(trueLon - 0.00569 - 0.00478*math.Sin(omega))

	// Mean obliquity of the ecliptic.
	sec := 21.448 - T*(46.815+T*(0.00059-0.001813*T))
	eps0 := 23 + (26+sec/60.0)/60.0
	// True obliquity.
	eps := rad(eps0 + 0.00256*math.Cos(omega))

	decl := deg(math.Asin(math.Sin(eps) * math.Sin(lambda)))

	// Equation of time (minutes), NOAA expression.
	y := math.Tan(eps / 2)
	y2 := y * y
	L0r := rad(L0)
	eqTime := 4 * deg(y2*math.Sin(2*L0r) -
		2*e*math.Sin(M) +
		4*e*y2*math.Sin(M)*math.Cos(2*L0r) -
		0.5*y2*y2*math.Sin(4*L0r) -
		1.25*e*e*math.Sin(2*M))

	// Solar noon as minutes after UTC midnight of the anchor date.
	noonMin := 720.0 - 4.0*lon - eqTime

	ev := Events{
		Year:              year,
		Month:             month,
		Day:               day,
		Lat:               lat,
		Lon:               lon,
		NoonMin:           noonMin,
		SolarNoonUTC:      time.Date(year, month, day, 0, 0, 0, 0, time.UTC).Add(time.Duration(noonMin * float64(time.Minute))),
		DeclinationDeg:    decl,
		EquationOfTimeMin: eqTime,
	}

	cosH := (math.Cos(rad(ZenithOfficial)) - math.Sin(rad(lat))*math.Sin(rad(decl))) /
		(math.Cos(rad(lat)) * math.Cos(rad(decl)))

	switch {
	case cosH > 1:
		// The Sun never reaches the sunrise zenith: polar night.
		ev.PolarNight = true
	case cosH < -1:
		// The Sun never drops to the sunset zenith: polar day.
		ev.PolarDay = true
	default:
		H := deg(math.Acos(clamp(cosH, -1, 1)))
		ev.SunriseMin = noonMin - 4*H
		ev.SunsetMin = noonMin + 4*H
		base := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
		r := base.Add(time.Duration(ev.SunriseMin * float64(time.Minute)))
		s := base.Add(time.Duration(ev.SunsetMin * float64(time.Minute)))
		ev.SunriseUTC = &r
		ev.SunsetUTC = &s
	}
	return ev
}

// SunEventsAt is a convenience wrapper taking a time.Time date (its calendar
// date in the supplied location is used; pass nil location for UTC date).
func SunEventsAt(date time.Time, lat, lon float64) Events {
	return SunEvents(date.Year(), date.Month(), date.Day(), lat, lon)
}

// LocalClockMinutes converts a UTC instant to minutes after midnight in loc.
func LocalClockMinutes(t time.Time, loc *time.Location) float64 {
	if loc == nil {
		loc = time.UTC
	}
	lt := t.In(loc)
	return float64(lt.Hour()*60+lt.Minute()) + float64(lt.Second())/60.0 + float64(lt.Nanosecond())/1e9/60.0
}

// ClockString formats minutes-after-midnight (fractional allowed) as HH:MM:SS.
// A boundary exactly at end-of-day is rendered 24:00:00.
func ClockString(min float64) string {
	if math.Abs(min-1440) < 1e-6 {
		return "24:00:00"
	}
	min = math.Mod(min, 1440)
	if min < 0 {
		min += 1440
	}
	totalSec := int(math.Round(min * 60))
	h := totalSec / 3600
	m := (totalSec % 3600) / 60
	s := totalSec % 60
	return format2(h) + ":" + format2(m) + ":" + format2(s)
}

// ClockShort formats minutes-after-midnight as HH:MM.
func ClockShort(min float64) string {
	min = math.Mod(min, 1440)
	if min < 0 {
		min += 1440
	}
	totalMin := int(math.Round(min))
	h := totalMin / 60
	m := totalMin % 60
	return format2(h) + ":" + format2(m)
}

func format2(v int) string {
	if v < 10 {
		return "0" + itoa(v)
	}
	return itoa(v)
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var b [20]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
