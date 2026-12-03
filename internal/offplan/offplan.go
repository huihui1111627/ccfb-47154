// Package offplan generates and validates the server-side weekly
// alternating-off schedule for a road.
//
// Construction (provably satisfies every constraint):
//
//   - Crosswalks protect the two poles flanking the crossing; protected poles
//     are always lit and split the pole order into independent eligible
//     blocks (also split by road ends).
//   - Inside each block the off pattern is strict alternation, so no two
//     adjacent poles are ever both off (stronger than the required "no three
//     consecutive").
//   - The alternation phase toggles every night. Over seven nights one phase
//     occurs four times and the other three; every lamp therefore is off on
//     either 3 or 4 nights of the week (difference <= 1).
//   - Adding poles or moving crosswalks changes Road.TopoVersion and the
//     engine regenerates the plan (new version).
package offplan

import (
	"hash/fnv"
	"sort"
	"time"

	"streetlight/internal/domain"
)

// DefaultMaxConsecutiveOff is the safety ceiling from the requirements.
const DefaultMaxConsecutiveOff = 2

// ProtectedIndices returns the pole indices that must always stay lit because
// they flank a crosswalk.
func ProtectedIndices(road *domain.Road) map[int]bool {
	protected := map[int]bool{}
	n := len(road.PoleIDs)
	for _, cw := range road.Crosswalks {
		for _, idx := range []int{cw.Between, cw.Between + 1} {
			if idx >= 0 && idx < n {
				protected[idx] = true
			}
		}
	}
	return protected
}

// eligibleBlocks splits the pole order into maximal runs of unprotected
// indices. Each block is a contiguous slice of pole indices.
func eligibleBlocks(road *domain.Road) [][]int {
	protected := ProtectedIndices(road)
	var blocks [][]int
	var cur []int
	for i := 0; i < len(road.PoleIDs); i++ {
		if protected[i] {
			if len(cur) > 0 {
				blocks = append(blocks, cur)
				cur = nil
			}
			continue
		}
		cur = append(cur, i)
	}
	if len(cur) > 0 {
		blocks = append(blocks, cur)
	}
	return blocks
}

func roadSalt(roadID string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(roadID))
	return int(h.Sum32() % 2)
}

// GenerateWeek builds the 7-night plan starting on weekStart (a Monday).
// version is the plan version (bumped whenever topology/policy changes).
func GenerateWeek(road *domain.Road, weekStart time.Time, version int) *domain.OffPlan {
	weekStart = time.Date(weekStart.Year(), weekStart.Month(), weekStart.Day(), 0, 0, 0, 0, time.Local)
	blocks := eligibleBlocks(road)
	salt := roadSalt(road.ID)
	plan := &domain.OffPlan{
		RoadID:    road.ID,
		WeekStart: weekStart.Format("2006-01-02"),
		Version:   version,
		GeneratedAt: time.Now(),
		Nights:    make([]domain.OffNight, 7),
	}
	for n := 0; n < 7; n++ {
		date := weekStart.AddDate(0, 0, n)
		// Phase toggles each night; road-specific salt shifts the sequence.
		phase := (n + salt) % 2
		offSet := map[string]bool{}
		for _, blk := range blocks {
			for localJ, poleIdx := range blk {
				// Off when (local position + phase) is even.
				if (localJ+phase)%2 == 0 {
					offSet[road.PoleIDs[poleIdx]] = true
				}
			}
		}
		ids := make([]string, 0, len(offSet))
		for id := range offSet {
			ids = append(ids, id)
		}
		// Preserve pole order in the emitted list for stable diffs/UI.
		sort.Slice(ids, func(i, j int) bool {
			return poleIndexOf(road, ids[i]) < poleIndexOf(road, ids[j])
		})
		plan.Nights[n] = domain.OffNight{Date: date.Format("2006-01-02"), OffLampIDs: ids}
	}
	return plan
}

func poleIndexOf(road *domain.Road, lampID string) int {
	for i, id := range road.PoleIDs {
		if id == lampID {
			return i
		}
	}
	return 1<<30 - 1
}

// OffSetForDate returns the set of lamp IDs assigned off on the given date.
func OffSetForDate(plan *domain.OffPlan, date string) map[string]bool {
	out := map[string]bool{}
	if plan == nil {
		return out
	}
	for _, n := range plan.Nights {
		if n.Date == date {
			for _, id := range n.OffLampIDs {
				out[id] = true
			}
			return out
		}
	}
	return out
}

// IsOffTonight reports whether lampID is in the plan's off-set for date.
func IsOffTonight(plan *domain.OffPlan, date, lampID string) bool {
	return OffSetForDate(plan, date)[lampID]
}

// Violation describes a broken plan constraint.
type Violation struct {
	Night  string `json:"night"`
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
}

// Validate checks every hard constraint of a generated plan.
func Validate(road *domain.Road, plan *domain.OffPlan, maxConsec int, protect bool) []Violation {
	var vs []Violation
	if plan == nil {
		return []Violation{{Kind: "missing_plan", Detail: "nil plan"}}
	}
	if maxConsec <= 0 {
		maxConsec = DefaultMaxConsecutiveOff
	}
	if len(plan.Nights) != 7 {
		vs = append(vs, Violation{Kind: "night_count", Detail: "expected 7 nights, got " + itoa(len(plan.Nights))})
	}
	protected := ProtectedIndices(road)
	known := map[string]bool{}
	for _, id := range road.PoleIDs {
		known[id] = true
	}
	offCounts := map[string]int{}
	for _, night := range plan.Nights {
		off := map[string]bool{}
		for _, id := range night.OffLampIDs {
			if !known[id] {
				vs = append(vs, Violation{Night: night.Date, Kind: "unknown_lamp", Detail: id})
			}
			off[id] = true
			offCounts[id]++
		}
		// Consecutive-off run in pole order.
		run := 0
		for i, id := range road.PoleIDs {
			if off[id] {
				run++
				if run > maxConsec {
					vs = append(vs, Violation{Night: night.Date, Kind: "consecutive_off",
						Detail: "run of " + itoa(run) + " ending at pole " + itoa(i) + " (" + id + ")"})
					break
				}
			} else {
				run = 0
			}
		}
		// Crosswalk protection.
		if protect {
			for idx := range protected {
				if off[road.PoleIDs[idx]] {
					vs = append(vs, Violation{Night: night.Date, Kind: "crosswalk_protected",
						Detail: "protected pole " + itoa(idx) + " (" + road.PoleIDs[idx] + ") is scheduled off"})
				}
			}
		}
	}
	// Fairness: off-night counts across the week differ by at most one among
	// the ROTATABLE lamps. Crosswalk-protected lamps are mandated always-on
	// and are excluded from the rotation balance.
	minC, maxC := -1, -1
	for i, id := range road.PoleIDs {
		if protect && protected[i] {
			continue
		}
		c := offCounts[id]
		if minC == -1 || c < minC {
			minC = c
		}
		if c > maxC {
			maxC = c
		}
	}
	if minC != -1 && maxC-minC > 1 {
		vs = append(vs, Violation{Kind: "fairness", Detail: "rotatable off-night counts range " + itoa(minC) + ".." + itoa(maxC)})
	}
	return vs
}

// PoleState is the per-pole rendering row for the web road strip.
type PoleState struct {
	Index     int    `json:"index"`
	LampID    string `json:"lamp_id"`
	Protected bool   `json:"protected"`
	Off       bool   `json:"off"`
}

// PoleStrip builds the ordered pole status for one night.
func PoleStrip(road *domain.Road, plan *domain.OffPlan, date string) []PoleState {
	off := OffSetForDate(plan, date)
	protected := ProtectedIndices(road)
	out := make([]PoleState, len(road.PoleIDs))
	for i, id := range road.PoleIDs {
		out[i] = PoleState{Index: i, LampID: id, Protected: protected[i], Off: off[id]}
	}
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
