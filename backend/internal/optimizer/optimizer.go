// Package optimizer places vacation days so they join weekends (non-working days), holidays and
// days already taken into the best possible breaks.
//
// Every candidate break is a run of consecutive working days taken as vacation, stretched over
// the days off on both sides. A dynamic programme (weighted interval scheduling with a day
// budget) then picks the set of non-touching breaks with the highest total score. Strategies
// only differ in how a break of L days is scored, so every strategy spends the whole budget
// whenever the calendar allows it.
package optimizer

import (
	"math"
	"sort"
	"strings"
	"time"

	"github.com/bruno.lopes/calendar/backend/internal/holidays"
	"github.com/bruno.lopes/calendar/backend/internal/models"
)

const dateFmt = "2006-01-02"

// Params describes one optimisation run.
type Params struct {
	Year     int
	Budget   int      // vacation days the optimizer may place
	WorkWeek []string // lower-case weekday names; the other days are days off
	Holidays []holidays.PortugueseHoliday
	Taken    []string  // days already taken (manual vacations): days off, never placed again
	Strategy string    // models.Strategy*
	From     time.Time // no vacation day is placed before this date (zero: start of year)
}

type day struct {
	date    time.Time
	work    bool // part of the work week
	holiday bool
	taken   bool
	blocked bool // a working day before From
}

func (d day) off() bool { return !d.work || d.holiday || d.taken }

type window struct {
	start, end int // break, inclusive, day indexes
	cost       int // working days taken
	value      float64
}

func buildDays(p Params) []day {
	work := map[string]bool{}
	for _, w := range p.WorkWeek {
		work[strings.ToLower(strings.TrimSpace(w))] = true
	}
	hol := map[string]bool{}
	for _, h := range p.Holidays {
		hol[h.Date] = true
	}
	taken := map[string]bool{}
	for _, t := range p.Taken {
		taken[t] = true
	}
	from := time.Date(p.From.Year(), p.From.Month(), p.From.Day(), 0, 0, 0, 0, time.UTC)

	var days []day
	start := time.Date(p.Year, 1, 1, 0, 0, 0, 0, time.UTC)
	for d := start; d.Year() == p.Year; d = d.AddDate(0, 0, 1) {
		s := d.Format(dateFmt)
		days = append(days, day{
			date:    d,
			work:    work[strings.ToLower(d.Weekday().String())],
			holiday: hol[s],
			taken:   taken[s],
			blocked: !p.From.IsZero() && d.Before(from),
		})
	}
	return days
}

// strategy settings: how a break of length L is scored and how many working days one break
// may use at most.
func scoring(strategy string) (func(length int) float64, int) {
	switch strategy {
	case models.StrategyBridgeHolidays:
		// Pure efficiency: total days off. Short bridges win because they absorb free days.
		return func(l int) float64 { return float64(l) }, 5
	case models.StrategyLongestBlocks:
		return func(l int) float64 { return float64(l * l) }, 15
	default: // balanced (and the fallback for smart)
		return func(l int) float64 { return math.Pow(float64(l), 1.5) }, 10
	}
}

// windows lists every candidate break: a run of 1..maxCost consecutive working days, all
// available, stretched over the days off around it.
func windows(days []day, maxCost int, value func(int) float64) []window {
	var out []window
	n := len(days)
	for a := 0; a < n; a++ {
		if days[a].off() || days[a].blocked {
			continue
		}
		cost := 0
		for b := a; b < n && cost < maxCost; b++ {
			if days[b].off() {
				continue
			}
			if days[b].blocked {
				break
			}
			cost++
			s, e := a, b
			for s > 0 && days[s-1].off() {
				s--
			}
			for e < n-1 && days[e+1].off() {
				e++
			}
			out = append(out, window{start: s, end: e, cost: cost, value: value(e - s + 1)})
		}
	}
	return out
}

// Optimize returns the best set of vacation blocks for the parameters.
func Optimize(p Params) []models.VacationBlock {
	if p.Budget <= 0 {
		return nil
	}
	days := buildDays(p)
	value, maxCost := scoring(p.Strategy)
	if maxCost > p.Budget {
		maxCost = p.Budget
	}
	ws := windows(days, maxCost, value)
	if len(ws) == 0 {
		return nil
	}
	sort.SliceStable(ws, func(i, j int) bool {
		if ws[i].end != ws[j].end {
			return ws[i].end < ws[j].end
		}
		return ws[i].start < ws[j].start
	})

	// prev[i]: number of windows (in sorted order) that end at least two days before window i
	// starts, i.e. leave a working day between the breaks so they stay separate.
	ends := make([]int, len(ws))
	for i, w := range ws {
		ends[i] = w.end
	}
	prev := make([]int, len(ws))
	for i, w := range ws {
		prev[i] = sort.SearchInts(ends, w.start-1) // first index with end >= start-1
	}

	B := p.Budget
	W := len(ws)
	dp := make([][]float64, W+1)
	for i := range dp {
		dp[i] = make([]float64, B+1)
	}
	for i := 1; i <= W; i++ {
		w := ws[i-1]
		for c := 0; c <= B; c++ {
			best := dp[i-1][c]
			if c >= w.cost {
				if v := dp[prev[i-1]][c-w.cost] + w.value; v > best+1e-9 {
					best = v
				}
			}
			dp[i][c] = best
		}
	}

	// Smallest budget reaching the best score.
	bestC := 0
	for c := 1; c <= B; c++ {
		if dp[W][c] > dp[W][bestC]+1e-9 {
			bestC = c
		}
	}

	var chosen []window
	for i, c := W, bestC; i > 0 && c > 0; {
		w := ws[i-1]
		if c >= w.cost && math.Abs(dp[i][c]-(dp[prev[i-1]][c-w.cost]+w.value)) < 1e-9 && dp[i][c] > dp[i-1][c]+1e-9 {
			chosen = append(chosen, w)
			c -= w.cost
			i = prev[i-1]
		} else {
			i--
		}
	}

	sort.Slice(chosen, func(i, j int) bool { return chosen[i].start < chosen[j].start })
	blocks := make([]models.VacationBlock, 0, len(chosen))
	for _, w := range chosen {
		blocks = append(blocks, toBlock(days, w.start, w.end))
	}
	return blocks
}

func toBlock(days []day, s, e int) models.VacationBlock {
	b := models.VacationBlock{
		StartDate: days[s].date.Format(dateFmt),
		EndDate:   days[e].date.Format(dateFmt),
		TotalDays: e - s + 1,
		Dates:     []string{},
		Holidays:  []string{},
		Weekends:  []string{},
	}
	for i := s; i <= e; i++ {
		d := days[i]
		ds := d.date.Format(dateFmt)
		b.Dates = append(b.Dates, ds)
		switch {
		case !d.work:
			b.Weekends = append(b.Weekends, ds)
		case d.holiday:
			b.Holidays = append(b.Holidays, ds)
		case !d.taken:
			b.VacationDaysUsed++
		}
	}
	return b
}

// Candidates returns the most efficient single breaks (days off per vacation day), best
// first, at most limit of them. It is used to give the AI real numbers to choose from.
func Candidates(p Params, maxCost, limit int) []models.VacationBlock {
	days := buildDays(p)
	ws := windows(days, maxCost, func(l int) float64 { return float64(l) })
	sort.SliceStable(ws, func(i, j int) bool {
		ei := ws[i].value / float64(ws[i].cost)
		ej := ws[j].value / float64(ws[j].cost)
		if ei != ej {
			return ei > ej
		}
		return ws[i].value > ws[j].value
	})
	seen := map[[2]int]bool{}
	var out []models.VacationBlock
	for _, w := range ws {
		if len(out) >= limit {
			break
		}
		k := [2]int{w.start, w.end}
		if seen[k] || w.value < 3 {
			continue
		}
		seen[k] = true
		out = append(out, toBlock(days, w.start, w.end))
	}
	return out
}

// BlocksFromDates groups chosen vacation dates into blocks stretched over adjacent days off.
// Dates that are not available working days of the year are ignored.
func BlocksFromDates(p Params, vacationDates []string) []models.VacationBlock {
	days := buildDays(p)
	idx := map[string]int{}
	for i, d := range days {
		idx[d.date.Format(dateFmt)] = i
	}
	chosen := make([]bool, len(days))
	for _, s := range vacationDates {
		if i, ok := idx[s]; ok && !days[i].off() && !days[i].blocked {
			chosen[i] = true
		}
	}
	var blocks []models.VacationBlock
	for i := 0; i < len(days); i++ {
		if !chosen[i] {
			continue
		}
		s := i
		for s > 0 && days[s-1].off() {
			s--
		}
		e := i
		for e < len(days)-1 && (chosen[e+1] || days[e+1].off()) {
			e++
		}
		blocks = append(blocks, toBlock(days, s, e))
		i = e
	}
	return blocks
}

// ValidVacationDate reports whether date is a working day of the year that is not a holiday.
func ValidVacationDate(p Params, date string) bool {
	t, err := time.Parse(dateFmt, date)
	if err != nil || t.Year() != p.Year {
		return false
	}
	for _, d := range buildDays(Params{Year: p.Year, WorkWeek: p.WorkWeek, Holidays: p.Holidays}) {
		if d.date.Equal(t) {
			return d.work && !d.holiday
		}
	}
	return false
}
