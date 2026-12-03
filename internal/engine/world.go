package engine

import (
	"fmt"
	"sort"
	"time"

	"streetlight/internal/decay"
	"streetlight/internal/domain"
	"streetlight/internal/groups"
)

// ---- bulk registration used by the generator ----

func (e *Engine) AddDistrict(d *domain.District) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.Districts[d.ID] = d
}

func (e *Engine) AddModel(m *domain.LampModel) {
	e.mu.Lock()
	defer e.mu.Unlock()
	m.Decay = decay.EnsureSaneCurve(m.Decay)
	e.Models[m.ID] = m
}

func (e *Engine) AddRoad(r *domain.Road) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.Roads[r.ID] = r
}

func (e *Engine) AddLamp(l *domain.Lamp) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.Lamps[l.ID] = l
}

func (e *Engine) AddGroup(g *domain.Group) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.Groups[g.ID] = g
}

func (e *Engine) SetHolidays(h []domain.Holiday) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.Holidays = append([]domain.Holiday(nil), h...)
}

// ---- scenario / admin mutations ----

// SetFault marks a lamp faulty or repaired. Repair clears FaultSince.
func (e *Engine) SetFault(lampID string, fault bool, at time.Time) error {
	e.mu.Lock()
	l, ok := e.Lamps[lampID]
	if !ok {
		e.mu.Unlock()
		return fmt.Errorf("lamp %q not found", lampID)
	}
	l.Fault = fault
	if fault {
		t := at
		l.FaultSince = &t
	} else {
		l.FaultSince = nil
	}
	e.BundleVersion++
	e.mu.Unlock()
	if fault {
		e.AddEvent("fault", fmt.Sprintf("灯具故障上报：%s", lampID), "控制器上报熄灯故障，服务端启动相邻补光计算", at)
	} else {
		e.AddEvent("repair", fmt.Sprintf("灯具修复：%s", lampID), "故障消除，补偿叠加层撤销，各灯回到当前配置对应的值", at)
	}
	return nil
}

// ReplaceLamp replaces the luminaire (possibly with a different model) and
// resets the cumulative hour meter.
func (e *Engine) ReplaceLamp(lampID, modelID string, at time.Time) error {
	e.mu.Lock()
	l, ok := e.Lamps[lampID]
	if !ok {
		e.mu.Unlock()
		return fmt.Errorf("lamp %q not found", lampID)
	}
	if _, ok := e.Models[modelID]; !ok {
		e.mu.Unlock()
		return fmt.Errorf("model %q not found", modelID)
	}
	oldModel := l.ModelID
	l.ModelID = modelID
	l.InstalledAt = at
	l.HoursLit = 0
	l.Fault = false
	l.FaultSince = nil
	e.BundleVersion++
	e.mu.Unlock()
	e.AddEvent("replace", fmt.Sprintf("更换灯具：%s", lampID),
		fmt.Sprintf("型号 %s → %s，点亮小时数清零，按新光衰曲线换算功率", oldModel, modelID), at)
	return nil
}

// AddPole appends a new pole/lamp to a road and regenerates its plan.
func (e *Engine) AddPole(roadID string, l *domain.Lamp, at time.Time) error {
	e.mu.Lock()
	r, ok := e.Roads[roadID]
	if !ok {
		e.mu.Unlock()
		return fmt.Errorf("road %q not found", roadID)
	}
	l.RoadID = roadID
	l.PoleIndex = len(r.PoleIDs)
	if l.Timezone == "" {
		l.Timezone = r.Timezone
	}
	e.Lamps[l.ID] = l
	r.PoleIDs = append(r.PoleIDs, l.ID)
	r.TopoVersion++
	e.BundleVersion++
	e.mu.Unlock()
	e.RegenerateRoadPlans(roadID, at)
	e.AddEvent("topology", fmt.Sprintf("路段 %s 新增灯杆 %s", roadID, l.ID), "杆序变化，熄灯方案已重新排定（版本+1）", at)
	return nil
}

// AddCrosswalk inserts a crosswalk between PoleIDs[between] and [between+1].
func (e *Engine) AddCrosswalk(roadID, id string, between int, at time.Time) error {
	e.mu.Lock()
	r, ok := e.Roads[roadID]
	if !ok {
		e.mu.Unlock()
		return fmt.Errorf("road %q not found", roadID)
	}
	if between < 0 || between >= len(r.PoleIDs)-1 {
		e.mu.Unlock()
		return fmt.Errorf("crosswalk between index %d out of range (poles=%d)", between, len(r.PoleIDs))
	}
	r.Crosswalks = append(r.Crosswalks, domain.Crosswalk{ID: id, Between: between})
	r.TopoVersion++
	e.BundleVersion++
	e.mu.Unlock()
	e.RegenerateRoadPlans(roadID, at)
	e.AddEvent("topology", fmt.Sprintf("路段 %s 增设人行横道 %s", roadID, id),
		fmt.Sprintf("横道位于第 %d/%d 杆之间，两边灯具强制常亮，方案重排", between, between+1), at)
	return nil
}

// PublishConfig upserts a document and logs the change.
func (e *Engine) PublishConfig(doc *domain.ConfigDoc, at time.Time, summary string) {
	e.UpsertDoc(doc)
	e.AddEvent("config", "配置发布："+doc.Title, summary, at)
}

// ---- web bootstrap view ----

// RoadView is a road plus derived counts and available plan weeks.
type RoadView struct {
	domain.Road
	PoleCount     int      `json:"pole_count"`
	CrosswalkCount int     `json:"crosswalk_count"`
	PlanWeeks     []string `json:"plan_weeks"`
}

// LampSummary is the list-row projection.
type LampSummary struct {
	*domain.Lamp
	RoadName     string   `json:"road_name"`
	DistrictName string   `json:"district_name"`
	ModelName    string   `json:"model_name"`
	GroupIDs     []string `json:"group_ids"`
	GroupNames   []string `json:"group_names"`
}

// GroupView is the group management projection.
type GroupView struct {
	*domain.Group
	RuleText    string   `json:"rule_text"`
	MemberCount int      `json:"member_count"`
	MemberIDs   []string `json:"member_ids"`
}

// WorldView is the bootstrap payload for the web UI.
type WorldView struct {
	GeneratedAt   time.Time      `json:"generated_at"`
	BundleVersion int            `json:"bundle_version"`
	Districts     []domain.District `json:"districts"`
	Roads         []RoadView      `json:"roads"`
	Lamps         []LampSummary   `json:"lamps"`
	Models        []domain.LampModel `json:"models"`
	Groups        []GroupView      `json:"groups"`
	Holidays      []domain.Holiday `json:"holidays"`
	Events        []Event          `json:"events"`
}

// World builds the bootstrap view.
func (e *Engine) World() WorldView {
	at := e.now()
	e.mu.RLock()
	defer e.mu.RUnlock()

	w := WorldView{GeneratedAt: at, BundleVersion: e.BundleVersion}
	dids := make([]string, 0, len(e.Districts))
	for id := range e.Districts {
		dids = append(dids, id)
	}
	sort.Strings(dids)
	for _, id := range dids {
		w.Districts = append(w.Districts, *e.Districts[id])
	}
	mids := make([]string, 0, len(e.Models))
	for id := range e.Models {
		mids = append(mids, id)
	}
	sort.Strings(mids)
	for _, id := range mids {
		w.Models = append(w.Models, *e.Models[id])
	}
	hols := append([]domain.Holiday(nil), e.Holidays...)
	sort.Slice(hols, func(i, j int) bool { return hols[i].From < hols[j].From })
	w.Holidays = hols

	rids := make([]string, 0, len(e.Roads))
	for id := range e.Roads {
		rids = append(rids, id)
	}
	sort.Strings(rids)
	for _, id := range rids {
		r := e.Roads[id]
		rv := RoadView{Road: *r, PoleCount: len(r.PoleIDs), CrosswalkCount: len(r.Crosswalks)}
		for wk := range e.Plans[id] {
			rv.PlanWeeks = append(rv.PlanWeeks, wk)
		}
		sort.Strings(rv.PlanWeeks)
		w.Roads = append(w.Roads, rv)
	}

	lids := make([]string, 0, len(e.Lamps))
	for id := range e.Lamps {
		lids = append(lids, id)
	}
	sort.Strings(lids)
	for _, id := range lids {
		l := e.Lamps[id]
		ls := LampSummary{Lamp: l}
		if r := e.Roads[l.RoadID]; r != nil {
			ls.RoadName = r.Name
			if d := e.Districts[r.DistrictID]; d != nil {
				ls.DistrictName = d.Name
			}
		}
		if m := e.Models[l.ModelID]; m != nil {
			ls.ModelName = m.Name
		}
		ctx := groups.EvalCtx{At: at}
		if r := e.Roads[l.RoadID]; r != nil {
			ctx.Road = r
			ctx.RoadName = r.Name
			if d := e.Districts[r.DistrictID]; d != nil {
				ctx.DistrictName = d.Name
			}
		}
		if m := e.Models[l.ModelID]; m != nil {
			ctx.ModelName = m.Name
		}
		ms := groups.MembershipsForLamp(sortedGroups(e.Groups), l, ctx)
		for _, m := range ms {
			ls.GroupIDs = append(ls.GroupIDs, m.Group.ID)
			ls.GroupNames = append(ls.GroupNames, m.Group.Name)
		}
		w.Lamps = append(w.Lamps, ls)
	}

	gids := make([]string, 0, len(e.Groups))
	for id := range e.Groups {
		gids = append(gids, id)
	}
	sort.Slice(gids, func(i, j int) bool { return e.Groups[gids[i]].Precedence < e.Groups[gids[j]].Precedence })
	for _, id := range gids {
		g := e.Groups[id]
		gv := GroupView{Group: g}
		gv.RuleText = groups.RuleDescription(g.Rule,
			func(rid string) string { if r := e.Roads[rid]; r != nil { return r.Name }; return rid },
			func(did string) string { if d := e.Districts[did]; d != nil { return d.Name }; return did },
			func(mid string) string { if m := e.Models[mid]; m != nil { return m.Name }; return mid })
		memberSet := map[string]bool{}
		memberSetManual := map[string]bool{}
		for _, mid := range g.ManualMembers {
			memberSet[mid] = true
			memberSetManual[mid] = true
		}
		for lid, l := range e.Lamps {
			ok, _ := groups.Matches(g, l, groups.EvalCtx{At: at, Road: e.Roads[l.RoadID]})
			if ok {
				memberSet[lid] = true
			}
		}
		for mid := range memberSet {
			gv.MemberIDs = append(gv.MemberIDs, mid)
		}
		sort.Strings(gv.MemberIDs)
		gv.MemberCount = len(gv.MemberIDs)
		_ = memberSetManual
		w.Groups = append(w.Groups, gv)
	}

	w.Events = append([]Event{}, e.Events...)
	sort.Slice(w.Events, func(i, j int) bool { return w.Events[i].Seq > w.Events[j].Seq })
	return w
}

// RecordEvent is exported for the server/admin layer.
func (e *Engine) RecordEvent(kind, title, detail string, at time.Time) Event {
	return e.AddEvent(kind, title, detail, at)
}

// GetRoad returns a road by ID (nil if absent).
func (e *Engine) GetRoad(id string) *domain.Road {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.Roads[id]
}

// GetLamp returns a lamp by ID (nil if absent). Callers that read mutable
// fields across goroutines should use LampSnapshot.
func (e *Engine) GetLamp(id string) *domain.Lamp {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.Lamps[id]
}

// LampSnapshot returns a value copy of the lamp (including its Tags map)
// safe to read without holding the engine lock.
func (e *Engine) LampSnapshot(id string) (domain.Lamp, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	l, ok := e.Lamps[id]
	if !ok {
		return domain.Lamp{}, false
	}
	cp := *l
	if l.Tags != nil {
		cp.Tags = map[string]string{}
		for k, v := range l.Tags {
			cp.Tags[k] = v
		}
	}
	return cp, true
}
