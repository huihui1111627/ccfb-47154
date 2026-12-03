package decay

import (
	"math"
	"testing"

	"streetlight/internal/domain"
)

func testModel() domain.LampModel {
	return domain.LampModel{
		ID:          "T",
		RatedPowerW: 100,
		LuxPerWatt:  0.5, // new lamp: 0.5 lux per watt
		Decay: []domain.DecayPoint{
			{Hours: 0, Retention: 1},
			{Hours: 10000, Retention: 0.8},
			{Hours: 20000, Retention: 0.6},
		},
	}
}

func TestRetentionInterpolation(t *testing.T) {
	m := testModel()
	cases := []struct {
		h    float64
		want float64
	}{
		{0, 1},
		{5000, 0.9},    // midpoint of 1.0 -> 0.8
		{10000, 0.8},
		{15000, 0.7},   // midpoint of 0.8 -> 0.6
		{20000, 0.6},
		{99999, 0.6},   // beyond last: last value
		{-10, 1},       // before first: first value
	}
	for _, c := range cases {
		got := Retention(m, c.h)
		if math.Abs(got-c.want) > 1e-9 {
			t.Errorf("Retention(%v)=%v want %v", c.h, got, c.want)
		}
	}
}

func TestPowerForLux(t *testing.T) {
	m := testModel()
	// New lamp: 30 lux / (0.5 * 1.0) = 60 W.
	pw, capped, ach := PowerForLux(m, 0, 30)
	if math.Abs(pw-60) > 1e-9 || capped || math.Abs(ach-30) > 1e-9 {
		t.Fatalf("new lamp: pw=%v capped=%v ach=%v", pw, capped, ach)
	}
	// Aged 10000h, retention 0.8: 30 / (0.5*0.8) = 75 W.
	pw, capped, _ = PowerForLux(m, 10000, 30)
	if math.Abs(pw-75) > 1e-9 || capped {
		t.Fatalf("aged lamp pw=%v capped=%v want 75", pw, capped)
	}
	// Old lamp at 20000h r=0.6: needed 100 W == rated -> exactly at cap.
	pw, capped, ach = PowerForLux(m, 20000, 30)
	if math.Abs(pw-100) > 1e-9 || capped { // needed == rated, no cap flag
		t.Fatalf("at rated pw=%v capped=%v", pw, capped)
	}
	if math.Abs(ach-30) > 1e-9 {
		t.Fatalf("achieved lux at rated = %v want 30", ach)
	}
	// Target beyond rated capability: 40 lux at r=0.6 -> needed 133.3 > 100.
	pw, capped, ach = PowerForLux(m, 20000, 40)
	if !capped || math.Abs(pw-100) > 1e-9 {
		t.Fatalf("over-target: pw=%v capped=%v", pw, capped)
	}
	// Achieved at cap = 100 * 0.5 * 0.6 = 30 lux.
	if math.Abs(ach-30) > 1e-9 {
		t.Fatalf("capped achieved=%v want 30", ach)
	}
	// Off target -> 0 power.
	if pw, _, _ := PowerForLux(m, 0, 0); pw != 0 {
		t.Fatalf("zero lux should map to zero power, got %v", pw)
	}
}

func TestEnsureSaneCurveMonotonic(t *testing.T) {
	pts := []domain.DecayPoint{{Hours: 1000, Retention: 0.9}, {Hours: 0, Retention: 1}, {Hours: 2000, Retention: 0.95}}
	out := EnsureSaneCurve(pts)
	for i := 1; i < len(out); i++ {
		if out[i].Retention > out[i-1].Retention+1e-12 {
			t.Fatalf("curve not monotonic: %+v", out)
		}
		if out[i].Hours < out[i-1].Hours {
			t.Fatalf("hours not sorted: %+v", out)
		}
	}
}
