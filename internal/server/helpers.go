package server

import (
	"net/http"
	"strconv"
	"time"

	"streetlight/internal/astro"
)

func parseCoordDate(r *http.Request) (lat, lon float64, date string, ok bool) {
	q := r.URL.Query()
	lat, err1 := strconv.ParseFloat(q.Get("lat"), 64)
	lon, err2 := strconv.ParseFloat(q.Get("lon"), 64)
	date = q.Get("date")
	if err1 != nil || err2 != nil || date == "" {
		return 0, 0, "", false
	}
	if _, err := time.Parse("2006-01-02", date); err != nil {
		return 0, 0, "", false
	}
	return lat, lon, date, true
}

func parseDateParts(date string) (int, time.Month, int) {
	t, _ := time.Parse("2006-01-02", date)
	return t.Year(), t.Month(), t.Day()
}

func astroEvents(y int, m time.Month, d int, lat, lon float64) astro.Events {
	return astro.SunEvents(y, m, d, lat, lon)
}
