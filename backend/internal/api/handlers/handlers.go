package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	openai "github.com/sashabaranov/go-openai"

	"github.com/bruno.lopes/calendar/backend/internal/ai"
	"github.com/bruno.lopes/calendar/backend/internal/holidays"
	"github.com/bruno.lopes/calendar/backend/internal/models"
	"github.com/bruno.lopes/calendar/backend/internal/optimizer"
)

const dateFmt = "2006-01-02"

type Handler struct {
	db      *sql.DB
	aiCache *ai.Cache
	// now is replaceable in tests.
	now func() time.Time
}

func NewHandler(db *sql.DB) *Handler {
	return &Handler{db: db, aiCache: ai.NewCache(db), now: time.Now}
}

// ---------- small helpers ----------

func badRequest(c *gin.Context, msg string) {
	c.JSON(http.StatusBadRequest, gin.H{"error": msg})
}

func serverError(c *gin.Context, err error) {
	log.Printf("error: %v", err)
	c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
}

// yearParam parses the :year (or other) path parameter and keeps it in a sane range.
func yearParam(c *gin.Context, name string) (int, bool) {
	year, err := strconv.Atoi(c.Param(name))
	if err != nil || year < 2000 || year > 2100 {
		badRequest(c, "Invalid year")
		return 0, false
	}
	return year, true
}

func (h *Handler) setting(key string) string {
	var v string
	h.db.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	return v
}

func (h *Handler) getWorkCity() string { return strings.TrimSpace(h.setting("work_city")) }

func (h *Handler) holidaysFor(year int) []holidays.PortugueseHoliday {
	return holidays.GetPortugueseHolidaysWithCity(year, h.getWorkCity())
}

// planFrom is the first date new vacation days may be placed on: today for the current
// year, the start of the year for future years.
func (h *Handler) planFrom(year int) time.Time {
	now := h.now()
	if year == now.Year() {
		return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	}
	return time.Time{}
}

// validateVacationDate checks a date for a manual vacation day.
func validateVacationDate(year int, date string, workWeek []string, hols []holidays.PortugueseHoliday) error {
	t, err := time.Parse(dateFmt, date)
	if err != nil {
		return fmt.Errorf("invalid date %q (use YYYY-MM-DD)", date)
	}
	if t.Year() != year {
		return fmt.Errorf("%s is not in %d", date, year)
	}
	for _, hol := range hols {
		if hol.Date == date {
			return fmt.Errorf("%s is a holiday (%s): it is already a day off", date, hol.Name)
		}
	}
	day := strings.ToLower(t.Weekday().String())
	for _, w := range workWeek {
		if w == day {
			return nil
		}
	}
	return fmt.Errorf("%s is not a working day", date)
}

func contains(slice []string, item string) bool {
	for _, s := range slice {
		if s == item {
			return true
		}
	}
	return false
}

func weekdayToString(day time.Weekday) string { return strings.ToLower(day.String()) }

// ---------- calendar ----------

// GetCalendar returns the full calendar for a year
func (h *Handler) GetCalendar(c *gin.Context) {
	year, ok := yearParam(c, "year")
	if !ok {
		return
	}
	config, err := h.getOrCreateYearConfig(year)
	if err != nil {
		serverError(c, err)
		return
	}
	holidayList := h.holidaysFor(year)
	manualVacations, err := h.getVacations(year)
	if err != nil {
		serverError(c, err)
		return
	}
	optimalVacations, err := h.getOptimalVacations(year)
	if err != nil {
		serverError(c, err)
		return
	}

	modelHolidays := make([]models.Holiday, 0, len(holidayList))
	for _, hol := range holidayList {
		modelHolidays = append(modelHolidays, models.Holiday{Year: year, Date: hol.Date, Name: hol.Name, Type: hol.Type})
	}

	var allVacation []string
	for _, v := range manualVacations {
		allVacation = append(allVacation, v.Date)
	}
	for _, v := range optimalVacations {
		allVacation = append(allVacation, v.Date)
	}
	blocks := optimizer.BlocksFromDates(optimizer.Params{Year: year, WorkWeek: config.WorkWeek, Holidays: holidayList}, allVacation)
	if blocks == nil {
		blocks = []models.VacationBlock{}
	}

	c.JSON(http.StatusOK, models.CalendarResponse{
		Year:             year,
		Config:           config,
		Days:             buildCalendarDays(year, config, holidayList, manualVacations, optimalVacations),
		Holidays:         modelHolidays,
		VacationBlocks:   blocks,
		ManualVacations:  manualVacations,
		OptimalVacations: optimalVacations,
		Summary:          calculateSummary(year, config, manualVacations, optimalVacations, holidayList),
	})
}

// OptimizeVacations calculates optimal vacation days
func (h *Handler) OptimizeVacations(c *gin.Context) {
	year, ok := yearParam(c, "year")
	if !ok {
		return
	}
	config, err := h.getOrCreateYearConfig(year)
	if err != nil {
		serverError(c, err)
		return
	}
	manualVacations, err := h.getVacations(year)
	if err != nil {
		serverError(c, err)
		return
	}
	var manualDates []string
	for _, v := range manualVacations {
		manualDates = append(manualDates, v.Date)
	}

	availableDays := config.VacationDays - config.ReservedDays - len(manualDates)
	if availableDays < 0 {
		availableDays = 0
	}

	params := optimizer.Params{
		Year:     year,
		Budget:   availableDays,
		WorkWeek: config.WorkWeek,
		Holidays: h.holidaysFor(year),
		Taken:    manualDates,
		Strategy: config.OptimizationStrategy,
		From:     h.planFrom(year),
	}

	var blocks []models.VacationBlock
	message := "Optimization complete"
	if config.OptimizationStrategy == models.StrategySmart {
		blocks, err = h.smartOptimize(c.Request.Context(), params, config.OptimizerNotes)
		if err != nil {
			log.Printf("smart optimize failed, using balanced: %v", err)
			message = "AI optimization failed (" + err.Error() + "); used the balanced strategy instead"
			params.Strategy = models.StrategyBalanced
			blocks = optimizer.Optimize(params)
		}
	} else {
		blocks = optimizer.Optimize(params)
	}
	if blocks == nil {
		blocks = []models.VacationBlock{}
	}

	tx, err := h.db.Begin()
	if err != nil {
		serverError(c, err)
		return
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM optimal_vacations WHERE year = ?", year); err != nil {
		serverError(c, err)
		return
	}
	for i, block := range blocks {
		for _, date := range block.Dates {
			if contains(block.Weekends, date) || contains(block.Holidays, date) || contains(manualDates, date) {
				continue
			}
			if _, err := tx.Exec(`INSERT OR REPLACE INTO optimal_vacations (year, date, block_id, consecutive_days) VALUES (?, ?, ?, ?)`,
				year, date, i+1, block.TotalDays); err != nil {
				serverError(c, err)
				return
			}
		}
	}
	if err := tx.Commit(); err != nil {
		serverError(c, err)
		return
	}

	c.JSON(http.StatusOK, gin.H{"blocks": blocks, "message": message})
}

// smartOptimize lets the AI choose among real, pre-computed breaks (so it cannot get the
// arithmetic wrong), honouring the user's notes; leftover days are placed by the optimizer.
func (h *Handler) smartOptimize(ctx context.Context, p optimizer.Params, notes string) ([]models.VacationBlock, error) {
	cfg, err := ai.LoadConfig(h.db)
	if err != nil {
		return nil, err
	}
	if p.Budget == 0 {
		return nil, nil
	}

	var cand strings.Builder
	for i, b := range optimizer.Candidates(p, 10, 60) {
		var vac []string
		for _, d := range b.Dates {
			if !contains(b.Weekends, d) && !contains(b.Holidays, d) && !contains(p.Taken, d) {
				vac = append(vac, d)
			}
		}
		fmt.Fprintf(&cand, "%d. %s to %s: %d days off for %d vacation days: %s\n", i+1, b.StartDate, b.EndDate, b.TotalDays, b.VacationDaysUsed, strings.Join(vac, ", "))
	}
	var hol strings.Builder
	for _, x := range p.Holidays {
		t, _ := time.Parse(dateFmt, x.Date)
		fmt.Fprintf(&hol, "- %s (%s): %s\n", x.Date, t.Weekday(), x.Name)
	}
	var notesInfo string
	if strings.TrimSpace(notes) != "" {
		notesInfo = "\nUSER PREFERENCES (follow them):\n" + notes + "\n"
	}
	from := "any date in the year"
	if !p.From.IsZero() {
		from = "dates on or after " + p.From.Format(dateFmt)
	}

	prompt := fmt.Sprintf(`Plan vacation days for %d in Portugal.

Budget: exactly %d vacation days. Work days: %s. Only %s.
Days already taken (do not use): %s
Holidays:
%s%s
Pre-computed candidate breaks (the counts are correct, do not recompute them):
%s
Choose candidate breaks (or parts of them) whose vacation days add up to the budget, preferring
high days-off per vacation day, a sensible spread over the year, and the user's preferences.
Answer with only a JSON object: {"dates": ["YYYY-MM-DD", ...]} listing the vacation days.`,
		p.Year, p.Budget, strings.Join(p.WorkWeek, ", "), from, strings.Join(p.Taken, ", "), hol.String(), notesInfo, cand.String())

	// Same calendar, budget and notes give the same plan: re-running is instant.
	text, err := h.aiCache.Do(ctx, h.aiCache.Key(cfg, "smart", prompt), func(ctx context.Context) (string, error) {
		text, err := cfg.Chat(ctx, []openai.ChatCompletionMessage{
			{Role: openai.ChatMessageRoleSystem, Content: "You are a vacation planning engine. You answer only with JSON."},
			{Role: openai.ChatMessageRoleUser, Content: prompt},
		}, true)
		if err == nil && ai.ExtractJSON(text) == "" {
			err = fmt.Errorf("could not read the AI answer")
		}
		return text, err
	})
	if err != nil {
		return nil, err
	}

	var parsed struct {
		Dates []string `json:"dates"`
	}
	raw := ai.ExtractJSON(text)
	if strings.HasPrefix(raw, "[") {
		err = json.Unmarshal([]byte(raw), &parsed.Dates)
	} else {
		err = json.Unmarshal([]byte(raw), &parsed)
	}
	if err != nil {
		return nil, fmt.Errorf("could not read the AI answer")
	}

	// Keep only valid, available, unique dates within budget.
	taken := map[string]bool{}
	for _, d := range p.Taken {
		taken[d] = true
	}
	fromStr := ""
	if !p.From.IsZero() {
		fromStr = p.From.Format(dateFmt)
	}
	var chosen []string
	for _, d := range parsed.Dates {
		if len(chosen) >= p.Budget {
			break
		}
		if taken[d] || d < fromStr || !optimizer.ValidVacationDate(p, d) {
			continue
		}
		taken[d] = true
		chosen = append(chosen, d)
	}

	// Top up anything the AI left unused.
	if rest := p.Budget - len(chosen); rest > 0 {
		q := p
		q.Budget = rest
		q.Strategy = models.StrategyBalanced
		q.Taken = append(append([]string{}, p.Taken...), chosen...)
		for _, b := range optimizer.Optimize(q) {
			for _, d := range b.Dates {
				if !contains(b.Weekends, d) && !contains(b.Holidays, d) && !taken[d] {
					taken[d] = true
					chosen = append(chosen, d)
				}
			}
		}
	}
	return optimizer.BlocksFromDates(p, chosen), nil
}

// ---------- vacations ----------

// GetVacations returns manual vacation days for a year
func (h *Handler) GetVacations(c *gin.Context) {
	year, ok := yearParam(c, "year")
	if !ok {
		return
	}
	vacations, err := h.getVacations(year)
	if err != nil {
		serverError(c, err)
		return
	}
	c.JSON(http.StatusOK, vacations)
}

// AddVacation adds a manual vacation day
func (h *Handler) AddVacation(c *gin.Context) {
	year, ok := yearParam(c, "year")
	if !ok {
		return
	}
	var input struct {
		Date string `json:"date" binding:"required"`
		Note string `json:"note"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		badRequest(c, err.Error())
		return
	}
	config, err := h.getOrCreateYearConfig(year)
	if err != nil {
		serverError(c, err)
		return
	}
	if err := validateVacationDate(year, input.Date, config.WorkWeek, h.holidaysFor(year)); err != nil {
		badRequest(c, err.Error())
		return
	}
	if err := h.addManualVacations(year, []string{input.Date}, input.Note); err != nil {
		serverError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Vacation day added"})
}

// addManualVacations stores manual days; an optimized day on the same date is replaced so
// a day is never counted twice.
func (h *Handler) addManualVacations(year int, dates []string, note string) error {
	tx, err := h.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, d := range dates {
		if _, err := tx.Exec(`DELETE FROM optimal_vacations WHERE year = ? AND date = ?`, year, d); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO vacation_days (year, date, is_manual, note) VALUES (?, ?, TRUE, ?)`, year, d, note); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RemoveVacation removes a vacation day (manual or optimized)
func (h *Handler) RemoveVacation(c *gin.Context) {
	year, ok := yearParam(c, "year")
	if !ok {
		return
	}
	date := c.Param("date")
	if _, err := time.Parse(dateFmt, date); err != nil {
		badRequest(c, "Invalid date")
		return
	}
	if _, err := h.db.Exec(`DELETE FROM vacation_days WHERE year = ? AND date = ?`, year, date); err != nil {
		serverError(c, err)
		return
	}
	if _, err := h.db.Exec(`DELETE FROM optimal_vacations WHERE year = ? AND date = ?`, year, date); err != nil {
		serverError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Vacation day removed"})
}

// ClearOptimizedVacations clears all optimized vacation days for a year
func (h *Handler) ClearOptimizedVacations(c *gin.Context) {
	year, ok := yearParam(c, "year")
	if !ok {
		return
	}
	if _, err := h.db.Exec(`DELETE FROM optimal_vacations WHERE year = ?`, year); err != nil {
		serverError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Optimized vacation days cleared"})
}

// BulkUpdateVacations updates multiple vacation days at once
func (h *Handler) BulkUpdateVacations(c *gin.Context) {
	year, ok := yearParam(c, "year")
	if !ok {
		return
	}
	var input struct {
		Add    []string `json:"add"`
		Remove []string `json:"remove"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		badRequest(c, err.Error())
		return
	}
	config, err := h.getOrCreateYearConfig(year)
	if err != nil {
		serverError(c, err)
		return
	}
	hols := h.holidaysFor(year)
	for _, d := range input.Add {
		if err := validateVacationDate(year, d, config.WorkWeek, hols); err != nil {
			badRequest(c, err.Error())
			return
		}
	}
	tx, err := h.db.Begin()
	if err != nil {
		serverError(c, err)
		return
	}
	defer tx.Rollback()
	for _, d := range input.Remove {
		if _, err := tx.Exec(`DELETE FROM vacation_days WHERE year = ? AND date = ?`, year, d); err != nil {
			serverError(c, err)
			return
		}
	}
	for _, d := range input.Add {
		if _, err := tx.Exec(`DELETE FROM optimal_vacations WHERE year = ? AND date = ?`, year, d); err != nil {
			serverError(c, err)
			return
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO vacation_days (year, date, is_manual) VALUES (?, ?, TRUE)`, year, d); err != nil {
			serverError(c, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		serverError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Vacations updated"})
}

// ---------- AI suggestions ----------

// GetVacationSuggestions uses AI to analyze manual vacation days and suggest improvements.
// Answers are cached by their prompt. With ?cached=1 it never calls the AI: it returns the
// cached answer or {"suggestion": null}, so the page can show tips without waiting.
func (h *Handler) GetVacationSuggestions(c *gin.Context) {
	year, ok := yearParam(c, "year")
	if !ok {
		return
	}
	language := c.Query("language")
	cachedOnly := c.Query("cached") == "1"
	cfg, err := ai.LoadConfig(h.db)
	if err != nil {
		if cachedOnly {
			c.JSON(http.StatusOK, gin.H{"suggestion": nil, "ai_configured": false})
			return
		}
		badRequest(c, err.Error())
		return
	}
	config, err := h.getOrCreateYearConfig(year)
	if err != nil {
		serverError(c, err)
		return
	}
	manualVacations, err := h.getVacations(year)
	if err != nil {
		serverError(c, err)
		return
	}
	if len(manualVacations) == 0 {
		msg := "You haven't set any manual vacation days yet. Add some vacation days first, then I can suggest improvements!"
		if language == "pt-PT" {
			msg = "Ainda não definiu dias de férias manuais. Adicione alguns dias de férias primeiro, depois posso sugerir melhorias!"
		}
		c.JSON(http.StatusOK, gin.H{"suggestion": msg, "cached": true})
		return
	}

	holidayList := h.holidaysFor(year)
	today := h.now().Format(dateFmt)

	var hol strings.Builder
	for _, x := range holidayList {
		t, _ := time.Parse(dateFmt, x.Date)
		fmt.Fprintf(&hol, "- %s (%s): %s\n", x.Date, t.Weekday(), x.Name)
	}

	var manualDates []string
	var manual strings.Builder
	for _, v := range manualVacations {
		manualDates = append(manualDates, v.Date)
		t, _ := time.Parse(dateFmt, v.Date)
		state := "can be moved"
		if v.Date < today {
			state = "in the past, cannot be moved"
		}
		fmt.Fprintf(&manual, "- %s (%s): %s\n", v.Date, t.Weekday(), state)
	}

	// Breaks computed without the user's own days, so moving a day is evaluated fairly.
	var opp strings.Builder
	for _, b := range optimizer.Candidates(optimizer.Params{Year: year, WorkWeek: config.WorkWeek, Holidays: holidayList, From: h.planFrom(year)}, 3, 25) {
		fmt.Fprintf(&opp, "- %s to %s: %d days off for %d vacation day(s)\n", b.StartDate, b.EndDate, b.TotalDays, b.VacationDaysUsed)
	}

	languageInstruction := "Respond in English."
	if language == "pt-PT" {
		languageInstruction = "Respond in Portuguese (Portugal). Use European Portuguese, not Brazilian Portuguese."
	}

	// The date itself is left out of the cache key: what matters (which days are past,
	// which breaks are still possible) is already in the prompt.
	const todayMark = "{{TODAY}}"
	prompt := fmt.Sprintf(`You are a vacation planning advisor. %s

Today is %s. Only vacation days after today can be moved.
Work days: %s

The user's vacation days:
%s
Holidays (already days off):
%s
The most efficient breaks still possible (pre-computed, the numbers are correct; use them as given):
%s
Task: if some of the user's movable days are isolated (not creating a long break), suggest moving them to one of the breaks above.
Format: a one or two sentence assessment, then 2-3 suggestions like "Move <date> to <date> to get <X> days off (<start> to <end>)". Keep it short. Do not output JSON.`,
		languageInstruction, todayMark, strings.Join(config.WorkWeek, ", "), manual.String(), hol.String(), opp.String())

	key := h.aiCache.Key(cfg, "suggestions", prompt)
	if cachedOnly {
		if text, ok := h.aiCache.Get(key); ok {
			c.JSON(http.StatusOK, gin.H{"suggestion": text, "cached": true})
		} else {
			c.JSON(http.StatusOK, gin.H{"suggestion": nil, "cached": false})
		}
		return
	}

	text, err := h.aiCache.Do(c.Request.Context(), key, func(ctx context.Context) (string, error) {
		return cfg.Chat(ctx, []openai.ChatCompletionMessage{{Role: openai.ChatMessageRoleUser, Content: strings.Replace(prompt, todayMark, today, 1)}}, false)
	})
	if err != nil {
		if c.Request.Context().Err() != nil {
			return // the browser went away
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"suggestion": text, "cached": false})
}

// ---------- holidays ----------

// GetHolidays returns holidays for a year
func (h *Handler) GetHolidays(c *gin.Context) {
	year, ok := yearParam(c, "year")
	if !ok {
		return
	}
	c.JSON(http.StatusOK, h.holidaysFor(year))
}

// GetHolidayStatus returns the current status of holiday data loading
func (h *Handler) GetHolidayStatus(c *gin.Context) {
	year, ok := yearParam(c, "year")
	if !ok {
		return
	}
	c.JSON(http.StatusOK, holidays.GetStatus(year, h.getWorkCity()))
}

// GetAllHolidayStatuses returns the statuses with errors for this year and the next
func (h *Handler) GetAllHolidayStatuses(c *gin.Context) {
	result := []holidays.Status{}
	y := h.now().Year()
	for _, year := range []int{y, y + 1} {
		if st := holidays.GetStatus(year, h.getWorkCity()); st.HasErrors {
			result = append(result, st)
		}
	}
	c.JSON(http.StatusOK, result)
}

// GetAvailableCities returns all available cities for municipal holidays
func (h *Handler) GetAvailableCities(c *gin.Context) {
	c.JSON(http.StatusOK, holidays.GetAvailableCities())
}

// RefreshHolidays re-fetches municipal holidays for a year
func (h *Handler) RefreshHolidays(c *gin.Context) {
	year, ok := yearParam(c, "year")
	if !ok {
		return
	}
	holidays.Refresh(year)
	st := holidays.GetStatus(year, h.getWorkCity())
	resp := gin.H{"message": "Holidays refreshed", "holidays": h.holidaysFor(year)}
	if st.HasErrors {
		resp["status"] = st
		resp["has_errors"] = true
	}
	c.JSON(http.StatusOK, resp)
}

// ---------- year config ----------

// GetYearConfig returns configuration for a year
func (h *Handler) GetYearConfig(c *gin.Context) {
	year, ok := yearParam(c, "year")
	if !ok {
		return
	}
	config, err := h.getOrCreateYearConfig(year)
	if err != nil {
		serverError(c, err)
		return
	}
	c.JSON(http.StatusOK, config)
}

var validStrategies = map[string]bool{
	models.StrategyBridgeHolidays: true,
	models.StrategyLongestBlocks:  true,
	models.StrategyBalanced:       true,
	models.StrategySmart:          true,
}

func normalizeWorkWeek(days []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, d := range days {
		d = strings.ToLower(strings.TrimSpace(d))
		if !contains(models.AllWeekDays, d) {
			return nil, fmt.Errorf("invalid work day %q", d)
		}
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("the work week needs at least one day")
	}
	// Keep Monday..Sunday order.
	sort.Slice(out, func(i, j int) bool {
		return indexOf(models.AllWeekDays, out[i]) < indexOf(models.AllWeekDays, out[j])
	})
	return out, nil
}

func indexOf(list []string, s string) int {
	for i, x := range list {
		if x == s {
			return i
		}
	}
	return -1
}

// applyConfigUpdate validates and applies partial changes to a year config.
func applyConfigUpdate(config *models.YearConfig, vacationDays, reservedDays *int, strategy *string, workWeek []string, notes *string) error {
	if vacationDays != nil {
		if *vacationDays < 0 || *vacationDays > 366 {
			return fmt.Errorf("vacation days must be between 0 and 366")
		}
		config.VacationDays = *vacationDays
	}
	if reservedDays != nil {
		if *reservedDays < 0 {
			return fmt.Errorf("reserved days cannot be negative")
		}
		config.ReservedDays = *reservedDays
	}
	if config.ReservedDays > config.VacationDays {
		return fmt.Errorf("reserved days (%d) cannot exceed vacation days (%d)", config.ReservedDays, config.VacationDays)
	}
	if strategy != nil {
		if !validStrategies[*strategy] {
			return fmt.Errorf("unknown optimization strategy %q", *strategy)
		}
		config.OptimizationStrategy = *strategy
	}
	if len(workWeek) > 0 {
		ww, err := normalizeWorkWeek(workWeek)
		if err != nil {
			return err
		}
		config.WorkWeek = ww
	}
	if notes != nil {
		if len(*notes) > 4000 {
			return fmt.Errorf("notes are too long (max 4000 characters)")
		}
		config.OptimizerNotes = *notes
	}
	return nil
}

func (h *Handler) saveYearConfig(config models.YearConfig) error {
	workWeekJSON, _ := json.Marshal(config.WorkWeek)
	_, err := h.db.Exec(`UPDATE year_config SET vacation_days = ?, reserved_days = ?, optimization_strategy = ?, work_week = ?, optimizer_notes = ?, updated_at = CURRENT_TIMESTAMP WHERE year = ?`,
		config.VacationDays, config.ReservedDays, config.OptimizationStrategy, string(workWeekJSON), config.OptimizerNotes, config.Year)
	return err
}

// UpdateYearConfig updates configuration for a year
func (h *Handler) UpdateYearConfig(c *gin.Context) {
	year, ok := yearParam(c, "year")
	if !ok {
		return
	}
	var input struct {
		VacationDays         *int     `json:"vacation_days"`
		ReservedDays         *int     `json:"reserved_days"`
		OptimizationStrategy *string  `json:"optimization_strategy"`
		WorkWeek             []string `json:"work_week"`
		OptimizerNotes       *string  `json:"optimizer_notes"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		badRequest(c, err.Error())
		return
	}
	config, err := h.getOrCreateYearConfig(year)
	if err != nil {
		serverError(c, err)
		return
	}
	if err := applyConfigUpdate(&config, input.VacationDays, input.ReservedDays, input.OptimizationStrategy, input.WorkWeek, input.OptimizerNotes); err != nil {
		badRequest(c, err.Error())
		return
	}
	if err := h.saveYearConfig(config); err != nil {
		serverError(c, err)
		return
	}
	c.JSON(http.StatusOK, config)
}

// CopyYearConfig copies configuration from one year to another
func (h *Handler) CopyYearConfig(c *gin.Context) {
	year, ok := yearParam(c, "year")
	if !ok {
		return
	}
	sourceYear, ok := yearParam(c, "sourceYear")
	if !ok {
		return
	}
	src, err := h.getOrCreateYearConfig(sourceYear)
	if err != nil {
		serverError(c, err)
		return
	}
	if _, err := h.getOrCreateYearConfig(year); err != nil {
		serverError(c, err)
		return
	}
	src.Year = year
	if err := h.saveYearConfig(src); err != nil {
		serverError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Configuration copied"})
}

// ---------- settings ----------

// Settings the API accepts. Secret ones are never sent back to the browser.
var allowedSettings = map[string]bool{
	"openai_api_key":                true,
	"ai_provider":                   true,
	"ai_model":                      true,
	"ai_base_url":                   true,
	"default_work_week":             true,
	"default_vacation_days":         true,
	"default_optimization_strategy": true,
	"work_city":                     true,
	"calendarific_api_key":          true,
	"company_calendar_url":          true,
	"company_calendar_mode":         true,
}

var secretSettings = map[string]bool{
	"openai_api_key":       true,
	"calendarific_api_key": true,
}

func validateSetting(key, value string) error {
	switch key {
	case "ai_provider":
		if value != ai.ProviderGitHub && value != ai.ProviderOpenAI && value != ai.ProviderOpenAICompatible {
			return fmt.Errorf("unknown AI provider %q", value)
		}
	case "ai_base_url":
		if value == "" {
			return nil
		}
		u, err := url.Parse(value)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("the AI server address must be an http(s) URL, e.g. http://192.168.1.10:11434/v1")
		}
	case "company_calendar_url":
		_, err := holidays.CompanyCalendarURLs(value)
		return err
	case "company_calendar_mode":
		if value != holidays.CompanyModeReplace && value != holidays.CompanyModeAdd {
			return fmt.Errorf("company calendar mode must be %q or %q", holidays.CompanyModeReplace, holidays.CompanyModeAdd)
		}
	case "default_vacation_days":
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 || n > 366 {
			return fmt.Errorf("default vacation days must be a number between 0 and 366")
		}
	case "default_optimization_strategy":
		if !validStrategies[value] {
			return fmt.Errorf("unknown optimization strategy %q", value)
		}
	case "default_work_week":
		var days []string
		if err := json.Unmarshal([]byte(value), &days); err != nil {
			return fmt.Errorf("default work week must be a JSON list of days")
		}
		if _, err := normalizeWorkWeek(days); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) publicSettings() (map[string]string, error) {
	rows, err := h.db.Query("SELECT key, value FROM settings")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{"ai_base_url": ""}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		if !allowedSettings[key] {
			continue
		}
		if secretSettings[key] {
			out[key+"_set"] = strconv.FormatBool(value != "")
			value = ""
		}
		out[key] = value
	}
	return out, nil
}

// GetSettings returns all settings; secrets are replaced by "<key>_set": "true"/"false".
func (h *Handler) GetSettings(c *gin.Context) {
	s, err := h.publicSettings()
	if err != nil {
		serverError(c, err)
		return
	}
	c.JSON(http.StatusOK, s)
}

// UpdateSettings updates several settings. For secrets, an empty string keeps the stored
// value and null clears it.
func (h *Handler) UpdateSettings(c *gin.Context) {
	var input map[string]*string
	if err := c.ShouldBindJSON(&input); err != nil {
		badRequest(c, err.Error())
		return
	}
	if err := h.storeSettings(input); err != nil {
		badRequest(c, err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Settings updated"})
}

func (h *Handler) storeSettings(input map[string]*string) error {
	type change struct{ key, value string }
	var changes []change
	for key, v := range input {
		if strings.HasSuffix(key, "_set") && secretSettings[strings.TrimSuffix(key, "_set")] {
			continue // echoed back by the settings page
		}
		if !allowedSettings[key] {
			return fmt.Errorf("unknown setting %q", key)
		}
		value := ""
		if v != nil {
			value = strings.TrimSpace(*v)
		}
		if secretSettings[key] && v != nil && value == "" {
			continue // keep the stored secret
		}
		if key == "ai_base_url" {
			value = strings.TrimRight(value, "/")
		}
		if err := validateSetting(key, value); err != nil {
			return err
		}
		changes = append(changes, change{key, value})
	}
	tx, err := h.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, ch := range changes {
		if _, err := tx.Exec(`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`, ch.key, ch.value); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, ch := range changes {
		switch ch.key {
		case "calendarific_api_key":
			holidays.SetCalendarificAPIKey(ch.value)
		case "company_calendar_url", "company_calendar_mode":
			holidays.SetCompanyCalendar(h.setting("company_calendar_url"), h.setting("company_calendar_mode"))
		}
	}
	return nil
}

// PreviewCompanyCalendar downloads a company calendar without saving it and reports what it
// contains, so the settings page can check a link before it is used.
func (h *Handler) PreviewCompanyCalendar(c *gin.Context) {
	var input struct {
		URL string `json:"url" binding:"required"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		badRequest(c, err.Error())
		return
	}
	if _, err := holidays.CompanyCalendarURLs(input.URL); err != nil {
		badRequest(c, err.Error())
		return
	}
	name, list, err := holidays.CompanyPreview(input.URL)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	perYear := map[string]int{}
	for _, hol := range list {
		perYear[hol.Date[:4]]++
	}
	// The holidays of this year and the next, to show in the page.
	y := h.now().Year()
	sample := []holidays.PortugueseHoliday{}
	for _, hol := range list {
		if hol.Date >= fmt.Sprintf("%d-01-01", y) && hol.Date < fmt.Sprintf("%d-01-01", y+2) {
			sample = append(sample, hol)
		}
	}
	c.JSON(http.StatusOK, gin.H{"name": name, "total": len(list), "per_year": perYear, "holidays": sample})
}

// GetSetting returns a single setting
func (h *Handler) GetSetting(c *gin.Context) {
	key := c.Param("key")
	s, err := h.publicSettings()
	if err != nil {
		serverError(c, err)
		return
	}
	v, ok := s[key]
	if !ok || !allowedSettings[key] {
		c.JSON(http.StatusNotFound, gin.H{"error": "Setting not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{key: v})
}

// UpdateSetting updates a single setting
func (h *Handler) UpdateSetting(c *gin.Context) {
	var input struct {
		Value *string `json:"value"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		badRequest(c, err.Error())
		return
	}
	if err := h.storeSettings(map[string]*string{c.Param("key"): input.Value}); err != nil {
		badRequest(c, err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Setting updated"})
}

// ---------- presets ----------

// GetWorkWeekPresets returns available work week presets
func (h *Handler) GetWorkWeekPresets(c *gin.Context) {
	c.JSON(http.StatusOK, models.WorkWeekPresets)
}

// GetOptimizationStrategies returns available optimization strategies
func (h *Handler) GetOptimizationStrategies(c *gin.Context) {
	c.JSON(http.StatusOK, []map[string]string{
		{"id": models.StrategyBridgeHolidays, "name": "Bridge Holidays", "description": "Most days off per vacation day: bridges between holidays and weekends"},
		{"id": models.StrategyLongestBlocks, "name": "Longest Blocks", "description": "A few long consecutive vacation periods"},
		{"id": models.StrategyBalanced, "name": "Balanced", "description": "Balance between efficiency and length of vacation blocks"},
		{"id": models.StrategySmart, "name": "Smart (AI)", "description": "AI picks among the best breaks, following your notes"},
	})
}

// ---------- persistence helpers ----------

func (h *Handler) getOrCreateYearConfig(year int) (models.YearConfig, error) {
	config, err := h.getYearConfigOnly(year)
	if err == nil {
		return config, nil
	}
	if err != sql.ErrNoRows {
		return config, err
	}

	if prev, prevErr := h.getYearConfigOnly(year - 1); prevErr == nil {
		config = prev
	} else {
		config = models.YearConfig{
			VacationDays:         22,
			OptimizationStrategy: models.StrategyBalanced,
			WorkWeek:             []string{"monday", "tuesday", "wednesday", "thursday", "friday"},
		}
		if n, err := strconv.Atoi(h.setting("default_vacation_days")); err == nil && n >= 0 && n <= 366 {
			config.VacationDays = n
		}
		if s := h.setting("default_optimization_strategy"); validStrategies[s] {
			config.OptimizationStrategy = s
		}
		var ww []string
		if json.Unmarshal([]byte(h.setting("default_work_week")), &ww) == nil {
			if n, err := normalizeWorkWeek(ww); err == nil {
				config.WorkWeek = n
			}
		}
	}
	config.ID = 0
	config.Year = year

	workWeekJSON, _ := json.Marshal(config.WorkWeek)
	if _, err := h.db.Exec(`INSERT OR IGNORE INTO year_config (year, vacation_days, reserved_days, optimization_strategy, work_week, optimizer_notes) VALUES (?, ?, ?, ?, ?, ?)`,
		year, config.VacationDays, config.ReservedDays, config.OptimizationStrategy, string(workWeekJSON), config.OptimizerNotes); err != nil {
		return config, err
	}
	return h.getYearConfigOnly(year)
}

func (h *Handler) getYearConfigOnly(year int) (models.YearConfig, error) {
	var config models.YearConfig
	var workWeekJSON string
	err := h.db.QueryRow(`SELECT id, year, vacation_days, COALESCE(reserved_days, 0), COALESCE(optimization_strategy, 'balanced'), work_week, COALESCE(optimizer_notes, ''), COALESCE(created_at, ''), COALESCE(updated_at, '') FROM year_config WHERE year = ?`, year).
		Scan(&config.ID, &config.Year, &config.VacationDays, &config.ReservedDays, &config.OptimizationStrategy, &workWeekJSON, &config.OptimizerNotes, &config.CreatedAt, &config.UpdatedAt)
	if err != nil {
		return config, err
	}
	var ww []string
	json.Unmarshal([]byte(workWeekJSON), &ww)
	if n, err := normalizeWorkWeek(ww); err == nil {
		config.WorkWeek = n
	} else {
		config.WorkWeek = []string{"monday", "tuesday", "wednesday", "thursday", "friday"}
	}
	return config, nil
}

func (h *Handler) getVacations(year int) ([]models.VacationDay, error) {
	rows, err := h.db.Query(`SELECT id, year, date, is_manual, COALESCE(note, ''), COALESCE(created_at, '') FROM vacation_days WHERE year = ? ORDER BY date`, year)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	vacations := []models.VacationDay{}
	for rows.Next() {
		var v models.VacationDay
		if err := rows.Scan(&v.ID, &v.Year, &v.Date, &v.IsManual, &v.Note, &v.CreatedAt); err != nil {
			return nil, err
		}
		vacations = append(vacations, v)
	}
	return vacations, rows.Err()
}

func (h *Handler) getOptimalVacations(year int) ([]models.OptimalVacation, error) {
	rows, err := h.db.Query(`SELECT id, year, date, COALESCE(block_id, 0), COALESCE(consecutive_days, 0), COALESCE(created_at, '') FROM optimal_vacations WHERE year = ? ORDER BY date`, year)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	vacations := []models.OptimalVacation{}
	for rows.Next() {
		var v models.OptimalVacation
		if err := rows.Scan(&v.ID, &v.Year, &v.Date, &v.BlockID, &v.ConsecutiveDays, &v.CreatedAt); err != nil {
			return nil, err
		}
		vacations = append(vacations, v)
	}
	return vacations, rows.Err()
}

func buildCalendarDays(year int, config models.YearConfig, holidayList []holidays.PortugueseHoliday, manualVacations []models.VacationDay, optimalVacations []models.OptimalVacation) []models.CalendarDay {
	holidayMap := map[string]string{}
	for _, h := range holidayList {
		holidayMap[h.Date] = h.Name
	}
	manualMap := map[string]bool{}
	for _, v := range manualVacations {
		manualMap[v.Date] = true
	}
	optimalMap := map[string]int{}
	for _, v := range optimalVacations {
		optimalMap[v.Date] = v.BlockID
	}
	workDaySet := map[string]bool{}
	for _, d := range config.WorkWeek {
		workDaySet[d] = true
	}

	var days []models.CalendarDay
	for d := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC); d.Year() == year; d = d.AddDate(0, 0, 1) {
		dateStr := d.Format(dateFmt)
		dayOfWeek := weekdayToString(d.Weekday())
		holidayName, isHoliday := holidayMap[dateStr]
		isManual := manualMap[dateStr]
		blockID, isOptimal := optimalMap[dateStr]
		days = append(days, models.CalendarDay{
			Date:        dateStr,
			DayOfWeek:   dayOfWeek,
			IsWeekend:   !workDaySet[dayOfWeek],
			IsHoliday:   isHoliday,
			HolidayName: holidayName,
			IsVacation:  isManual || isOptimal,
			IsManual:    isManual,
			IsOptimal:   isOptimal,
			BlockID:     blockID,
		})
	}
	return days
}

// calculateSummary counts against the year's own work week. "Total days off" is every day of
// a break that contains a vacation day or a holiday on a working day (each day counted once);
// "longest block" is the longest break that contains a vacation day (manual or optimized).
func calculateSummary(year int, config models.YearConfig, manualVacations []models.VacationDay, optimalVacations []models.OptimalVacation, holidayList []holidays.PortugueseHoliday) models.CalendarSummary {
	work := map[string]bool{}
	for _, d := range config.WorkWeek {
		work[d] = true
	}
	hol := map[string]bool{}
	for _, h := range holidayList {
		hol[h.Date] = true
	}
	vac := map[string]bool{}
	for _, v := range manualVacations {
		vac[v.Date] = true
	}
	for _, v := range optimalVacations {
		vac[v.Date] = true
	}

	type dayInfo struct{ off, special, vacation bool }
	var days []dayInfo
	for d := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC); d.Year() == year; d = d.AddDate(0, 0, 1) {
		s := d.Format(dateFmt)
		isWork := work[weekdayToString(d.Weekday())]
		days = append(days, dayInfo{
			off:      !isWork || hol[s] || vac[s],
			special:  vac[s] || (isWork && hol[s]),
			vacation: vac[s],
		})
	}

	totalOff, longest := 0, 0
	for i := 0; i < len(days); {
		if !days[i].off {
			i++
			continue
		}
		j, special, vacation := i, false, false
		for j < len(days) && days[j].off {
			special = special || days[j].special
			vacation = vacation || days[j].vacation
			j++
		}
		if special {
			totalOff += j - i
		}
		if vacation && j-i > longest {
			longest = j - i
		}
		i = j
	}

	used := len(vac)
	return models.CalendarSummary{
		TotalVacationDays:     config.VacationDays,
		UsedVacationDays:      used,
		RemainingVacationDays: config.VacationDays - config.ReservedDays - used,
		TotalHolidays:         len(holidayList),
		LongestVacationBlock:  longest,
		TotalDaysOff:          totalOff,
	}
}
