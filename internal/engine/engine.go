// Package engine is the configuration center core: it stores the layered
// configuration world, resolves every config item for a lamp with full
// provenance, computes fault compensation overlays and device bundles, and
// builds the trace DTO consumed by the web UI and the self-test.
package engine

import (
	"fmt"
	"math"
	"sort"
	"sync"
	"time"

	"streetlight/internal/domain"
	"streetlight/internal/groups"
	"streetlight/internal/schedule"
)

// Item keys for the five resolvable configuration items.
const (
	ItemProgram       = "program"
	ItemSensor        = "sensor"
	ItemCompensation  = "compensation"
	ItemOffPlan       = "offplan"
	ItemHoliday       = "holiday_brightness"
)

// Event is an auditable scenario/admin event shown in the web UI log.
type Event struct {
	Seq   int       `json:"seq"`
	At    time.Time `json:"at"`
	Kind  string    `json:"kind"`
	Title string    `json:"title"`
	Detail string   `json:"detail,omitempty"`
}

// Engine is the in-process configuration center.
type Engine struct {
	mu sync.RWMutex

	Districts map[string]*domain.District
	Roads     map[string]*domain.Road
	Lamps     map[string]*domain.Lamp
	Models    map[string]*domain.LampModel
	Groups    map[string]*domain.Group
	Holidays  []domain.Holiday

	// DocsByScope key = layer + "/" + scopeID.
	DocsByScope map[string]*domain.ConfigDoc
	// DocList preserves insertion order for listing.
	DocList []*domain.ConfigDoc

	// Plans keyed by roadID -> weekStart(YYYY-MM-DD) -> plan.
	Plans        map[string]map[string]*domain.OffPlan
	PlanVersion  map[string]int
	Reports      map[string][]domain.LuxSample

	Events        []Event
	Seq           int
	BundleVersion int
	Clock         func() time.Time
}

// New creates an empty engine.
func New() *Engine {
	return &Engine{
		Districts:   map[string]*domain.District{},
		Roads:       map[string]*domain.Road{},
		Lamps:       map[string]*domain.Lamp{},
		Models:      map[string]*domain.LampModel{},
		Groups:      map[string]*domain.Group{},
		DocsByScope: map[string]*domain.ConfigDoc{},
		Plans:       map[string]map[string]*domain.OffPlan{},
		PlanVersion: map[string]int{},
		Reports:     map[string][]domain.LuxSample{},
		Clock:       time.Now,
	}
}

func (e *Engine) now() time.Time {
	if e.Clock != nil {
		return e.Clock()
	}
	return time.Now()
}

// ScopeKey builds the DocsByScope key.
func ScopeKey(layer domain.Layer, scopeID string) string {
	return string(layer) + "/" + scopeID
}

// UpsertDoc inserts or replaces a scope document and bumps the bundle version.
func (e *Engine) UpsertDoc(doc *domain.ConfigDoc) {
	e.mu.Lock()
	defer e.mu.Unlock()
	key := ScopeKey(doc.Layer, doc.ScopeID)
	if old, ok := e.DocsByScope[key]; ok {
		doc.Version = old.Version + 1
		// replace in DocList
		for i, d := range e.DocList {
			if d.ID == old.ID || (d.Layer == doc.Layer && d.ScopeID == doc.ScopeID) {
				e.DocList[i] = doc
				break
			}
		}
	} else {
		if doc.Version == 0 {
			doc.Version = 1
		}
		e.DocList = append(e.DocList, doc)
	}
	if doc.UpdatedAt.IsZero() {
		doc.UpdatedAt = e.now()
	}
	e.DocsByScope[key] = doc
	e.BundleVersion++
}

// Doc returns the document for a layer/scope, or nil.
func (e *Engine) Doc(layer domain.Layer, scopeID string) *domain.ConfigDoc {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.DocsByScope[ScopeKey(layer, scopeID)]
}

// AddEvent appends an audit event.
func (e *Engine) AddEvent(kind, title, detail string, at time.Time) Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.Seq++
	ev := Event{Seq: e.Seq, At: at, Kind: kind, Title: title, Detail: detail}
	e.Events = append(e.Events, ev)
	return ev
}

// EventsCopy returns a copy of the event log (newest first is applied by caller).
func (e *Engine) EventsCopy() []Event {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]Event, len(e.Events))
	copy(out, e.Events)
	return out
}

// ---- defaults used when no document provides an item ----

func DefaultSensor() *domain.SensorPolicy {
	return &domain.SensorPolicy{Enabled: false, LuxThreshold: 40, EarliestBeforeSunsetMin: 30}
}
func DefaultCompensation() *domain.CompensationPolicy {
	return &domain.CompensationPolicy{Enabled: true, BoostLux: 40, MaxSearch: 6}
}
func DefaultOffPlanPolicy() *domain.OffPlanPolicy {
	return &domain.OffPlanPolicy{Enabled: true, MaxConsecutiveOff: offplanDefaultMax, ProtectCrosswalk: true, RotateWeekly: true}
}
func DefaultHoliday() *domain.HolidayBrightness {
	return &domain.HolidayBrightness{Enabled: false, LuxScale: 1}
}

const offplanDefaultMax = 2

// Source identifies the winning document for an item.
type Source struct {
	Layer              domain.Layer `json:"layer"`
	ScopeID            string       `json:"scope_id"`
	DocID              string       `json:"doc_id"`
	Title              string       `json:"title"`
	ChainIndex         int          `json:"chain_index"`
	GroupReasons       []string     `json:"group_reasons,omitempty"`
}

// Candidate is one chain entry's contribution to an item.
type Candidate struct {
	Layer      domain.Layer `json:"layer"`
	ScopeID    string       `json:"scope_id"`
	Title      string       `json:"title"`
	DocID      string       `json:"doc_id,omitempty"`
	HasValue   bool         `json:"has_value"`
	Selected   bool         `json:"selected"`
	Reasons    []string     `json:"group_reasons,omitempty"`
}

// ItemTrace is the per-config-item final value and derivation.
type ItemTrace struct {
	Key        string     `json:"key"`
	Title      string     `json:"title"`
	Value      any        `json:"value"`
	IsDefault  bool       `json:"is_default"`
	Winner     *Source    `json:"winner"`
	Candidates []Candidate `json:"candidates"`
	Explanation string    `json:"explanation"`
}

// ChainStep is one ordered scope in the resolution chain.
type ChainStep struct {
	Index   int          `json:"index"`
	Layer   domain.Layer `json:"layer"`
	ScopeID string       `json:"scope_id"`
	Title   string       `json:"title"`
	DocID   string       `json:"doc_id,omitempty"`
	Reasons []string     `json:"group_reasons,omitempty"`
}

// ResolvedConfig is the full resolution result for one lamp at an instant.
type ResolvedConfig struct {
	LampID       string                    `json:"lamp_id"`
	At           time.Time                 `json:"at"`
	Chain        []ChainStep               `json:"chain"`
	Items        []ItemTrace               `json:"items"`
	Program      *domain.ProgramSpec       `json:"program"`
	ProgramWin   *Source                   `json:"program_winner"`
	Sensor       *domain.SensorPolicy      `json:"sensor"`
	SensorWin    *Source                   `json:"sensor_winner"`
	Compensation *domain.CompensationPolicy `json:"compensation"`
	CompWin      *Source                   `json:"compensation_winner"`
	OffPlan      *domain.OffPlanPolicy      `json:"offplan_policy"`
	OffWin       *Source                   `json:"offplan_winner"`
	Holiday      *domain.HolidayBrightness `json:"holiday_brightness"`
	HolidayWin   *Source                   `json:"holiday_winner"`
	Memberships  []groups.Membership       `json:"memberships"`
}

// chainEntry is internal: a candidate scope with its doc (may be nil).
type chainEntry struct {
	step   ChainStep
	doc    *domain.ConfigDoc
	member *groups.Membership
	rank   float64 // override precedence; higher wins
}

func (e *Engine) groupCtx(lamp *domain.Lamp, at time.Time) groups.EvalCtx {
	road := e.Roads[lamp.RoadID]
	ctx := groups.EvalCtx{At: at, Road: road}
	if road != nil {
		ctx.RoadName = road.Name
		if d := e.Districts[road.DistrictID]; d != nil {
			ctx.DistrictName = d.Name
		}
	}
	if m := e.Models[lamp.ModelID]; m != nil {
		ctx.ModelName = m.Name
	}
	return ctx
}

// Chain builds the ordered low->high precedence scope chain for a lamp.
func (e *Engine) Chain(lamp *domain.Lamp, at time.Time) []chainEntry {
	var chain []chainEntry
	add := func(layer domain.Layer, scopeID, title string, member *groups.Membership) {
		doc := e.DocsByScope[ScopeKey(layer, scopeID)]
		step := ChainStep{Index: len(chain), Layer: layer, ScopeID: scopeID, Title: title}
		if doc != nil {
			step.DocID = doc.ID
		}
		if member != nil {
			step.Reasons = member.Reasons
		}
		// Base rank is the layer precedence; within the group layer a
		// smaller Group.Precedence ("事先定好的先后") wins by a tiny tie
		// breaker that never leaves the group band.
		rank := float64(domain.LayerRank(layer))
		if member != nil {
			rank -= float64(member.Group.Precedence) * 1e-6
		}
		chain = append(chain, chainEntry{step: step, doc: doc, member: member, rank: rank})
	}

	add(domain.LayerCity, "city", "全市默认配置", nil)
	if road := e.Roads[lamp.RoadID]; road != nil {
		if d := e.Districts[road.DistrictID]; d != nil {
			add(domain.LayerDistrict, d.ID, "区默认 · "+d.Name, nil)
		} else if road.DistrictID != "" {
			add(domain.LayerDistrict, road.DistrictID, "区默认 · "+road.DistrictID, nil)
		}
		add(domain.LayerRoad, road.ID, "路段配置 · "+road.Name, nil)
	}
	memberships := groups.MembershipsForLamp(sortedGroups(e.Groups), lamp, e.groupCtx(lamp, at))
	for i := range memberships {
		m := memberships[i]
		add(domain.LayerGroup, m.Group.ID, "分组 · "+m.Group.Name+"（先后次序 "+itoa(m.Group.Precedence)+"）", &memberships[i])
	}
	add(domain.LayerLight, lamp.ID, "单灯配置 · "+lamp.Name, nil)
	return chain
}

func sortedGroups(m map[string]*domain.Group) []*domain.Group {
	out := make([]*domain.Group, 0, len(m))
	for _, g := range m {
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Precedence < out[j].Precedence })
	return out
}

// itemGetter extracts an item pointer from a doc values.
type itemGetter func(v domain.ConfigValues) any

func itemPresent(doc *domain.ConfigDoc, key string) (any, bool) {
	if doc == nil {
		return nil, false
	}
	switch key {
	case ItemProgram:
		return doc.Values.Program, doc.Values.Program != nil
	case ItemSensor:
		return doc.Values.Sensor, doc.Values.Sensor != nil
	case ItemCompensation:
		return doc.Values.Compensation, doc.Values.Compensation != nil
	case ItemOffPlan:
		return doc.Values.OffPlan, doc.Values.OffPlan != nil
	case ItemHoliday:
		return doc.Values.HolidayBrightness, doc.Values.HolidayBrightness != nil
	}
	return nil, false
}

var itemTitles = map[string]string{
	ItemProgram:      "开关灯时间表（日期/时段表）",
	ItemSensor:       "光照传感器开灯条件",
	ItemCompensation: "故障相邻补光策略",
	ItemOffPlan:      "后半夜隔盏熄灯方案策略",
	ItemHoliday:      "节假日亮度系数",
}

// Resolve computes the final value and provenance of every item for a lamp.
func (e *Engine) Resolve(lampID string, at time.Time) (*ResolvedConfig, error) {
	e.mu.RLock()
	lamp, ok := e.Lamps[lampID]
	if !ok {
		e.mu.RUnlock()
		return nil, fmt.Errorf("lamp %q not found", lampID)
	}
	chain := e.Chain(lamp, at)
	memberships := groups.MembershipsForLamp(sortedGroups(e.Groups), lamp, e.groupCtx(lamp, at))
	e.mu.RUnlock()

	rc := &ResolvedConfig{LampID: lampID, At: at, Memberships: memberships}
	for _, ce := range chain {
		rc.Chain = append(rc.Chain, ce.step)
	}

	keys := []string{ItemProgram, ItemSensor, ItemCompensation, ItemOffPlan, ItemHoliday}
	for _, key := range keys {
		it := ItemTrace{Key: key, Title: itemTitles[key]}
		// The winner is the providing candidate with the highest precedence
		// rank (layer order; within groups the smallest Precedence wins).
		winIdx := -1
		bestRank := math.Inf(-1)
		for i := range chain {
			if _, present := itemPresent(chain[i].doc, key); present && chain[i].rank > bestRank {
				bestRank = chain[i].rank
				winIdx = i
			}
		}
		var winner *chainEntry
		for i := range chain {
			ce := &chain[i]
			_, present := itemPresent(ce.doc, key)
			cand := Candidate{
				Layer: ce.step.Layer, ScopeID: ce.step.ScopeID,
				Title: ce.step.Title, DocID: ce.step.DocID, HasValue: present,
				Reasons: ce.step.Reasons, Selected: i == winIdx,
			}
			if i == winIdx {
				src := Source{
					Layer: ce.step.Layer, ScopeID: ce.step.ScopeID, DocID: ce.step.DocID,
					Title: ce.step.Title, ChainIndex: i, GroupReasons: ce.step.Reasons,
				}
				it.Winner = &src
				winner = ce
			}
			it.Candidates = append(it.Candidates, cand)
		}

		switch key {
		case ItemProgram:
			if winner != nil {
				rc.Program = winner.doc.Values.Program
				rc.ProgramWin = it.Winner
				it.Value = rc.Program
				it.Explanation = fmt.Sprintf("沿优先级链找到第一个下发了时间表的文档：%s", it.Winner.Title)
			} else {
				rc.Program = schedule.DefaultProgram()
				it.Value = rc.Program
				it.IsDefault = true
				it.Explanation = "所有层级都没有时间表，使用内置默认表（日落开/日出后30分关）"
			}
		case ItemSensor:
			if winner != nil {
				rc.Sensor = winner.doc.Values.Sensor
				rc.SensorWin = it.Winner
				it.Value = rc.Sensor
				it.Explanation = "传感器策略取自 " + it.Winner.Title
			} else {
				rc.Sensor = DefaultSensor()
				it.Value = rc.Sensor
				it.IsDefault = true
				it.Explanation = "未配置传感器策略，默认关闭"
			}
		case ItemCompensation:
			if winner != nil {
				rc.Compensation = winner.doc.Values.Compensation
				rc.CompWin = it.Winner
				it.Value = rc.Compensation
				it.Explanation = "补光策略取自 " + it.Winner.Title
			} else {
				rc.Compensation = DefaultCompensation()
				it.Value = rc.Compensation
				it.IsDefault = true
				it.Explanation = "未配置补光策略，使用内置默认（补到40lux、每侧最多向外找6杆）"
			}
		case ItemOffPlan:
			if winner != nil {
				rc.OffPlan = winner.doc.Values.OffPlan
				rc.OffWin = it.Winner
				it.Value = rc.OffPlan
				it.Explanation = "熄灯策略取自 " + it.Winner.Title
			} else {
				rc.OffPlan = DefaultOffPlanPolicy()
				it.Value = rc.OffPlan
				it.IsDefault = true
				it.Explanation = "未配置熄灯策略，使用内置默认（最多连熄2盏、保护横道、按周轮换）"
			}
		case ItemHoliday:
			if winner != nil {
				rc.Holiday = winner.doc.Values.HolidayBrightness
				rc.HolidayWin = it.Winner
				it.Value = rc.Holiday
				it.Explanation = "节假日亮度系数取自 " + it.Winner.Title
			} else {
				rc.Holiday = DefaultHoliday()
				it.Value = rc.Holiday
				it.IsDefault = true
				it.Explanation = "未配置节假日亮度，默认不缩放"
			}
		}
		rc.Items = append(rc.Items, it)
	}
	return rc, nil
}

// SortedLampIDs returns lamp IDs in road pole order then any orphan lamps.
func (e *Engine) SortedLampIDs() []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	seen := map[string]bool{}
	var out []string
	roads := make([]*domain.Road, 0, len(e.Roads))
	for _, r := range e.Roads {
		roads = append(roads, r)
	}
	sort.Slice(roads, func(i, j int) bool { return roads[i].ID < roads[j].ID })
	for _, r := range roads {
		for _, id := range r.PoleIDs {
			if _, ok := e.Lamps[id]; ok && !seen[id] {
				out = append(out, id)
				seen[id] = true
			}
		}
	}
	// orphans
	ids := make([]string, 0, len(e.Lamps))
	for id := range e.Lamps {
		if !seen[id] {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	out = append(out, ids...)
	return out
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
