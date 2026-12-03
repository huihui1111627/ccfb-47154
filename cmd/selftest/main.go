// Command selftest runs the full deterministic acceptance scenario for the
// street-light configuration center:
//
//   - fixed-seed generation of models, yearly tables, sensor lamps and a rich
//     layered configuration world;
//   - random config publishes, lamp replacements, faults/repairs (including
//     adjacent fault clusters), pole/crosswalk topology changes and a network
//     outage window;
//   - minute-by-minute simulated controllers driven through the real device
//     client library over loopback HTTP;
//   - every lamp's final value compared against an independent from-scratch
//     oracle; device switch moments compared with server boundaries;
//   - sunrise/sunset compared with embedded observatory/ephemeris references;
//   - off-plan constraints and device-vs-server power equality verified;
//   - the HTTP trace API and the last-received bundle checked for every lamp.
//
// It prints a structured report and exits non-zero on the first failure batch.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"streetlight/internal/astro"
	"streetlight/internal/decay"
	"streetlight/internal/deviceclient"
	"streetlight/internal/domain"
	"streetlight/internal/engine"
	"streetlight/internal/offplan"
	"streetlight/internal/schedule"
	"streetlight/internal/server"
	"streetlight/internal/simgen"
)

const cstOffset = 8 * 3600

type syncScope struct{ kind, ref string } // kind: all | road | one | none

type scenarioEvent struct {
	at      time.Time
	label   string
	apply   func(r *Runner) syncScope
}

type Runner struct {
	built   *simgen.Built
	eng     *engine.Engine
	srv     *httptest.Server
	baseURL string
	sm      *simgen.SensorModel
	oracle  *Oracle
	evRng   *rand.Rand

	clients    map[string]*deviceclient.Client
	ctrls      map[string]*deviceclient.Controller
	allIDs     []string
	sunsetCache map[string]float64

	events     []scenarioEvent
	eventIndex map[string][]int

	failures []string
	checks   int
	passN    int
	posts    int
	samples  int

	cst *time.Location
}

func main() {
	r := &Runner{
		clients: map[string]*deviceclient.Client{},
		ctrls:   map[string]*deviceclient.Controller{},
		sunsetCache: map[string]float64{},
		eventIndex: map[string][]int{},
		cst:        time.FixedZone("CST", cstOffset),
	}
	if err := r.run(); err != nil {
		fmt.Println("\n========================================")
		fmt.Println("SELFTEST FATAL:", err)
		os.Exit(1)
	}
	if len(r.failures) > 0 {
		fmt.Printf("\n❌ SELFTEST FAILED: %d mismatch(es), %d checks passed\n", len(r.failures), r.checks)
		if f, err := os.Create("/tmp/selftest_failures.txt"); err == nil {
			for _, fmsg := range r.failures {
				fmt.Fprintln(f, fmsg)
			}
			f.Close()
			fmt.Println("full failure list written to /tmp/selftest_failures.txt")
		}
		for i, fmsg := range r.failures {
			if i >= 60 {
				fmt.Printf("  ... and %d more (see /tmp/selftest_failures.txt)\n", len(r.failures)-60)
				break
			}
			fmt.Println("  -", fmsg)
		}
		os.Exit(1)
	}
	fmt.Printf("\n✅ SELFTEST ALL CONSISTENT: %d checks, %d lamps, %d events, %d sensor reports (%d samples)\n",
		r.checks, len(r.allIDs), len(r.events), r.posts, r.samples)
}

func (r *Runner) failf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	r.failures = append(r.failures, msg)
	fmt.Println("  ✗", msg)
}

func (r *Runner) ok() { r.passN++ }

func (r *Runner) run() error {
	ctx := context.Background()

	// ---- 1. astronomy reference cross-check ----
	fmt.Println("[1/9] 天文时刻对照（ephem 高精度星历 + 已发布日出日落表）…")
	lines := astro.VerifyReferences()
	astroFail := 0
	for _, l := range lines {
		mark := "✓"
		if !l.OK {
			mark = "✗"
			astroFail++
			r.failf("astro[%s] %s: %s", l.Source, l.Name, l.Detail)
		}
		fmt.Printf("  %s %-22s %-12s %s\n", mark, l.Name, l.Source, l.Detail)
	}
	r.checks += len(lines)
	if astroFail > 0 {
		return fmt.Errorf("astronomy reference mismatches: %d", astroFail)
	}

	// ---- 2. deterministic world ----
	fmt.Println("[2/9] 生成固定种子世界（型号/年表/分组/横道/节假日）…")
	r.built = simgen.BuildTest()
	r.eng = r.built.Engine
	r.sm = simgen.NewSensorModel()
	r.oracle = NewOracle(r.eng, r.sm)
	r.evRng = rand.New(rand.NewSource(47154002))
	r.allIDs = append([]string(nil), r.built.AllLampIDs...)
	fmt.Printf("   lamps=%d roads=%d docs=%d groups=%d sensor=%d specialYoung=%v\n",
		len(r.allIDs), len(r.eng.Roads), len(r.eng.DocList), len(r.eng.Groups),
		len(r.built.SensorLampIDs), r.built.SpecialYoungIDs)

	// ---- 3. real HTTP server + device client fleet ----
	r.srv = httptest.NewServer(server.New(r.eng).Handler())
	r.baseURL = r.srv.URL
	defer r.srv.Close()
	for _, id := range r.allIDs {
		r.addController(id, r.eng.Lamps[id].HoursLit)
	}
	week0 := r.built.WeekStart.Format("2006-01-02")
	for _, id := range r.allIDs {
		if _, err := r.ctrls[id].SyncAt(ctx, week0, r.built.WeekStart); err != nil {
			return fmt.Errorf("initial sync %s: %w", id, err)
		}
	}
	fmt.Printf("  设备客户端已通过 loopback HTTP 同步首包：bundle v%d\n", r.eng.BundleVersion)

	// ---- 4. plan constraints on both generated weeks ----
	fmt.Println("[3/9] 校验两周三套熄灯方案硬约束…")
	r.checkPlans("initial")

	// ---- 5. scenario script ----
	r.buildScenario()
	for i, ev := range r.events {
		key := ev.at.Format("2006-01-02 15:04")
		r.eventIndex[key] = append(r.eventIndex[key], i)
	}
	r.oracle.Reset(r.built.WeekStart)

	// ---- 6. minute-by-minute run ----
	fmt.Println("[4/9] 推进 14 天虚拟时钟，逐分钟驱动控制器并对账…")
	start := r.built.WeekStart
	end := start.AddDate(0, 0, 14)
	dayPosted := map[string]bool{}
	checkpointN := 0
	for t := start; t.Before(end); t = t.Add(time.Minute) {
		// fire scheduled events at this minute
		if idxs, ok := r.eventIndex[t.Format("2006-01-02 15:04")]; ok {
			scopes := map[string]syncScope{}
			for _, ei := range idxs {
				ev := r.events[ei]
				sc := ev.apply(r)
				if sc.kind != "none" {
					scopes[sc.kind+":"+sc.ref] = sc
				}
				fmt.Printf("  @%s 事件：%s\n", t.Format("01-02 15:04"), ev.label)
			}
			r.oracle.Reset(t)
			// Deterministic harness: after every state change every device
			// re-pulls at the same virtual instant, so each controller's last
			// received bundle matches the oracle's resolution epoch. During
			// the simulated outage the sync is expected to fail.
			if !r.anyOffline() {
				r.syncScope(ctx, syncScope{kind: "all"}, t)
			}
			// event-phase full reconciliation for the current date
			r.milestone("event:"+r.events[idxs[len(idxs)-1]].label, t, t.Format("2006-01-02"))
		}

		// tick every controller with its local sensor reading
		for _, id := range r.allIDs {
			ctrl := r.ctrls[id]
			lamp := r.eng.Lamps[id]
			if lamp == nil {
				continue
			}
			loc := schedule.Location(lamp.Timezone)
			lt := t.In(loc)
			var lux *float64
			if lamp.HasSensor {
				ds := lt.Format("2006-01-02")
				smin := r.sunsetMin(id, ds, lamp)
				m := float64(lt.Hour()*60 + lt.Minute())
				v := r.sm.LuxAt(id, ds, smin, m)
				lux = &v
			}
			ctrl.Tick(t, lux)
		}

		// lightweight all-lamp instant reconciliation every 30 minutes
		if t.Minute()%30 == 0 {
			r.checkpointInstant(t)
			checkpointN++
		}

		// post the previous day's sensor samples at local day boundary (CST world)
		if t.Hour() == 0 && t.Minute() == 0 && t.After(start) {
			prev := t.AddDate(0, 0, -1).Format("2006-01-02")
			if !dayPosted[prev] {
				r.postDaySamples(ctx, prev)
				dayPosted[prev] = true
			}
		}
	}
	fmt.Printf("  分钟对账点 %d 个，每点 %d 盏灯\n", checkpointN, len(r.allIDs))

	// catch-up: post final day samples and any missing
	r.postDaySamples(ctx, "2026-12-13")
	dayPosted["2026-12-13"] = true

	// ---- 7. final full reconciliation via HTTP trace + oracle ----
	fmt.Println("[5/9] 最终全量对账：HTTP trace / 预言机 / 设备末包…")
	endT := end.Add(-time.Minute) // 2026-12-13 23:59
	r.oracle.Reset(endT)
	r.finalHTTPReconcile(ctx, endT)

	// ---- 8. switch-moment replay audit for every lamp on 2026-12-13 ----
	fmt.Println("[6/9] 切换时刻审计：用设备代码逐分钟重放 12-13 全天，对比服务端边界…")
	r.switchAudit("2026-12-13", endT)

	// ---- 9. group dynamics + final plan + power summary ----
	fmt.Println("[7/9] 动态分组周年进出与替换入组校验…")
	r.groupDynamics()
	fmt.Println("[8/9] 最终熄灯方案约束复检…")
	r.checkPlans("final")
	fmt.Println("[9/9] 功率一致性抽样/全量已在对账中完成，汇总…")

	fmt.Printf("  checks total=%d pass=%d failures=%d\n", r.checks, r.passN, len(r.failures))
	return nil
}

func (r *Runner) addController(id string, hours float64) {
	c := deviceclient.NewClient(r.baseURL, id)
	ctrl := deviceclient.NewController(c)
	ctrl.SetHours(hours)
	r.clients[id] = c
	r.ctrls[id] = ctrl
}

func (r *Runner) sunsetMin(id, dateStr string, l *domain.Lamp) float64 {
	key := id + "|" + dateStr
	if v, ok := r.sunsetCache[key]; ok {
		return v
	}
	v := simgen.SunsetMinFor(*l, dateStr)
	r.sunsetCache[key] = v
	return v
}

func weekMonday(t time.Time) string {
	m := t.AddDate(0, 0, -int((t.Weekday()+6)%7))
	return m.Format("2006-01-02")
}

func (r *Runner) anyOffline() bool {
	for _, c := range r.clients {
		if c.Offline() {
			return true
		}
	}
	return false
}

func (r *Runner) syncScope(ctx context.Context, sc syncScope, t time.Time) {
	week := weekMonday(t)
	switch sc.kind {
	case "all":
		for _, id := range r.allIDs {
			if _, err := r.ctrls[id].SyncAt(ctx, week, t); err != nil {
				r.failf("sync all %s: %v", id, err)
			}
		}
	case "road":
		road := r.eng.GetRoad(sc.ref)
		if road == nil {
			r.failf("sync road: missing %s", sc.ref)
			return
		}
		for _, id := range road.PoleIDs {
			if c, ok := r.ctrls[id]; ok {
				if _, err := c.SyncAt(ctx, week, t); err != nil {
					r.failf("sync road %s %s: %v", sc.ref, id, err)
				}
			}
		}
	case "one":
		if c, ok := r.ctrls[sc.ref]; ok {
			if _, err := c.SyncAt(ctx, week, t); err != nil {
				r.failf("sync one %s: %v", sc.ref, err)
			}
		}
	}
}

// ---------- plan checks ----------

func (r *Runner) checkPlans(phase string) {
	roads := make([]*domain.Road, 0, len(r.eng.Roads))
	for _, rd := range r.eng.Roads {
		roads = append(roads, rd)
	}
	sort.Slice(roads, func(i, j int) bool { return roads[i].ID < roads[j].ID })
	// At the final audit the scenario has reached 2026-12-13: the week of
	// 2026-11-30 is historical. Topology events regenerate the active and
	// next weeks; stale past plans were built against the old pole order and
	// are no longer delivered to devices, so only active weeks are re-checked.
	minWeek := ""
	if phase == "final" {
		minWeek = weekMonday(r.built.WeekStart.AddDate(0, 0, 14).Add(-time.Minute)) // 2026-12-07
	}
	nightCount := 0
	planCount := 0
	for _, rd := range roads {
		for wk, plan := range r.eng.Plans[rd.ID] {
			if minWeek != "" && wk < minWeek {
				continue
			}
			planCount++
			vs := offplan.Validate(rd, plan, 2, true)
			for _, v := range vs {
				r.failf("plan[%s] %s/%s %s: %s", phase, rd.ID, wk, v.Kind, v.Detail)
			}
			// Independent hard assertions.
			protected := offplan.ProtectedIndices(rd)
			counts := map[string]int{}
			for _, n := range plan.Nights {
				nightCount++
				off := map[string]bool{}
				for _, id := range n.OffLampIDs {
					off[id] = true
					counts[id]++
				}
				run := 0
				for i, id := range rd.PoleIDs {
					if off[id] {
						run++
						if run >= 3 {
							r.failf("plan[%s] %s %s: run>=3 at pole %d", phase, rd.ID, n.Date, i)
						}
					} else {
						run = 0
					}
				}
				for idx := range protected {
					if off[rd.PoleIDs[idx]] {
						r.failf("plan[%s] %s %s: crosswalk pole %d off", phase, rd.ID, n.Date, idx)
					}
				}
			}
			minC, maxC := 1<<30, -1
			for i, id := range rd.PoleIDs {
				if protected[i] {
					continue // crosswalk-protected lamps are always on by rule
				}
				c := counts[id]
				if c < minC {
					minC = c
				}
				if c > maxC {
					maxC = c
				}
			}
			if maxC-minC > 1 {
				r.failf("plan[%s] %s/%s fairness counts %d..%d", phase, rd.ID, wk, minC, maxC)
			}
			r.checks += 7
		}
	}
	fmt.Printf("    plan[%s] checked %d plans / %d nights across %d roads\n", phase, planCount, nightCount, len(roads))
}

// ---------- instant checkpoint vs oracle + power ----------

func (r *Runner) checkpointInstant(t time.Time) {
	for _, id := range r.allIDs {
		ctrl := r.ctrls[id]
		if ctrl == nil {
			continue
		}
		exp := r.oracle.EvalAt(id, t)
		got := ctrl.LastOutput()
		r.checks++
		if exp.On != got.On {
			r.failf("instant %s @%s on mismatch: oracle=%v(%s) device=%v(%s) lux=%.2f/%.2f",
				id, t.Format("01-02 15:04"), exp.On, exp.Source, got.On, got.Source, exp.Lux, got.Lux)
			continue
		}
		if absF(exp.Lux-got.Lux) > 1e-6 {
			r.failf("instant %s @%s lux mismatch: oracle=%.6f(%s) device=%.6f(%s)",
				id, t.Format("01-02 15:04"), exp.Lux, exp.Source, got.Lux, got.Source)
		}
		// Device power must equal server-side decay calculation with the same
		// device meter hours and target lux.
		lamp := r.eng.Lamps[id]
		model := r.eng.Models[lamp.ModelID]
		hours := ctrl.HoursLit()
		wantPW, _, _ := decay.PowerForLux(*model, hours, got.Lux)
		gotPW := ctrl.PowerW()
		r.checks++
		if absF(wantPW-gotPW) > 1e-6 {
			r.failf("power %s @%s mismatch: device=%.6f server=%.6f hours=%.4f lux=%.2f",
				id, t.Format("01-02 15:04"), gotPW, wantPW, hours, got.Lux)
		}
	}
}

func absF(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

// ---------- milestone full trace vs oracle ----------

func (r *Runner) milestone(name string, t time.Time, dateStr string) {
	r.oracle.Reset(t)
	bad := 0
	for _, id := range r.allIDs {
		tr, err := r.eng.BuildTrace(id, dateStr, t)
		if err != nil {
			r.failf("milestone %s trace %s: %v", name, id, err)
			continue
		}
		od := r.oracle.Day(id, dateStr)
		r.checks += 5
		// winner scopes
		for _, it := range tr.Config.Items {
			key := it.Key
			wantScope, has := od.res.winScope[key]
			gotScope := "default"
			if it.Winner != nil {
				gotScope = string(it.Winner.Layer) + "/" + it.Winner.ScopeID
			}
			if has {
				if gotScope != wantScope {
					r.failf("milestone %s %s item %s winner: engine=%s oracle=%s", name, id, key, gotScope, wantScope)
					bad++
				}
			} else if it.Winner != nil {
				r.failf("milestone %s %s item %s unexpected winner %s", name, id, key, gotScope)
				bad++
			}
		}
		// base timeline boundaries/lux vs independent oracle assembly
		loc := schedule.Location(tr.Lamp.Timezone)
		day, _ := time.ParseInLocation("2006-01-02", dateStr, loc)
		base := schedule.BuildTimeline(day, tr.Lamp.Coord, tr.Lamp.Timezone, tr.Config.Program, r.eng.Holidays, tr.Config.Holiday)
		if len(base.Segments) != len(od.segments) {
			r.failf("milestone %s %s segment count engine=%d oracle=%d", name, id, len(base.Segments), len(od.segments))
			bad++
		} else {
			for i := range base.Segments {
				a, b := base.Segments[i], od.segments[i]
				if a.ID != b.id || absF(a.StartMin-b.startMin) > 1e-6 || absF(a.EndMin-b.endMin) > 1e-6 ||
					absF(a.Lux-b.lux) > 1e-6 || a.On != b.on {
					r.failf("milestone %s %s seg[%d] %s: engine[%s %.3f-%.3f on=%v lux=%.4f] oracle[%.3f-%.3f on=%v lux=%.4f]",
						name, id, i, a.ID, a.StartClock, a.StartMin, a.EndMin, a.On, a.Lux,
						b.startMin, b.endMin, b.on, b.lux)
					bad++
					break
				}
			}
		}
		// overlay ranges (when fault state is active this is the key check)
		if len(tr.Overlays) != len(od.overlays) {
			r.failf("milestone %s %s overlays count engine=%d oracle=%d (faults=%d)",
				name, id, len(tr.Overlays), len(od.overlays), len(r.activeFaults(t)))
			bad++
		} else {
			for i := range tr.Overlays {
				a, b := tr.Overlays[i], od.overlays[i]
				if absF(a.StartMin-b.StartMin) > 1e-6 || absF(a.EndMin-b.EndMin) > 1e-6 || absF(a.Lux-b.Lux) > 1e-6 {
					r.failf("milestone %s %s overlay[%d]: engine %.2f-%.2f@%.1f(%s) oracle %.2f-%.2f@%.1f",
						name, id, i, a.StartMin, a.EndMin, a.Lux, a.SourceLampID, b.StartMin, b.EndMin, b.Lux)
					bad++
				}
			}
		}
	}
	// recruitment lists
	engRec := r.eng.ComputeRecruitment(t)
	oraRec := r.oracle.recruitments()
	r.checks++
	if len(engRec) != len(oraRec) {
		r.failf("milestone %s recruitment count engine=%d oracle=%d", name, len(engRec), len(oraRec))
	} else {
		em := map[string]engine.Recruitment{}
		for _, rc := range engRec {
			em[rc.FaultLampID] = rc
		}
		for _, orc := range oraRec {
			er, ok := em[orc.FaultLampID]
			if !ok || strings.Join(er.RecruitIDs, ",") != strings.Join(orc.RecruitIDs, ",") || absF(er.BoostLux-orc.BoostLux) > 1e-9 {
				r.failf("milestone %s recruitment %s: engine=%+v oracle=%+v", name, orc.FaultLampID, er, orc)
			}
		}
	}
	fmt.Printf("    milestone %-28s %d lamps compared, mismatches so far=%d\n", name, len(r.allIDs), len(r.failures))
	_ = bad
}

func (r *Runner) activeFaults(t time.Time) []string {
	var out []string
	for id, l := range r.eng.Lamps {
		if l.Fault {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// ---------- sensor sample upload ----------

func (r *Runner) postDaySamples(ctx context.Context, dateStr string) {
	loc := r.cst
	nLamps := 0
	for _, id := range r.built.SensorLampIDs {
		lamp := r.eng.Lamps[id]
		if lamp == nil || lamp.Timezone != "Asia/Shanghai" {
			continue
		}
		ds := dateStr
		smin := r.sunsetMin(id, ds, lamp)
		samples := r.sm.EveningSamples(id, ds, loc, smin)
		if len(samples) == 0 {
			continue
		}
		r.posts++
		r.samples += len(samples)
		if err := r.clients[id].ReportSensor(ctx, samples); err != nil {
			// During the simulated outage the upload is expected to fail; the
			// catch-up path re-posts after reconnect.
			if !r.clients[id].Offline() {
				r.failf("sensor post %s %s: %v", id, ds, err)
			}
		}
		nLamps++
	}
	_ = nLamps
}

// ---------- final HTTP reconciliation ----------

func (r *Runner) finalHTTPReconcile(ctx context.Context, endT time.Time) {
	// Report every controller status through the device API (server meter).
	for _, id := range r.allIDs {
		ctrl := r.ctrls[id]
		st := ctrl.Status(endT, nil)
		if err := r.clients[id].ReportStatus(ctx, st); err != nil {
			r.failf("status report %s: %v", id, err)
		}
	}
	// Every lamp: HTTP trace vs oracle + device power vs server power view.
	for _, id := range r.allIDs {
		url := r.baseURL + "/api/lights/" + id + "/trace?date=2026-12-13&at=" +
			url.QueryEscape(endT.Format(time.RFC3339))
		resp, err := http.Get(url)
		if err != nil {
			r.failf("http trace %s: %v", id, err)
			continue
		}
		var tr engine.Trace
		dec := json.NewDecoder(resp.Body)
		if err := dec.Decode(&tr); err != nil {
			resp.Body.Close()
			r.failf("decode trace %s: %v", id, err)
			continue
		}
		resp.Body.Close()
		r.checks += 3
		od := r.oracle.Day(id, "2026-12-13")
		for _, it := range tr.Config.Items {
			want, has := od.res.winScope[it.Key]
			got := "default"
			if it.Winner != nil {
				got = string(it.Winner.Layer) + "/" + it.Winner.ScopeID
			}
			if has && got != want {
				r.failf("final http %s item %s winner http=%s oracle=%s", id, it.Key, got, want)
			}
		}
		ctrl := r.ctrls[id]
		if tr.Power != nil {
			// The API reports power rounded to 0.01 W; compare against the
			// same rounding of the device's raw calculation.
			if absF(tr.Power.PowerW-decay.RoundW(ctrl.PowerW())) > 1e-9 {
				r.failf("final power %s: http trace=%.4f device(raw)=%.4f device(round)=%.2f hours=%.2f target=%.2f",
					id, tr.Power.PowerW, ctrl.PowerW(), decay.RoundW(ctrl.PowerW()), ctrl.HoursLit(), tr.Power.TargetLux)
			}
		}
		// Last received bundle version must equal the current center version.
		if b := ctrl.Bundle(); b == nil || b.BundleVersion != r.eng.BundleVersion {
			got := -1
			if b != nil {
				got = b.BundleVersion
			}
			r.failf("bundle version %s: device=%d center=%d", id, got, r.eng.BundleVersion)
		}
	}
}

// ---------- switch moment audit via real Controller.Tick replay ----------

type edge struct {
	minute int
	to     bool
}

func (r *Runner) switchAudit(dateStr string, at time.Time) {
	day, _ := time.ParseInLocation("2006-01-02", dateStr, r.cst)
	pass := 0
	for _, id := range r.allIDs {
		lamp := r.eng.Lamps[id]
		loc := schedule.Location(lamp.Timezone)
		// Server-side expected edges from the HTTP trace timeline (which is
		// the same payload the web page renders).
		url := r.baseURL + "/api/lights/" + id + "/trace?date=" + dateStr + "&at=" +
			url.QueryEscape(at.Format(time.RFC3339))
		resp, err := http.Get(url)
		if err != nil {
			r.failf("switch audit trace %s: %v", id, err)
			continue
		}
		var tr engine.Trace
		if err := json.NewDecoder(resp.Body).Decode(&tr); err != nil {
			resp.Body.Close()
			r.failf("switch audit decode %s: %v", id, err)
			continue
		}
		resp.Body.Close()

		// Expected edges by scanning the server-resolved (sensor-adjusted) day.
		var expected []edge
		prev := schedule.Evaluate(tr.Timeline, schedule.EvalInput{Min: 0, OffForced: tr.TonightOff, LateRole: "late_off", Overlays: tr.Overlays})
		for k := 1; k < 1440; k++ {
			cur := schedule.Evaluate(tr.Timeline, schedule.EvalInput{Min: float64(k), OffForced: tr.TonightOff, LateRole: "late_off", Overlays: tr.Overlays})
			if cur.On != prev.On {
				expected = append(expected, edge{k, cur.On})
			}
			prev = cur
		}

		// Replay the real device controller code with the last received bundle
		// and the same deterministic sensor readings.
		rc := deviceclient.NewController(r.clients[id])
		rc.SetHours(0)
		var sunset float64
		if lamp.HasSensor {
			sunset = r.sunsetMin(id, dateStr, lamp)
		}
		for k := 0; k < 1440; k++ {
			t := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, loc).Add(time.Duration(k) * time.Minute)
			var lux *float64
			if lamp.HasSensor && lamp.Timezone == "Asia/Shanghai" {
				v := r.sm.LuxAt(id, dateStr, sunset, float64(k))
				lux = &v
			}
			rc.Tick(t, lux)
		}
		got := rc.Transitions()
		var gotEdges []edge
		for _, tr2 := range got {
			gotEdges = append(gotEdges, edge{int(mathRound(tr2.Minute)), tr2.To})
		}
		r.checks++
		if !edgesEqual(expected, gotEdges) {
			r.failf("switch audit %s %s: expected=%v got=%v", id, dateStr, expected, gotEdges)
			continue
		}
		pass++

		// The main fleet controller actually ticked this date too; its log
		// must agree for CST lamps. Edges at minute 0 are the continuous
		// midnight cross-day transition (the fleet has prior-day history; the
		// fresh replay and the expected scan start within the day at k=1).
		if lamp.Timezone == "Asia/Shanghai" {
			var fleetEdges []edge
			for _, tr2 := range r.ctrls[id].Transitions() {
				if tr2.Date == dateStr && int(mathRound(tr2.Minute)) > 0 {
					fleetEdges = append(fleetEdges, edge{int(mathRound(tr2.Minute)), tr2.To})
				}
			}
			r.checks++
			if !edgesEqual(expected, fleetEdges) {
				r.failf("fleet switch %s %s: expected=%v fleet=%v", id, dateStr, expected, fleetEdges)
			}
		}
	}
	fmt.Printf("    switch audit passed for %d/%d lamps (device replay vs server boundaries)\n", pass, len(r.allIDs))
}

func mathRound(x float64) int { return int(x + 0.5) }

func edgesEqual(a, b []edge) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].minute != b[i].minute || a[i].to != b[i].to {
			return false
		}
	}
	return true
}

// ---------- group dynamics ----------

func (r *Runner) groupDynamics() {
	// Anniversary lamps leave G-NEW3Y exactly on their 3-year birthday.
	checks := []struct {
		id        string
		before    time.Time
		after     time.Time
		annivName string
	}{
		{r.built.SpecialYoungIDs[0], time.Date(2026, 12, 1, 17, 59, 0, 0, r.cst), time.Date(2026, 12, 1, 18, 1, 0, 0, r.cst), "2023-12-01"},
		{r.built.SpecialYoungIDs[1], time.Date(2026, 12, 8, 17, 59, 0, 0, r.cst), time.Date(2026, 12, 8, 18, 1, 0, 0, r.cst), "2023-12-08"},
	}
	for _, c := range checks {
		if c.id == "" {
			continue
		}
		hasGroup := func(t time.Time, gid string) bool {
			rc, err := r.eng.Resolve(c.id, t)
			if err != nil {
				r.failf("group dynamics resolve %s: %v", c.id, err)
				return false
			}
			for _, m := range rc.Memberships {
				if m.Group.ID == gid {
					return true
				}
			}
			return false
		}
		r.checks += 2
		if !hasGroup(c.before, "G-NEW3Y") {
			r.failf("anniversary %s (%s): should be in G-NEW3Y just before 3y birthday", c.id, c.annivName)
		}
		if hasGroup(c.after, "G-NEW3Y") {
			r.failf("anniversary %s (%s): should have left G-NEW3Y at 3y birthday", c.id, c.annivName)
		}
		// Oracle agrees at both instants.
		for _, t := range []time.Time{c.before, c.after} {
			r.oracle.Reset(t)
			l := r.eng.Lamps[c.id]
			ms := r.oracle.memberships(l)
			oraHas := false
			for _, m := range ms {
				if m.group.ID == "G-NEW3Y" {
					oraHas = true
				}
			}
			engHas := hasGroup(t, "G-NEW3Y")
			if oraHas != engHas {
				r.failf("group oracle mismatch %s @%s eng=%v oracle=%v", c.id, t.Format("01-02 15:04"), engHas, oraHas)
			}
		}
		fmt.Printf("    anniversary lamp %s: G-NEW3Y membership flips at %s birthday ✓\n", c.id, c.annivName)
	}

	// Deliberate replacement of a 长安大道 lamp with M-LED-120 (<3y) must
	// bring it into G-YOUNG-LED120 automatically.
	target := ""
	for _, id := range r.eng.Roads["R-bj-1"].PoleIDs {
		l := r.eng.Lamps[id]
		if !l.HasSensor {
			target = id
			break
		}
	}
	if target != "" {
		t := time.Date(2026, 12, 3, 12, 0, 0, 0, r.cst)
		if err := r.eng.ReplaceLamp(target, "M-LED-120", t); err != nil {
			r.failf("dynamic replace %s: %v", target, err)
		}
		r.ctrls[target].ResetMeter()
		r.ctrls[target].SetFault(false)
		if _, err := r.ctrls[target].SyncAt(context.Background(), weekMonday(t), t); err != nil {
			r.failf("sync replaced %s: %v", target, err)
		}
		rc, _ := r.eng.Resolve(target, t)
		found := false
		for _, m := range rc.Memberships {
			if m.Group.ID == "G-YOUNG-LED120" {
				found = true
			}
		}
		r.checks++
		if !found {
			r.failf("replacement %s did not enter G-YOUNG-LED120", target)
		} else {
			fmt.Printf("    replaced lamp %s -> M-LED-120 enters rule group G-YOUNG-LED120 ✓\n", target)
		}
		r.oracle.Reset(t)
	}
}

// ---------- scenario script ----------

func (r *Runner) buildScenario() {
	at := func(day int, hour, min int) time.Time {
		return r.built.WeekStart.AddDate(0, 0, day).Add(time.Duration(hour)*time.Hour + time.Duration(min)*time.Minute)
	}
	add := func(t time.Time, label string, apply func(r *Runner) syncScope) {
		r.events = append(r.events, scenarioEvent{at: t, label: label, apply: apply})
	}

	cloneDoc := func(id, layer, scope, title string, mutate func(v *domain.ConfigValues)) *domain.ConfigDoc {
		old := r.eng.Doc(domain.Layer(layer), scope)
		doc := &domain.ConfigDoc{ID: id, Layer: domain.Layer(layer), ScopeID: scope, Title: title}
		if old != nil {
			doc.Values = old.Values // shallow copy; mutate only scalar items / replaced pointers
		}
		mutate(&doc.Values)
		return doc
	}

	// ---- config publishes (global scope => sync all) ----
	add(at(1, 10, 0), "全市节日亮度系数 1.25→1.40", func(r *Runner) syncScope {
		doc := cloneDoc("DOC-CITY", "city", "city", "全市默认配置 · 市城市路灯管理所", func(v *domain.ConfigValues) {
			v.HolidayBrightness = &domain.HolidayBrightness{Enabled: true, LuxScale: 1.40}
		})
		r.eng.PublishConfig(doc, at(1, 10, 0), "节日亮度调整")
		return syncScope{kind: "all"}
	})
	add(at(2, 9, 30), "随机发布：长安大道程序亮度×1.10、偏移+3分", func(r *Runner) syncScope {
		old := r.eng.Doc(domain.LayerRoad, "R-bj-1")
		prog := cloneProgramJSON(old.Values.Program)
		for _, row := range prog.Rows {
			for i := range row.Segments {
				row.Segments[i].Lux *= 1.10
				if row.Segments[i].Start.Kind == "solar" {
					row.Segments[i].Start.OffsetMin += 3
				}
				if row.Segments[i].End.Kind == "solar" {
					row.Segments[i].End.OffsetMin += 3
				}
			}
		}
		doc := cloneDoc("DOC-ROAD-R-bj--1", "road", "R-bj-1", "路段配置 · 长安大道", func(v *domain.ConfigValues) {
			v.Program = prog
		})
		r.eng.PublishConfig(doc, at(2, 9, 30), "路段时间表调整")
		return syncScope{kind: "road", ref: "R-bj-1"}
	})
	add(at(3, 11, 0), "区配置：浦东传感器阈值→33", func(r *Runner) syncScope {
		doc := cloneDoc("DOC-DIST-sh-1", "district", "D-sh-1", "区配置 · 上海市·浦东新区", func(v *domain.ConfigValues) {
			v.Sensor = &domain.SensorPolicy{Enabled: true, LuxThreshold: 33, EarliestBeforeSunsetMin: 30}
		})
		r.eng.PublishConfig(doc, at(3, 11, 0), "传感器阈值调整")
		return syncScope{kind: "road", ref: "R-sh-1"}
	})
	add(at(4, 10, 0), "单灯单独改传感器阈值（随机一盏）", func(r *Runner) syncScope {
		id := r.pickLampWithoutLightDoc()
		doc := &domain.ConfigDoc{ID: "DOC-LIGHT-" + id, Layer: domain.LayerLight, ScopeID: id, Title: "单灯配置 · " + id,
			Values: domain.ConfigValues{Sensor: &domain.SensorPolicy{Enabled: true, LuxThreshold: 22, EarliestBeforeSunsetMin: 20}}}
		r.eng.PublishConfig(doc, at(4, 10, 0), "单灯传感器单独配置")
		return syncScope{kind: "one", ref: id}
	})
	add(at(5, 9, 0), "路段规定：天河路补偿亮度 60→66", func(r *Runner) syncScope {
		doc := cloneDoc("DOC-ROAD-R-gz-1", "road", "R-gz-1", "路段配置 · 天河路", func(v *domain.ConfigValues) {
			v.Compensation = &domain.CompensationPolicy{Enabled: true, BoostLux: 66, MaxSearch: 0}
		})
		r.eng.PublishConfig(doc, at(5, 9, 0), "补偿标准调整")
		return syncScope{kind: "road", ref: "R-gz-1"}
	})
	add(at(6, 10, 0), "分组 G-LED200 补偿 55→58", func(r *Runner) syncScope {
		doc := cloneDoc("DOC-GROUP-G-LED200", "group", "G-LED200", "分组配置 · 大功率200W灯具组", func(v *domain.ConfigValues) {
			v.Compensation = &domain.CompensationPolicy{Enabled: true, BoostLux: 58, MaxSearch: 0}
		})
		r.eng.PublishConfig(doc, at(6, 10, 0), "分组补偿调整")
		return syncScope{kind: "all"}
	})
	add(at(8, 10, 0), "灯光节当天：全市节日亮度 1.40→1.70（主线叙事事件）", func(r *Runner) syncScope {
		doc := cloneDoc("DOC-CITY", "city", "city", "全市默认配置 · 市城市路灯管理所", func(v *domain.ConfigValues) {
			v.HolidayBrightness = &domain.HolidayBrightness{Enabled: true, LuxScale: 1.70}
		})
		r.eng.PublishConfig(doc, at(8, 10, 0), "全市节日亮度发布")
		return syncScope{kind: "all"}
	})
	add(at(9, 11, 0), "全市传感器阈值 35→30", func(r *Runner) syncScope {
		doc := cloneDoc("DOC-CITY", "city", "city", "全市默认配置 · 市城市路灯管理所", func(v *domain.ConfigValues) {
			v.Sensor = &domain.SensorPolicy{Enabled: true, LuxThreshold: 30, EarliestBeforeSunsetMin: 30}
		})
		r.eng.PublishConfig(doc, at(9, 11, 0), "全市传感器阈值调整")
		return syncScope{kind: "all"}
	})
	add(at(10, 9, 30), "分组 G-NEW3Y 节日系数 1.35→1.45", func(r *Runner) syncScope {
		doc := cloneDoc("DOC-GROUP-G-NEW3Y", "group", "G-NEW3Y", "分组配置 · 全市新装不满三年组", func(v *domain.ConfigValues) {
			v.HolidayBrightness = &domain.HolidayBrightness{Enabled: true, LuxScale: 1.45}
		})
		r.eng.PublishConfig(doc, at(10, 9, 30), "动态分组节日系数调整")
		return syncScope{kind: "all"}
	})
	add(at(11, 10, 30), "随机单灯时间表微调", func(r *Runner) syncScope {
		id := r.pickRandomLamp()
		old := r.eng.Doc(domain.LayerLight, id)
		prog := (*domain.ProgramSpec)(nil)
		if old != nil && old.Values.Program != nil {
			prog = cloneProgramJSON(old.Values.Program)
		} else {
			prog = cloneProgramJSON(r.eng.Doc(domain.LayerCity, "city").Values.Program)
			for _, row := range prog.Rows {
				for i := range row.Segments {
					row.Segments[i].Lux *= 1.08
				}
			}
		}
		doc := &domain.ConfigDoc{ID: "DOC-LIGHT-" + id, Layer: domain.LayerLight, ScopeID: id, Title: "单灯配置 · " + id,
			Values: domain.ConfigValues{Program: prog}}
		r.eng.PublishConfig(doc, at(11, 10, 30), "单灯时间表调整")
		return syncScope{kind: "one", ref: id}
	})
	add(at(12, 9, 0), "哈尔滨中央大街程序亮度×0.9", func(r *Runner) syncScope {
		old := r.eng.Doc(domain.LayerRoad, "R-hrb-1")
		prog := cloneProgramJSON(old.Values.Program)
		for _, row := range prog.Rows {
			for i := range row.Segments {
				row.Segments[i].Lux *= 0.9
			}
		}
		doc := cloneDoc("DOC-ROAD-R-hrb-1", "road", "R-hrb-1", "路段配置 · 中央大街", func(v *domain.ConfigValues) {
			v.Program = prog
		})
		r.eng.PublishConfig(doc, at(12, 9, 0), "路段调光调整")
		return syncScope{kind: "road", ref: "R-hrb-1"}
	})

	// ---- topology changes ----
	add(at(2, 14, 0), "上海世纪大道新增灯杆 L-NEW-001（方案重排）", func(r *Runner) syncScope {
		road := r.eng.GetRoad("R-sh-1")
		l := &domain.Lamp{
			ID: "L-NEW-001", Name: "世纪大道-新增01号杆", RoadID: "R-sh-1",
			Coord: domain.Coord{Lat: road.Coord.Lat + 0.004, Lon: road.Coord.Lon + 0.006},
			Timezone: road.Timezone, ModelID: "M-LED-120", InstalledAt: at(2, 14, 0),
			HasSensor: true, Tags: map[string]string{},
		}
		if err := r.eng.AddPole("R-sh-1", l, at(2, 14, 0)); err != nil {
			r.failf("add pole: %v", err)
		}
		r.allIDs = append(r.allIDs, l.ID)
		r.built.SensorLampIDs = append(r.built.SensorLampIDs, l.ID)
		r.addController(l.ID, 0)
		return syncScope{kind: "road", ref: "R-sh-1"}
	})
	add(at(5, 15, 0), "广州天河路增设人行横道 CW-NEW（横道两边常亮，方案重排）", func(r *Runner) syncScope {
		if err := r.eng.AddCrosswalk("R-gz-1", "CW-NEW-GZ1", 4, at(5, 15, 0)); err != nil {
			r.failf("add crosswalk: %v", err)
		}
		return syncScope{kind: "road", ref: "R-gz-1"}
	})
	add(at(10, 15, 0), "北京长安大道新增灯杆 L-NEW-002（方案重排）", func(r *Runner) syncScope {
		road := r.eng.GetRoad("R-bj-1")
		l := &domain.Lamp{
			ID: "L-NEW-002", Name: "长安大道-新增02号杆", RoadID: "R-bj-1",
			Coord: domain.Coord{Lat: road.Coord.Lat - 0.004, Lon: road.Coord.Lon - 0.006},
			Timezone: road.Timezone, ModelID: "M-LED-150-NEW", InstalledAt: at(10, 15, 0),
			HasSensor: false, Tags: map[string]string{},
		}
		if err := r.eng.AddPole("R-bj-1", l, at(10, 15, 0)); err != nil {
			r.failf("add pole: %v", err)
		}
		r.allIDs = append(r.allIDs, l.ID)
		r.addController(l.ID, 0)
		return syncScope{kind: "road", ref: "R-bj-1"}
	})

	// ---- network outage window Dec5 22:00 -> Dec6 06:00 ----
	add(at(5, 22, 0), "模拟断网：所有设备客户端离线（靠本地表切换）", func(r *Runner) syncScope {
		for _, c := range r.clients {
			c.SetOffline(true)
		}
		// a sync attempt must fail but the controller keeps its cache
		if _, err := r.ctrls[r.allIDs[0]].SyncAt(context.Background(), weekMonday(at(5, 22, 0)), at(5, 22, 0)); err == nil {
			r.failf("offline sync should fail")
		}
		return syncScope{kind: "none"}
	})
	add(at(6, 6, 0), "网络恢复：重新同步并补传 Dec5 传感器样本", func(r *Runner) syncScope {
		for _, c := range r.clients {
			c.SetOffline(false)
		}
		r.postDaySamples(context.Background(), "2026-12-05")
		return syncScope{kind: "all"}
	})

	// ---- week rollover sync ----
	add(at(7, 0, 0), "进入第二周：同步 2026-12-07 周方案", func(r *Runner) syncScope {
		return syncScope{kind: "all"}
	})

	// ---- deliberate adjacent fault clusters ----
	cluster := func(day, hour, min int, roadID string, poles []int, durHours int, label string) {
		ft := at(day, hour, min)
		ids := []string{}
		rd := r.eng.GetRoad(roadID)
		for _, pi := range poles {
			if pi >= len(rd.PoleIDs) {
				continue
			}
			ids = append(ids, rd.PoleIDs[pi])
		}
		add(ft, label+" 故障", func(r *Runner) syncScope {
			for _, id := range ids {
				_ = r.eng.SetFault(id, true, ft)
				r.ctrls[id].SetFault(true)
			}
			return syncScope{kind: "road", ref: roadID}
		})
		rt := ft.Add(time.Duration(durHours) * time.Hour)
		add(rt, label+" 修复", func(r *Runner) syncScope {
			for _, id := range ids {
				_ = r.eng.SetFault(id, false, rt)
				r.ctrls[id].SetFault(false)
			}
			return syncScope{kind: "road", ref: roadID}
		})
	}
	cluster(2, 20, 0, "R-bj-1", []int{5, 6}, 6, "长安大道相邻两盏")
	cluster(4, 21, 0, "R-sh-2", []int{10, 11, 12}, 6, "世纪大道三连故障（向外找补）")
	cluster(7, 19, 30, "R-gz-3", []int{3, 4}, 5, "广州第三路相邻故障")
	cluster(10, 20, 30, "R-mh-1", []int{7, 8, 9}, 6, "漠河三连故障")

	// ---- random single faults (distinct lamps,避开断网窗口与最后一天) ----
	lampsShuffled := append([]string(nil), r.built.AllLampIDs...)
	r.evRng.Shuffle(len(lampsShuffled), func(i, j int) { lampsShuffled[i], lampsShuffled[j] = lampsShuffled[j], lampsShuffled[i] })
	faultN := 0
	for _, id := range lampsShuffled {
		if faultN >= 18 {
			break
		}
		day := r.evRng.Intn(11) // 0..10 (Nov30..Dec10)
		hour := 10 + r.evRng.Intn(11) // 10..20
		min := r.evRng.Intn(60)
		ft := at(day, hour, min)
		// keep clear of the outage window
		winLo, winHi := at(5, 22, 0), at(6, 6, 0)
		dur := 2 + r.evRng.Intn(6)
		rt := ft.Add(time.Duration(dur) * time.Hour)
		if ft.Before(winHi) && rt.After(winLo) {
			continue
		}
		if rt.After(at(13, 18, 0)) {
			continue
		}
		fid := id
		add(ft, fmt.Sprintf("随机故障 %s", fid), func(r *Runner) syncScope {
			_ = r.eng.SetFault(fid, true, ft)
			r.ctrls[fid].SetFault(true)
			return syncScope{kind: "road", ref: r.eng.Lamps[fid].RoadID}
		})
		add(rt, fmt.Sprintf("随机修复 %s", fid), func(r *Runner) syncScope {
			_ = r.eng.SetFault(fid, false, rt)
			r.ctrls[fid].SetFault(false)
			return syncScope{kind: "road", ref: r.eng.Lamps[fid].RoadID}
		})
		faultN++
	}

	// ---- random replacements ----
	replTargets := r.evRng.Perm(len(r.built.AllLampIDs))
	modelIDs := make([]string, 0, len(r.eng.Models))
	for id := range r.eng.Models {
		modelIDs = append(modelIDs, id)
	}
	sort.Strings(modelIDs)
	for i := 0; i < 10 && i < len(replTargets); i++ {
		id := r.built.AllLampIDs[replTargets[i]]
		day := 1 + r.evRng.Intn(11)
		t := at(day, 12, r.evRng.Intn(60))
		mid := modelIDs[r.evRng.Intn(len(modelIDs))]
		rid := id
		add(t, fmt.Sprintf("随机更换灯具 %s → %s（小时清零）", rid, mid), func(r *Runner) syncScope {
			if err := r.eng.ReplaceLamp(rid, mid, t); err != nil {
				r.failf("replace %s: %v", rid, err)
			}
			r.ctrls[rid].ResetMeter()
			r.ctrls[rid].SetFault(false)
			return syncScope{kind: "one", ref: rid}
		})
	}

	// ---- final clear-all safety event ----
	add(at(13, 18, 30), "收尾：全部故障清零并全量同步", func(r *Runner) syncScope {
		for id, l := range r.eng.Lamps {
			if l.Fault {
				_ = r.eng.SetFault(id, false, at(13, 18, 30))
				if c, ok := r.ctrls[id]; ok {
					c.SetFault(false)
				}
			}
		}
		return syncScope{kind: "all"}
	})

	sort.Slice(r.events, func(i, j int) bool { return r.events[i].at.Before(r.events[j].at) })
}

func (r *Runner) pickRandomLamp() string {
	return r.built.AllLampIDs[r.evRng.Intn(len(r.built.AllLampIDs))]
}

func (r *Runner) pickLampWithoutLightDoc() string {
	ids := append([]string(nil), r.allIDs...)
	r.evRng.Shuffle(len(ids), func(i, j int) { ids[i], ids[j] = ids[j], ids[i] })
	for _, id := range ids {
		if r.eng.Doc(domain.LayerLight, id) == nil {
			return id
		}
	}
	return ids[0]
}

func cloneProgramJSON(in *domain.ProgramSpec) *domain.ProgramSpec {
	if in == nil {
		return nil
	}
	raw, _ := json.Marshal(in)
	var out domain.ProgramSpec
	_ = json.Unmarshal(raw, &out)
	return &out
}
