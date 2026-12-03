// Package server exposes the configuration center over HTTP: the web inspector
// UI, the JSON API used by the page and the device-client endpoints.
package server

import (
	"embed"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"streetlight/internal/domain"
	"streetlight/internal/engine"
	"streetlight/internal/offplan"
)

//go:embed web/index.html
var webFS embed.FS

// Server bundles the engine and HTTP handler.
type Server struct {
	Eng *engine.Engine
}

// New creates a Server.
func New(eng *engine.Engine) *Server { return &Server{Eng: eng} }

// Handler returns the routed http.Handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", s.handleIndex)
	mux.HandleFunc("GET /api/world", s.handleWorld)
	mux.HandleFunc("GET /api/lights/{id}/trace", s.handleTrace)
	mux.HandleFunc("GET /api/roads/{id}/offplan", s.handleOffPlan)
	mux.HandleFunc("GET /api/astro", s.handleAstro)

	mux.HandleFunc("GET /api/device/{id}/bundle", s.handleBundle)
	mux.HandleFunc("POST /api/device/{id}/status", s.handleStatus)
	mux.HandleFunc("POST /api/device/{id}/sensor", s.handleSensor)

	mux.HandleFunc("POST /api/admin/fault", s.handleAdminFault)
	mux.HandleFunc("POST /api/admin/replace", s.handleAdminReplace)

	return logging(mux)
}

func logging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if strings.HasPrefix(r.URL.Path, "/api/") {
			log.Printf("%s %s %s", r.Method, r.URL.Path, time.Since(start).Round(time.Millisecond))
		}
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		// SPA-ish fallback: only the embedded index exists.
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeErr(w, http.StatusNotFound, "not found")
			return
		}
	}
	b, err := webFS.ReadFile("web/index.html")
	if err != nil {
		writeErr(w, 500, "ui missing: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(b)
}

func (s *Server) handleWorld(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.Eng.World())
}

func (s *Server) handleTrace(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	date := r.URL.Query().Get("date")
	if date == "" {
		date = time.Now().Format("2006-01-02")
	}
	at := time.Now()
	if q := r.URL.Query().Get("at"); q != "" {
		if t, err := time.Parse(time.RFC3339, q); err == nil {
			at = t
		}
	}
	tr, err := s.Eng.BuildTrace(id, date, at)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, 200, tr)
}

func (s *Server) handleOffPlan(w http.ResponseWriter, r *http.Request) {
	roadID := r.PathValue("id")
	road := s.Eng.GetRoad(roadID)
	if road == nil {
		writeErr(w, 404, "road not found")
		return
	}
	week := r.URL.Query().Get("week")
	if week == "" {
		date := r.URL.Query().Get("date")
		if date == "" {
			date = time.Now().Format("2006-01-02")
		}
		plan := s.Eng.PlanForDate(roadID, date)
		maxConsec := 2
		if rc, err := s.Eng.Resolve(road.PoleIDs[0], time.Now()); err == nil && rc.OffPlan != nil {
			maxConsec = rc.OffPlan.MaxConsecutiveOff
			if maxConsec == 0 {
				maxConsec = 2
			}
		}
		validation := offplan.Validate(road, plan, maxConsec, true)
		strips := map[string][]offplan.PoleState{}
		for _, n := range plan.Nights {
			strips[n.Date] = offplan.PoleStrip(road, plan, n.Date)
		}
		writeJSON(w, 200, map[string]any{"plan": plan, "validation": validation, "strips": strips})
		return
	}
	ws, err := time.Parse("2006-01-02", week)
	if err != nil {
		writeErr(w, 400, "bad week (want YYYY-MM-DD Monday)")
		return
	}
	plan := s.Eng.GetPlan(roadID, ws)
	validation := offplan.Validate(road, plan, 2, true)
	strips := map[string][]offplan.PoleState{}
	for _, n := range plan.Nights {
		strips[n.Date] = offplan.PoleStrip(road, plan, n.Date)
	}
	writeJSON(w, 200, map[string]any{"plan": plan, "validation": validation, "strips": strips})
}

func (s *Server) handleAstro(w http.ResponseWriter, r *http.Request) {
	lat, lon, date, ok := parseCoordDate(r)
	if !ok {
		writeErr(w, 400, "need lat, lon, date=YYYY-MM-DD")
		return
	}
	y, m, d := parseDateParts(date)
	ev := astroEvents(y, m, d, lat, lon)
	writeJSON(w, 200, ev)
}

func (s *Server) handleBundle(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	week := r.URL.Query().Get("week")
	if week == "" {
		now := time.Now()
		monday := now.AddDate(0, 0, -int((now.Weekday()+6)%7))
		week = monday.Format("2006-01-02")
	}
	at := time.Now()
	if q := r.URL.Query().Get("at"); q != "" {
		if t, err := time.Parse(time.RFC3339, q); err == nil {
			at = t
		}
	}
	b, err := s.Eng.BuildBundle(id, week, at)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	writeJSON(w, 200, b)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var st domain.DeviceStatus
	if err := json.NewDecoder(r.Body).Decode(&st); err != nil {
		writeErr(w, 400, "bad status: "+err.Error())
		return
	}
	st.LampID = id
	if st.At.IsZero() {
		st.At = time.Now()
	}
	s.Eng.ReportStatus(st)
	writeJSON(w, 200, map[string]any{"ok": true})
}

type sensorReport struct {
	Samples []domain.LuxSample `json:"samples"`
}

func (s *Server) handleSensor(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var rep sensorReport
	if err := json.NewDecoder(r.Body).Decode(&rep); err != nil {
		writeErr(w, 400, "bad sensor report: "+err.Error())
		return
	}
	for i := range rep.Samples {
		if rep.Samples[i].T.IsZero() {
			rep.Samples[i].T = time.Now()
		}
	}
	s.Eng.AddSensorSamples(id, rep.Samples)
	writeJSON(w, 200, map[string]any{"ok": true, "n": len(rep.Samples)})
}

type faultReq struct {
	LampID string `json:"lamp_id"`
	Fault  bool   `json:"fault"`
}

func (s *Server) handleAdminFault(w http.ResponseWriter, r *http.Request) {
	var req faultReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := s.Eng.SetFault(req.LampID, req.Fault, time.Now()); err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

type replaceReq struct {
	LampID  string `json:"lamp_id"`
	ModelID string `json:"model_id"`
}

func (s *Server) handleAdminReplace(w http.ResponseWriter, r *http.Request) {
	var req replaceReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if req.ModelID == "" {
		writeErr(w, 400, "model_id required")
		return
	}
	if err := s.Eng.ReplaceLamp(req.LampID, req.ModelID, time.Now()); err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
