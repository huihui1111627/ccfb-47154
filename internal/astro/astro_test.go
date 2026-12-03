package astro

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type ephemCase struct {
	Name            string   `json:"name"`
	Lat             float64  `json:"lat"`
	Lon             float64  `json:"lon"`
	Date            string   `json:"date"`
	UTCOffset       int      `json:"utc_offset"`
	EphemSunriseUTC *string  `json:"ephem_sunrise_utc"`
	EphemSunsetUTC  *string  `json:"ephem_sunset_utc"`
	Polar           *string  `json:"polar"` // "day" | "night" | null
}

type apiResponse struct {
	Status  string `json:"status"`
	Results struct {
		Sunrise string `json:"sunrise"`
		Sunset  string `json:"sunset"`
	} `json:"results"`
}

func parseDate(s string) (int, time.Month, int) {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return t.Year(), t.Month(), t.Day()
}

func diffSeconds(a, b time.Time) float64 { return a.Sub(b).Seconds() }

// TestAgainstEphemReference cross-checks our NOAA port against a high
// precision ephemeris (PyEphem, refraction disabled, center crossing at
// -0.833°) for 12 cases including leap day, year boundary and polar latitudes.
func TestAgainstEphemReference(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "ephem_reference.json"))
	if err != nil {
		t.Fatalf("read reference: %v", err)
	}
	var cases []ephemCase
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatalf("parse reference: %v", err)
	}
	for _, c := range cases {
		y, m, d := parseDate(c.Date)
		ev := SunEvents(y, m, d, c.Lat, c.Lon)
		t.Run(c.Name, func(t *testing.T) {
			if c.Polar != nil {
				switch *c.Polar {
				case "day":
					if !ev.PolarDay || ev.PolarNight {
						t.Fatalf("expected polar day, got day=%v night=%v rise=%v set=%v", ev.PolarDay, ev.PolarNight, ev.SunriseUTC, ev.SunsetUTC)
					}
					return
				case "night":
					if !ev.PolarNight || ev.PolarDay {
						t.Fatalf("expected polar night, got day=%v night=%v", ev.PolarDay, ev.PolarNight)
					}
					return
				}
			}
			if ev.SunriseUTC == nil || ev.SunsetUTC == nil {
				t.Fatalf("expected sunrise/sunset, got polarDay=%v polarNight=%v", ev.PolarDay, ev.PolarNight)
			}
			wantR, _ := time.Parse(time.RFC3339, *c.EphemSunriseUTC)
			wantS, _ := time.Parse(time.RFC3339, *c.EphemSunsetUTC)
			if dr := diffSeconds(*ev.SunriseUTC, wantR); abs(dr) > 90 {
				t.Errorf("sunrise ours=%s ephem=%s diff=%.0fs", ev.SunriseUTC.Format(time.RFC3339), wantR.Format(time.RFC3339), dr)
			}
			if ds := diffSeconds(*ev.SunsetUTC, wantS); abs(ds) > 90 {
				t.Errorf("sunset ours=%s ephem=%s diff=%.0fs", ev.SunsetUTC.Format(time.RFC3339), wantS.Format(time.RFC3339), ds)
			}
		})
	}
}

// TestAgainstPublishedAPI cross-checks against the published
// sunrise-sunset.org table values fetched for the same cases.
func TestAgainstPublishedAPI(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "api", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 10 {
		t.Fatalf("expected ~12 api fixtures, got %d", len(files))
	}
	for _, f := range files {
		name := filepath.Base(f)[:len(filepath.Base(f))-5]
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var resp apiResponse
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		wantR, errR := time.Parse(time.RFC3339, resp.Results.Sunrise)
		wantS, errS := time.Parse(time.RFC3339, resp.Results.Sunset)
		if errR != nil || errS != nil {
			t.Fatalf("%s: bad api times %q %q", name, resp.Results.Sunrise, resp.Results.Sunset)
		}
		// The API returns epoch-zero sentinels for polar cases.
		if wantR.Year() < 2000 || wantS.Year() < 2000 {
			continue
		}
		// Map fixture name to coords/date by reading the ephem table.
		c := lookupCase(t, name)
		y, m, d := parseDate(c.Date)
		ev := SunEvents(y, m, d, c.Lat, c.Lon)
		if ev.SunriseUTC == nil {
			t.Fatalf("%s: our implementation reports polar, API has times", name)
		}
		if dr := diffSeconds(*ev.SunriseUTC, wantR); abs(dr) > 120 {
			t.Errorf("%s sunrise ours=%s api=%s diff=%.0fs", name, ev.SunriseUTC.Format(time.RFC3339), wantR.Format(time.RFC3339), dr)
		}
		if ds := diffSeconds(*ev.SunsetUTC, wantS); abs(ds) > 120 {
			t.Errorf("%s sunset ours=%s api=%s diff=%.0fs", name, ev.SunsetUTC.Format(time.RFC3339), wantS.Format(time.RFC3339), ds)
		}
	}
}

func lookupCase(t *testing.T, name string) ephemCase {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "ephem_reference.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []ephemCase
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no reference case named %s", name)
	return ephemCase{}
}

func abs(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

var locShanghai = time.FixedZone("CST", 8*3600)

// TestBeijingWinterKnownValue pins the Beijing 2026-12-04 event to the
// independently computed NOAA value (also within 30s of both references).
func TestBeijingWinterKnownValue(t *testing.T) {
	ev := SunEvents(2026, time.December, 4, 39.9042, 116.4074)
	if ev.PolarDay || ev.PolarNight {
		t.Fatal("Beijing must not be polar")
	}
	wantR := time.Date(2026, 12, 3, 23, 19, 42, 0, time.UTC)
	wantS := time.Date(2026, 12, 4, 8, 49, 25, 0, time.UTC)
	if d := diffSeconds(*ev.SunriseUTC, wantR); abs(d) > 5 {
		t.Errorf("sunrise drift %.1fs", d)
	}
	if d := diffSeconds(*ev.SunsetUTC, wantS); abs(d) > 5 {
		t.Errorf("sunset drift %.1fs", d)
	}
	// Local Beijing clock: sunrise ~07:19, sunset ~16:49 (seconds vary by <1s).
	if got := ClockString(LocalClockMinutes(*ev.SunriseUTC, locShanghai)); got[:5] != "07:19" {
		t.Errorf("local sunrise clock = %s", got)
	}
	if got := ClockString(LocalClockMinutes(*ev.SunsetUTC, locShanghai)); got[:5] != "16:49" {
		t.Errorf("local sunset clock = %s", got)
	}
}
