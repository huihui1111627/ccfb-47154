// Package domain holds the core configuration-center domain types shared by
// the server engine, the device client library, the simulated controllers,
// the web API and the self-test harness.
package domain

import "time"

// Coord is a WGS84 coordinate. Longitude is east-positive.
type Coord struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

// Layer is a configuration hierarchy level, low precedence first.
type Layer string

const (
	LayerCity     Layer = "city"     // 全市默认值
	LayerDistrict Layer = "district" // 区
	LayerRoad     Layer = "road"     // 路段
	LayerGroup    Layer = "group"    // 分组（手工名单或条件规则）
	LayerLight    Layer = "light"    // 单盏灯
)

// LayerRank gives the static precedence order used for display and for
// collecting candidate documents. Group ordering among overlapping groups is
// governed by Group.Precedence.
func LayerRank(l Layer) int {
	switch l {
	case LayerCity:
		return 10
	case LayerDistrict:
		return 20
	case LayerRoad:
		return 30
	case LayerGroup:
		return 40
	case LayerLight:
		return 50
	default:
		return 0
	}
}

// TimePoint is a boundary expressed either as a fixed local clock minute or as
// a solar-relative point (sunrise/sunset plus an offset in minutes).
type TimePoint struct {
	// Kind is "clock" or "solar".
	Kind string `json:"kind"`
	// ClockMin is minutes after local midnight for Kind=="clock" (0..1439).
	ClockMin int `json:"clock_min,omitempty"`
	// Anchor is "sunrise", "sunset" or "solar_noon" for Kind=="solar".
	Anchor string `json:"anchor,omitempty"`
	// OffsetMin is added to the resolved anchor instant (signed minutes).
	OffsetMin int `json:"offset_min,omitempty"`
	// FallbackMin is used when the solar anchor does not exist that day
	// (polar day / polar night), keeping the schedule deterministic.
	FallbackMin int `json:"fallback_min,omitempty"`
}

// Segment is one continuous period of a day program. Segments tile the local
// day [0,1440) after all TimePoints are resolved for the date.
type Segment struct {
	ID    string    `json:"id"`
	Label string    `json:"label"`
	Role  string    `json:"role,omitempty"` // "late_off" marks the 后半夜隔盏熄灯 window
	Start TimePoint `json:"start"`
	End   TimePoint `json:"end"`
	On    bool      `json:"on"`
	// Lux is the target road-surface illuminance (lux) while On. The device
	// converts this to power through the lamp model's decay curve.
	Lux float64 `json:"lux"`
}

// Day-kind selectors for program rows.
const (
	DayAny     = "any"
	DayWorkday = "workday"
	DayWeekend = "weekend"
	DayHoliday = "holiday"
)

// ProgramRow is one date-range / day-kind / weekday scoped table row.
type ProgramRow struct {
	ID        string    `json:"id"`
	ValidFrom string    `json:"valid_from"` // YYYY-MM-DD inclusive
	ValidTo   string    `json:"valid_to"`   // YYYY-MM-DD inclusive; empty = open ended
	DayKinds  []string  `json:"day_kinds,omitempty"`
	Weekdays  []int     `json:"weekdays,omitempty"` // 0=Sunday ... 6=Saturday; empty = all
	Segments  []Segment `json:"segments"`
}

// ProgramSpec is the date+period table下发 to devices.
type ProgramSpec struct {
	Rows []ProgramRow `json:"rows"`
}

// SensorPolicy describes the optional ambient-light turn-on condition.
type SensorPolicy struct {
	Enabled bool `json:"enabled"`
	// LuxThreshold: turn-on allowed when ambient lux is at or below this.
	LuxThreshold float64 `json:"lux_threshold"`
	// EarliestBeforeSunsetMin clamps the sensor trigger: never earlier than
	// this many minutes before sunset (the "不早于日落前半小时" rule).
	EarliestBeforeSunsetMin int `json:"earliest_before_sunset_min"`
}

// CompensationPolicy configures fault neighbour boost.
type CompensationPolicy struct {
	Enabled bool `json:"enabled"`
	// BoostLux is the road-mandated target illuminance for recruited lamps.
	BoostLux float64 `json:"boost_lux"`
	// MaxSearch limits how many poles outward to search on each side when the
	// immediate neighbours are themselves faulty; 0 means search to road end.
	MaxSearch int `json:"max_search"`
}

// OffPlanPolicy configures the server-generated alternating-off plan.
type OffPlanPolicy struct {
	Enabled bool `json:"enabled"`
	// MaxConsecutiveOff is the safety bound (requirement: never more than 2).
	MaxConsecutiveOff int `json:"max_consecutive_off"`
	// ProtectCrosswalk keeps lamps on both sides of every crosswalk lit.
	ProtectCrosswalk bool `json:"protect_crosswalk"`
	// RotateWeekly balances off nights across the week.
	RotateWeekly bool `json:"rotate_weekly"`
}

// HolidayBrightness scales segment illuminance on holiday dates. This is the
// item whose city-level change used to silently fail on overridden main roads.
type HolidayBrightness struct {
	Enabled  bool    `json:"enabled"`
	LuxScale float64 `json:"lux_scale"`
}

// ConfigValues is the set of configurable items carried by a ConfigDoc.
// Each pointer is an independent config item; resolution takes the first
// non-nil value walking low->high precedence.
type ConfigValues struct {
	Program            *ProgramSpec        `json:"program,omitempty"`
	Sensor             *SensorPolicy       `json:"sensor,omitempty"`
	Compensation       *CompensationPolicy `json:"compensation,omitempty"`
	OffPlan            *OffPlanPolicy      `json:"offplan,omitempty"`
	HolidayBrightness  *HolidayBrightness  `json:"holiday_brightness,omitempty"`
}

// ConfigDoc is one layer's configuration document for one scope.
type ConfigDoc struct {
	ID        string        `json:"id"`
	Layer     Layer         `json:"layer"`
	ScopeID   string        `json:"scope_id"` // "city" | districtID | roadID | groupID | lampID
	Title     string        `json:"title"`
	Values    ConfigValues  `json:"values"`
	Version   int           `json:"version"`
	UpdatedAt time.Time     `json:"updated_at"`
}

// District is an administrative district.
type District struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Crosswalk sits between two adjacent poles: Between is the index of the left
// pole in Road.PoleIDs; the lamps at Between and Between+1 are protected.
type Crosswalk struct {
	ID      string `json:"id"`
	Between int    `json:"between"`
}

// Road is a pole-ordered street segment. PoleIDs is the canonical lamp order.
type Road struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	DistrictID string      `json:"district_id"`
	Coord      Coord       `json:"coord"`
	Timezone   string      `json:"timezone"` // IANA zone, e.g. Asia/Shanghai
	PoleIDs    []string    `json:"pole_ids"`
	Crosswalks []Crosswalk `json:"crosswalks"`
	TopoVersion int        `json:"topo_version"`
	CreatedAt  time.Time   `json:"created_at"`
}

// Lamp is one physical street-light controller/luminaire.
type Lamp struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	RoadID      string            `json:"road_id"`
	PoleIndex   int               `json:"pole_index"`
	Coord       Coord             `json:"coord"`
	Timezone    string            `json:"timezone"`
	ModelID     string            `json:"model_id"`
	InstalledAt time.Time         `json:"installed_at"`
	// HoursLit is the cumulative powered-on hours reported by the device
	// meter (reset to zero on luminaire replacement).
	HoursLit   float64           `json:"hours_lit"`
	HasSensor  bool              `json:"has_sensor"`
	Tags       map[string]string `json:"tags,omitempty"`
	Fault      bool              `json:"fault"`
	FaultSince *time.Time        `json:"fault_since,omitempty"`
}

// DecayPoint is one point of a model's lumen-depreciation curve: after
// Hours of cumulative lighting, the luminaire retains Retention of its new
// luminous flux (piecewise linear interpolation).
type DecayPoint struct {
	Hours     float64 `json:"hours"`
	Retention float64 `json:"retention"`
}

// LampModel is a luminaire product model with photometric + decay data.
type LampModel struct {
	ID          string       `json:"id"`
	Name        string       `json:"name"`
	RatedPowerW float64      `json:"rated_power_w"`
	// LuxPerWatt is the road illuminance (lux) delivered per watt at the
	// target point by a brand-new luminaire at rated photometric setup.
	LuxPerWatt float64      `json:"lux_per_watt"`
	Decay      []DecayPoint `json:"decay"`
}

// Holiday is a inclusive date-range holiday (statutory or city light event).
type Holiday struct {
	Name  string `json:"name"`
	From  string `json:"from"` // YYYY-MM-DD
	To    string `json:"to"`   // YYYY-MM-DD
}

// GroupRule defines a dynamic group by lamp attributes. Every non-empty
// condition must match (AND).
type GroupRule struct {
	RoadID      string `json:"road_id,omitempty"`
	DistrictID  string `json:"district_id,omitempty"`
	ModelID     string `json:"model_id,omitempty"`
	HasSensor   *bool  `json:"has_sensor,omitempty"`
	MaxAgeYears float64 `json:"max_age_years,omitempty"` // installed age strictly < this
	MinAgeYears float64 `json:"min_age_years,omitempty"`  // installed age >= this
	TagKey      string `json:"tag_key,omitempty"`
	TagValue    string `json:"tag_value,omitempty"`
}

// Group is a manual member list and/or a dynamic rule. Precedence orders
// overlapping groups at the same configuration layer (smaller wins).
type Group struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	Precedence    int        `json:"precedence"`
	ManualMembers []string   `json:"manual_members,omitempty"`
	Rule          *GroupRule `json:"rule,omitempty"`
}

// OffNight is one night's assigned off-set for a road plan.
type OffNight struct {
	Date       string   `json:"date"` // YYYY-MM-DD (the night starting that calendar day)
	OffLampIDs []string `json:"off_lamp_ids"`
}

// OffPlan is a server-generated weekly alternating-off schedule for a road.
type OffPlan struct {
	RoadID    string     `json:"road_id"`
	WeekStart string     `json:"week_start"` // Monday YYYY-MM-DD
	Version   int        `json:"version"`
	Nights    []OffNight `json:"nights"` // len 7, Mon..Sun
	GeneratedAt time.Time `json:"generated_at"`
}

// LuxSample is one ambient-light report from a sensor lamp.
type LuxSample struct {
	T   time.Time `json:"t"`
	Lux float64   `json:"lux"`
}

// OverlayRange is a concrete time range pushed to one device as a runtime
// override (fault compensation). It is computed by the server from the
// current fault set and current configuration, so mid-compensation config
// changes are reflected after the next sync.
type OverlayRange struct {
	Date         string  `json:"date"`
	StartMin     float64 `json:"start_min"` // local minutes
	EndMin       float64 `json:"end_min"`
	Lux          float64 `json:"lux"` // override target lux; 0 forces off
	Reason       string  `json:"reason"`
	SourceLampID string  `json:"source_lamp_id,omitempty"`
}

// DeviceBundle is everything a controller needs to run autonomously offline.
// It is the exact payload served by GET /api/device/{id}/bundle and stored in
// the device client library cache.
type DeviceBundle struct {
	SchemaVersion int                `json:"schema_version"`
	LampID        string             `json:"lamp_id"`
	BundleVersion int                `json:"bundle_version"`
	GeneratedAt   time.Time          `json:"generated_at"`
	Coord         Coord              `json:"coord"`
	Timezone      string             `json:"timezone"`
	HasSensor     bool               `json:"has_sensor"`
	Model         LampModel          `json:"model"`
	Program       *ProgramSpec       `json:"program"`
	Sensor        *SensorPolicy      `json:"sensor"`
	Compensation  *CompensationPolicy `json:"compensation"`
	OffPlanPolicy *OffPlanPolicy     `json:"offplan_policy"`
	Holiday       *HolidayBrightness `json:"holiday_brightness"`
	Holidays      []Holiday          `json:"holidays"`
	OffPlan       *OffPlan           `json:"off_plan,omitempty"`
	Overlays      []OverlayRange     `json:"overlays"`
}

// DeviceStatus is a periodic status report from a simulated/real controller.
type DeviceStatus struct {
	LampID     string    `json:"lamp_id"`
	At         time.Time `json:"at"`
	On         bool      `json:"on"`
	TargetLux  float64   `json:"target_lux"`
	PowerW     float64   `json:"power_w"`
	HoursLit   float64   `json:"hours_lit"`
	Fault      bool      `json:"fault"`
	SensorLux  *float64  `json:"sensor_lux,omitempty"`
}
