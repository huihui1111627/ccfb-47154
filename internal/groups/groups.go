// Package groups evaluates manual membership lists and attribute-based
// dynamic group rules. Membership is always computed live against lamp
// attributes and the evaluation instant, so attribute changes and the
// three-year installation anniversary automatically move lamps in/out.
package groups

import (
	"fmt"
	"math"
	"sort"
	"time"

	"streetlight/internal/domain"
)

// YearsPerYear is the average year length used for age calculations.
const daysPerYear = 365.25

// EvalCtx supplies the resolved context a rule is evaluated against.
type EvalCtx struct {
	At           time.Time
	Road         *domain.Road
	RoadName     string
	DistrictName string
	ModelName    string
}

// AgeYears returns the lamp's age in average years at the context instant
// (used for human-readable reasons).
func AgeYears(lamp *domain.Lamp, at time.Time) float64 {
	return at.Sub(lamp.InstalledAt).Hours() / (24 * daysPerYear)
}

// ageBeforeLimit reports whether the lamp is strictly younger than the given
// year limit. Integral limits (e.g. "装上不满三年") are judged on the
// CALENDAR anniversary InstalledAt.AddDate(years,0,0), so a leap-day span does
// not shift the boundary by hours; fractional limits use average years.
func ageBeforeLimit(lamp *domain.Lamp, at time.Time, years float64) bool {
	if years <= 0 {
		return true
	}
	if years == math.Trunc(years) {
		return at.Before(lamp.InstalledAt.AddDate(int(years), 0, 0))
	}
	return AgeYears(lamp, at) < years
}

// Matches reports whether lamp belongs to g and returns human-readable
// reasons describing why (used by the web trace "因为哪个条件进的组").
func Matches(g *domain.Group, lamp *domain.Lamp, ctx EvalCtx) (bool, []string) {
	var reasons []string
	manual := false
	for _, id := range g.ManualMembers {
		if id == lamp.ID {
			manual = true
			break
		}
	}
	if manual {
		reasons = append(reasons, "手工名单成员")
	}
	if g.Rule == nil {
		return manual, reasons
	}

	r := g.Rule
	ok := true
	if r.RoadID != "" {
		if ctx.Road == nil || ctx.Road.ID != r.RoadID {
			ok = false
		} else {
			name := ctx.RoadName
			if name == "" {
				name = r.RoadID
			}
			reasons = append(reasons, fmt.Sprintf("路段为「%s」", name))
		}
	}
	if r.DistrictID != "" {
		if ctx.Road == nil || ctx.Road.DistrictID != r.DistrictID {
			ok = false
		} else {
			name := ctx.DistrictName
			if name == "" {
				name = r.DistrictID
			}
			reasons = append(reasons, fmt.Sprintf("属于区「%s」", name))
		}
	}
	if r.ModelID != "" {
		if lamp.ModelID != r.ModelID {
			ok = false
		} else {
			name := ctx.ModelName
			if name == "" {
				name = r.ModelID
			}
			reasons = append(reasons, fmt.Sprintf("型号为「%s」", name))
		}
	}
	if r.HasSensor != nil {
		if lamp.HasSensor != *r.HasSensor {
			ok = false
		} else if *r.HasSensor {
			reasons = append(reasons, "装有光照传感器")
		} else {
			reasons = append(reasons, "未装光照传感器")
		}
	}
	age := AgeYears(lamp, ctx.At)
	if r.MaxAgeYears > 0 {
		// "装上不满三年" is strict and uses the calendar anniversary: on the
		// exact anniversary day the lamp leaves the group automatically.
		if !ageBeforeLimit(lamp, ctx.At, r.MaxAgeYears) {
			ok = false
		} else {
			reasons = append(reasons, fmt.Sprintf("安装龄 %.2f 年 < %.0f 年", age, r.MaxAgeYears))
		}
	}
	if r.MinAgeYears > 0 {
		if ageBeforeLimit(lamp, ctx.At, r.MinAgeYears) {
			ok = false
		} else {
			reasons = append(reasons, fmt.Sprintf("安装龄 %.2f 年 ≥ %.0f 年", age, r.MinAgeYears))
		}
	}
	if r.TagKey != "" {
		v, exists := lamp.Tags[r.TagKey]
		if !exists || (r.TagValue != "" && v != r.TagValue) {
			ok = false
		} else {
			if r.TagValue != "" {
				reasons = append(reasons, fmt.Sprintf("标签 %s=%s", r.TagKey, r.TagValue))
			} else {
				reasons = append(reasons, fmt.Sprintf("带标签 %s", r.TagKey))
			}
		}
	}
	if !ok {
		return false, nil
	}
	// A rule group matches via the rule even if also listed manually.
	return true, reasons
}

// Membership is a matched group with its reasons and precedence position.
type Membership struct {
	Group   *domain.Group `json:"group"`
	Reasons []string      `json:"reasons"`
}

// MembershipsForLamp returns all groups containing the lamp, ordered by
// Precedence ascending (the first group wins same-layer collisions).
func MembershipsForLamp(groups []*domain.Group, lamp *domain.Lamp, ctx EvalCtx) []Membership {
	var out []Membership
	for _, g := range groups {
		if ok, reasons := Matches(g, lamp, ctx); ok {
			out = append(out, Membership{Group: g, Reasons: reasons})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Group.Precedence < out[j].Group.Precedence })
	return out
}

// RuleDescription renders a rule for the group management UI.
func RuleDescription(r *domain.GroupRule, roadName, districtName, modelName func(string) string) string {
	if r == nil {
		return "手工名单"
	}
	var parts []string
	if r.RoadID != "" {
		n := r.RoadID
		if roadName != nil {
			if x := roadName(r.RoadID); x != "" {
				n = x
			}
		}
		parts = append(parts, "路段="+n)
	}
	if r.DistrictID != "" {
		n := r.DistrictID
		if districtName != nil {
			if x := districtName(r.DistrictID); x != "" {
				n = x
			}
		}
		parts = append(parts, "区="+n)
	}
	if r.ModelID != "" {
		n := r.ModelID
		if modelName != nil {
			if x := modelName(r.ModelID); x != "" {
				n = x
			}
		}
		parts = append(parts, "型号="+n)
	}
	if r.HasSensor != nil {
		if *r.HasSensor {
			parts = append(parts, "有光照传感器")
		} else {
			parts = append(parts, "无传感器")
		}
	}
	if r.MaxAgeYears > 0 {
		parts = append(parts, fmt.Sprintf("安装不满%.0f年", r.MaxAgeYears))
	}
	if r.MinAgeYears > 0 {
		parts = append(parts, fmt.Sprintf("安装满%.0f年", r.MinAgeYears))
	}
	if r.TagKey != "" {
		if r.TagValue != "" {
			parts = append(parts, r.TagKey+"="+r.TagValue)
		} else {
			parts = append(parts, "标签"+r.TagKey)
		}
	}
	if len(parts) == 0 {
		return "（无条件）"
	}
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += " 且 "
		}
		out += p
	}
	return out
}
