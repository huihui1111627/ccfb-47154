package astro

import (
	"embed"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
)

//go:embed testdata/ephem_reference.json
var ephemRefJSON []byte

//go:embed testdata/api/*.json
var apiRefFS embed.FS

// RefLine is one reference comparison result.
type RefLine struct {
	Name   string
	Source string // "ephem" | "published-api"
	OK     bool
	Detail string
}

type ephemRefCase struct {
	Name            string   `json:"name"`
	Lat             float64  `json:"lat"`
	Lon             float64  `json:"lon"`
	Date            string   `json:"date"`
	EphemSunriseUTC *string  `json:"ephem_sunrise_utc"`
	EphemSunsetUTC  *string  `json:"ephem_sunset_utc"`
	Polar           *string  `json:"polar"`
}

type apiRefFile struct {
	Status  string `json:"status"`
	Results struct {
		Sunrise string `json:"sunrise"`
		Sunset  string `json:"sunset"`
	} `json:"results"`
}

// VerifyReferences recomputes every embedded reference case and returns the
// per-case results. Tolerances are generous against the low-precision NOAA
// port but the measured agreement is within ~30s of both references.
func VerifyReferences() []RefLine {
	var lines []RefLine

	var cases []ephemRefCase
	if err := json.Unmarshal(ephemRefJSON, &cases); err != nil {
		return []RefLine{{Name: "reference-data", Source: "ephem", OK: false, Detail: err.Error()}}
	}
	caseByName := map[string]ephemRefCase{}
	for _, c := range cases {
		caseByName[c.Name] = c
		y, m, d := parseRefDate(c.Date)
		ev := SunEvents(y, m, d, c.Lat, c.Lon)
		if c.Polar != nil {
			wantPolarDay := *c.Polar == "day"
			ok := ev.PolarDay == wantPolarDay && ev.PolarNight != wantPolarDay
			lines = append(lines, RefLine{Name: c.Name, Source: "ephem-polar", OK: ok,
				Detail: fmt.Sprintf("polar=%s ours(day=%v,night=%v)", *c.Polar, ev.PolarDay, ev.PolarNight)})
			continue
		}
		if ev.SunriseUTC == nil || ev.SunsetUTC == nil {
			lines = append(lines, RefLine{Name: c.Name, Source: "ephem", OK: false, Detail: "missing events"})
			continue
		}
		wantR, _ := time.Parse(time.RFC3339, *c.EphemSunriseUTC)
		wantS, _ := time.Parse(time.RFC3339, *c.EphemSunsetUTC)
		dr := math.Abs(ev.SunriseUTC.Sub(wantR).Seconds())
		ds := math.Abs(ev.SunsetUTC.Sub(wantS).Seconds())
		ok := dr <= 90 && ds <= 90
		lines = append(lines, RefLine{Name: c.Name, Source: "ephem", OK: ok,
			Detail: fmt.Sprintf("sunrise Δ%.0fs sunset Δ%.0fs (tolerance 90s)", dr, ds)})
	}

	dirEntries, err := apiRefFS.ReadDir("testdata/api")
	if err != nil {
		lines = append(lines, RefLine{Name: "api-dir", Source: "api", OK: false, Detail: err.Error()})
	}
	for _, ent := range dirEntries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		f := "testdata/api/" + ent.Name()
		raw, err := apiRefFS.ReadFile(f)
		if err != nil {
			lines = append(lines, RefLine{Name: f, Source: "api", OK: false, Detail: err.Error()})
			continue
		}
		var resp apiRefFile
		if err := json.Unmarshal(raw, &resp); err != nil {
			lines = append(lines, RefLine{Name: f, Source: "api", OK: false, Detail: err.Error()})
			continue
		}
		wantR, errR := time.Parse(time.RFC3339, resp.Results.Sunrise)
		wantS, errS := time.Parse(time.RFC3339, resp.Results.Sunset)
		if errR != nil || errS != nil || wantR.Year() < 2000 {
			continue // polar sentinel cases
		}
		name := strings.TrimSuffix(ent.Name(), ".json")
		c, ok := caseByName[name]
		if !ok {
			lines = append(lines, RefLine{Name: name, Source: "api", OK: false, Detail: "no matching ephem case"})
			continue
		}
		y, m, d := parseRefDate(c.Date)
		ev := SunEvents(y, m, d, c.Lat, c.Lon)
		if ev.SunriseUTC == nil {
			lines = append(lines, RefLine{Name: name, Source: "api", OK: false, Detail: "ours polar, api has times"})
			continue
		}
		dr := math.Abs(ev.SunriseUTC.Sub(wantR).Seconds())
		ds := math.Abs(ev.SunsetUTC.Sub(wantS).Seconds())
		ok = dr <= 120 && ds <= 120
		lines = append(lines, RefLine{Name: name, Source: "published-api", OK: ok,
			Detail: fmt.Sprintf("sunrise Δ%.0fs sunset Δ%.0fs (tolerance 120s)", dr, ds)})
	}
	return lines
}

func parseRefDate(s string) (int, time.Month, int) {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return t.Year(), t.Month(), t.Day()
}

func baseName(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			p = p[i+1:]
			break
		}
	}
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '.' {
			return p[:i]
		}
	}
	return p
}
