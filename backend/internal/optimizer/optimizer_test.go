package optimizer

import (
	"testing"
	"time"

	"github.com/bruno.lopes/calendar/backend/internal/holidays"
	"github.com/bruno.lopes/calendar/backend/internal/models"
)

var monFri = []string{"monday", "tuesday", "wednesday", "thursday", "friday"}
var monThu = []string{"monday", "tuesday", "wednesday", "thursday"}

func params(year, budget int, ww []string, strategy string) Params {
	return Params{Year: year, Budget: budget, WorkWeek: ww, Holidays: holidays.NationalHolidays(year), Strategy: strategy}
}

func totals(blocks []models.VacationBlock) (used, off int) {
	for _, b := range blocks {
		used += b.VacationDaysUsed
		off += b.TotalDays
	}
	return
}

// checkBlocks verifies invariants every result must hold.
func checkBlocks(t *testing.T, p Params, blocks []models.VacationBlock) {
	t.Helper()
	seen := map[string]bool{}
	lastEnd := ""
	for _, b := range blocks {
		if lastEnd != "" {
			le, _ := time.Parse(dateFmt, lastEnd)
			bs, _ := time.Parse(dateFmt, b.StartDate)
			if !bs.After(le.AddDate(0, 0, 1)) {
				t.Errorf("blocks touch or overlap: %s then %s", lastEnd, b.StartDate)
			}
		}
		lastEnd = b.EndDate
		if len(b.Dates) != b.TotalDays {
			t.Errorf("block %s: %d dates but total %d", b.StartDate, len(b.Dates), b.TotalDays)
		}
		vac := 0
		for _, d := range b.Dates {
			if seen[d] {
				t.Errorf("date %s used twice", d)
			}
			seen[d] = true
			if !contains(b.Weekends, d) && !contains(b.Holidays, d) && !contains(p.Taken, d) {
				vac++
				if !ValidVacationDate(p, d) {
					t.Errorf("vacation on invalid day %s", d)
				}
				if !p.From.IsZero() && d < p.From.Format(dateFmt) {
					t.Errorf("vacation %s placed before %s", d, p.From.Format(dateFmt))
				}
			}
		}
		if vac != b.VacationDaysUsed {
			t.Errorf("block %s: counted %d vacation days, reported %d", b.StartDate, vac, b.VacationDaysUsed)
		}
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestAllStrategiesSpendWholeBudget(t *testing.T) {
	for _, year := range []int{2026, 2027} {
		for _, ww := range [][]string{monFri, monThu} {
			for _, s := range []string{models.StrategyBridgeHolidays, models.StrategyBalanced, models.StrategyLongestBlocks} {
				p := params(year, 22, ww, s)
				blocks := Optimize(p)
				checkBlocks(t, p, blocks)
				used, off := totals(blocks)
				if used != 22 {
					t.Errorf("%d %s %d-day week: used %d of 22 days", year, s, len(ww), used)
				}
				t.Logf("%d %-15s %d-day week: %2d blocks, %d days off for %d vacation days", year, s, len(ww), len(blocks), off, used)
			}
		}
	}
}

func TestBridgeCountsWholeWeekend(t *testing.T) {
	// 2026-01-01 is a Thursday: taking Friday 2 Jan gives Thu..Sun = 4 days.
	p := params(2026, 1, monFri, models.StrategyBridgeHolidays)
	blocks := Optimize(p)
	if len(blocks) != 1 || blocks[0].TotalDays < 4 {
		t.Fatalf("want one 4+ day block, got %+v", blocks)
	}
}

func Test2027Bridges(t *testing.T) {
	// 2027: Good Friday 26 Mar; Corpus Christi Thu 27 May; Liberdade Sun 25 Apr;
	// Implantação Tue 5 Oct; Todos os Santos Mon 1 Nov; Imaculada Wed 8 Dec.
	p := params(2027, 2, monFri, models.StrategyBridgeHolidays)
	blocks := Optimize(p)
	checkBlocks(t, p, blocks)
	used, off := totals(blocks)
	if used != 2 || off < 8 {
		t.Errorf("2 days in 2027 should give at least 8 days off (e.g. Fri 28 May + Mon 4 Oct), got %d for %d: %+v", off, used, blocks)
	}
}

func TestRespectsFromAndTaken(t *testing.T) {
	p := params(2027, 10, monFri, models.StrategyBalanced)
	p.From = time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)
	p.Taken = []string{"2027-08-16", "2027-08-17"}
	blocks := Optimize(p)
	checkBlocks(t, p, blocks)
	if used, _ := totals(blocks); used != 10 {
		t.Errorf("used %d of 10", used)
	}
}

func TestLongestMakesLongBlocks(t *testing.T) {
	blocks := Optimize(params(2027, 22, monFri, models.StrategyLongestBlocks))
	longest := 0
	for _, b := range blocks {
		if b.TotalDays > longest {
			longest = b.TotalDays
		}
	}
	if longest < 16 {
		t.Errorf("longest block only %d days", longest)
	}
}

func TestBlocksFromDates(t *testing.T) {
	p := params(2027, 0, monFri, "")
	// Fri 28 May after Corpus Christi Thu 27 May, plus an invalid Saturday.
	blocks := BlocksFromDates(p, []string{"2027-05-28", "2027-05-29"})
	if len(blocks) != 1 || blocks[0].StartDate != "2027-05-27" || blocks[0].EndDate != "2027-05-30" || blocks[0].VacationDaysUsed != 1 {
		t.Fatalf("unexpected %+v", blocks)
	}
}

func TestZeroBudget(t *testing.T) {
	if b := Optimize(params(2027, 0, monFri, models.StrategyBalanced)); len(b) != 0 {
		t.Errorf("want nothing, got %d blocks", len(b))
	}
}
