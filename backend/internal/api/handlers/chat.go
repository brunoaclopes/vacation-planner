package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"
	openai "github.com/sashabaranov/go-openai"

	"github.com/bruno.lopes/calendar/backend/internal/ai"
	"github.com/bruno.lopes/calendar/backend/internal/models"
)

// GetAvailableModels lists the chat models of the configured provider
func (h *Handler) GetAvailableModels(c *gin.Context) {
	cfg, err := ai.LoadConfig(h.db)
	// Listing models must work before a model is chosen.
	if err != nil && !(cfg.Provider == ai.ProviderOpenAICompatible && cfg.BaseURL != "") {
		badRequest(c, err.Error())
		return
	}
	list, err := cfg.ListModels(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	if list == nil {
		list = []ai.Model{}
	}
	c.JSON(http.StatusOK, list)
}

const chatSystemPrompt = `You are a helpful vacation planning assistant. You help users plan their vacation days optimally around Portuguese holidays.

Today is %s.

Current calendar context for year %d:
%s

You can help users:
1. Add or remove vacation days (both manual and optimized)
2. Change vacation settings (number of days, reserved days, optimization strategy, work week)
3. Run optimization to suggest best vacation days
4. Answer questions about holidays and vacation planning
5. Reorganize vacation days when all days are used

Rules:
- Vacation days can only be on working days of the work week, never on holidays or days off.
- Reserved days are kept aside for emergencies and are not planned by the optimizer.
  Available for planning = total vacation days - reserved days.
- When all days are used and the user wants changes, suggest which days to remove, or clearing
  optimized days and optimizing again. To move days, remove first, then add.

Response format:
- Talk naturally to the user. Never mention JSON, action blocks or anything technical.
- To change something, include action blocks in your answer; the app runs them automatically
  and hides them from the user. You can include several:
{"action": "add_vacation", "dates": ["%d-01-06", "%d-01-07"]}
{"action": "remove_vacation", "dates": ["%d-01-06"]}
{"action": "clear_optimized"}
{"action": "clear_all_vacations"}
{"action": "update_config", "vacation_days": 22, "reserved_days": 3, "optimization_strategy": "balanced", "work_week": ["monday","tuesday","wednesday","thursday","friday"]}
{"action": "optimize"}
- Only use clear_all_vacations when the user explicitly asks to remove all their vacation days.

Optimization strategies:
- "bridge_holidays": most days off per vacation day (bridges between holidays and weekends)
- "longest_blocks": a few long consecutive vacation periods
- "balanced": balance between efficiency and block length
- "smart": the AI picks among the best breaks following the user's notes

Work week days: monday, tuesday, wednesday, thursday, friday, saturday, sunday`

// Chat handles AI chat interactions
func (h *Handler) Chat(c *gin.Context) {
	year, ok := yearParam(c, "year")
	if !ok {
		return
	}
	var input struct {
		Message string `json:"message" binding:"required"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		badRequest(c, err.Error())
		return
	}
	input.Message = strings.TrimSpace(input.Message)
	if input.Message == "" || len(input.Message) > 4000 {
		badRequest(c, "Message must be between 1 and 4000 characters")
		return
	}

	cfg, err := ai.LoadConfig(h.db)
	if err != nil {
		badRequest(c, err.Error())
		return
	}

	messages := []openai.ChatCompletionMessage{{
		Role:    openai.ChatMessageRoleSystem,
		Content: fmt.Sprintf(chatSystemPrompt, h.now().Format("2006-01-02 (Monday)"), year, h.getCalendarContext(year), year, year, year),
	}}
	messages = append(messages, h.getChatHistoryMessages(year, 10)...)
	messages = append(messages, openai.ChatCompletionMessage{Role: openai.ChatMessageRoleUser, Content: input.Message})

	assistantMessage, err := cfg.Chat(c.Request.Context(), messages, false)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "Failed to get AI response: " + err.Error()})
		return
	}

	// Store the exchange only once it succeeded, so a failed call leaves no dangling message.
	h.db.Exec(`INSERT INTO chat_history (year, role, content) VALUES (?, 'user', ?)`, year, input.Message)
	h.db.Exec(`INSERT INTO chat_history (year, role, content) VALUES (?, 'assistant', ?)`, year, assistantMessage)

	action := h.parseAndExecuteAction(year, assistantMessage)
	c.JSON(http.StatusOK, gin.H{
		"message":   assistantMessage,
		"action":    action,
		"hasAction": action != nil,
	})
}

// GetChatHistory returns chat history for a year
func (h *Handler) GetChatHistory(c *gin.Context) {
	year, ok := yearParam(c, "year")
	if !ok {
		return
	}
	rows, err := h.db.Query(`SELECT id, year, role, content, created_at FROM chat_history WHERE year = ? ORDER BY id ASC`, year)
	if err != nil {
		serverError(c, err)
		return
	}
	defer rows.Close()
	messages := []models.ChatMessage{}
	for rows.Next() {
		var msg models.ChatMessage
		if err := rows.Scan(&msg.ID, &msg.Year, &msg.Role, &msg.Content, &msg.CreatedAt); err != nil {
			serverError(c, err)
			return
		}
		messages = append(messages, msg)
	}
	c.JSON(http.StatusOK, messages)
}

// ClearChatHistory clears chat history for a year
func (h *Handler) ClearChatHistory(c *gin.Context) {
	year, ok := yearParam(c, "year")
	if !ok {
		return
	}
	if _, err := h.db.Exec(`DELETE FROM chat_history WHERE year = ?`, year); err != nil {
		serverError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Chat history cleared"})
}

func (h *Handler) getCalendarContext(year int) string {
	config, _ := h.getOrCreateYearConfig(year)
	workCity := h.getWorkCity()
	holidayList := h.holidaysFor(year)
	manualVacations, _ := h.getVacations(year)
	optimalVacations, _ := h.getOptimalVacations(year)

	var sb strings.Builder
	fmt.Fprintf(&sb, "Year: %d\n", year)
	fmt.Fprintf(&sb, "Optimization strategy: %s\n", config.OptimizationStrategy)
	fmt.Fprintf(&sb, "Work week: %s\n", strings.Join(config.WorkWeek, ", "))
	if workCity != "" {
		fmt.Fprintf(&sb, "Work city: %s (includes municipal holidays)\n", workCity)
	}
	if config.OptimizerNotes != "" {
		fmt.Fprintf(&sb, "User notes for the optimizer: %s\n", config.OptimizerNotes)
	}

	sb.WriteString("\nHolidays:\n")
	for _, hol := range holidayList {
		fmt.Fprintf(&sb, "- %s: %s (%s)\n", hol.Date, hol.Name, hol.Type)
	}

	if len(manualVacations) > 0 {
		fmt.Fprintf(&sb, "\nManually set vacation days (%d):\n", len(manualVacations))
		for _, v := range manualVacations {
			fmt.Fprintf(&sb, "- %s\n", v.Date)
		}
	} else {
		sb.WriteString("\nNo manual vacation days set.\n")
	}

	if len(optimalVacations) > 0 {
		fmt.Fprintf(&sb, "\nOptimized vacation days (%d):\n", len(optimalVacations))
		blocks := map[int][]string{}
		for _, v := range optimalVacations {
			blocks[v.BlockID] = append(blocks[v.BlockID], v.Date)
		}
		ids := make([]int, 0, len(blocks))
		for id := range blocks {
			ids = append(ids, id)
		}
		sort.Ints(ids)
		for _, id := range ids {
			dates := blocks[id]
			sort.Strings(dates)
			fmt.Fprintf(&sb, "- %s\n", strings.Join(dates, ", "))
		}
	} else {
		sb.WriteString("\nNo optimized vacation days.\n")
	}

	used := len(manualVacations) + len(optimalVacations)
	plannable := config.VacationDays - config.ReservedDays
	remaining := plannable - used
	sb.WriteString("\nVacation budget:\n")
	fmt.Fprintf(&sb, "- Total vacation days: %d\n", config.VacationDays)
	fmt.Fprintf(&sb, "- Reserved for emergencies: %d\n", config.ReservedDays)
	fmt.Fprintf(&sb, "- Available for planning: %d\n", plannable)
	fmt.Fprintf(&sb, "- Planned: %d (manual %d, optimized %d)\n", used, len(manualVacations), len(optimalVacations))
	fmt.Fprintf(&sb, "- Remaining to plan: %d\n", remaining)
	if remaining < 0 {
		fmt.Fprintf(&sb, "OVER BUDGET by %d days.\n", -remaining)
	}
	return sb.String()
}

func (h *Handler) getChatHistoryMessages(year int, limit int) []openai.ChatCompletionMessage {
	rows, err := h.db.Query(`SELECT role, content FROM chat_history WHERE year = ? ORDER BY id DESC LIMIT ?`, year, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var messages []openai.ChatCompletionMessage
	for rows.Next() {
		var role, content string
		if rows.Scan(&role, &content) != nil || (role != "user" && role != "assistant") {
			continue
		}
		messages = append([]openai.ChatCompletionMessage{{Role: role, Content: content}}, messages...)
	}
	return messages
}

// findActions returns every {"action": ...} JSON object in the text.
func findActions(message string) []map[string]interface{} {
	var actions []map[string]interface{}
	for i := 0; i < len(message); {
		idx := strings.Index(message[i:], "{")
		if idx < 0 {
			break
		}
		start := i + idx
		obj := extractObject(message[start:])
		if obj == "" {
			i = start + 1
			continue
		}
		var action map[string]interface{}
		if json.Unmarshal([]byte(obj), &action) == nil {
			if _, ok := action["action"].(string); ok {
				actions = append(actions, action)
				i = start + len(obj)
				continue
			}
		}
		i = start + 1
	}
	return actions
}

// extractObject returns the balanced JSON object at the start of s (string-aware).
func extractObject(s string) string {
	depth, inStr, esc := 0, false, false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case esc:
			esc = false
		case ch == '\\' && inStr:
			esc = true
		case ch == '"':
			inStr = !inStr
		case inStr:
		case ch == '{':
			depth++
		case ch == '}':
			depth--
			if depth == 0 {
				return s[:i+1]
			}
		}
	}
	return ""
}

func (h *Handler) parseAndExecuteAction(year int, message string) map[string]interface{} {
	actions := findActions(message)
	for _, a := range actions {
		if err := h.executeSingleAction(year, a); err != nil {
			a["error"] = err.Error()
		}
	}
	switch len(actions) {
	case 0:
		return nil
	case 1:
		return actions[0]
	}
	return map[string]interface{}{"action": "multiple", "actions": actions, "actionCount": len(actions)}
}

func stringList(v interface{}) []string {
	items, _ := v.([]interface{})
	var out []string
	for _, it := range items {
		if s, ok := it.(string); ok {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}

func intField(action map[string]interface{}, key string) *int {
	f, ok := action[key].(float64)
	if !ok {
		return nil
	}
	n := int(f)
	return &n
}

// executeSingleAction validates and applies one action requested by the model.
func (h *Handler) executeSingleAction(year int, action map[string]interface{}) error {
	actionType, _ := action["action"].(string)
	config, err := h.getOrCreateYearConfig(year)
	if err != nil {
		return err
	}

	switch actionType {
	case "add_vacation":
		hols := h.holidaysFor(year)
		var valid, skipped []string
		for _, d := range stringList(action["dates"]) {
			if err := validateVacationDate(year, d, config.WorkWeek, hols); err != nil {
				skipped = append(skipped, d)
				continue
			}
			valid = append(valid, d)
		}
		if len(skipped) > 0 {
			action["skipped_dates"] = skipped
		}
		return h.addManualVacations(year, valid, "")
	case "remove_vacation":
		for _, d := range stringList(action["dates"]) {
			if _, err := h.db.Exec(`DELETE FROM vacation_days WHERE year = ? AND date = ?`, year, d); err != nil {
				return err
			}
			if _, err := h.db.Exec(`DELETE FROM optimal_vacations WHERE year = ? AND date = ?`, year, d); err != nil {
				return err
			}
		}
	case "clear_optimized":
		_, err := h.db.Exec(`DELETE FROM optimal_vacations WHERE year = ?`, year)
		action["cleared"] = "optimized"
		return err
	case "clear_all_vacations":
		if _, err := h.db.Exec(`DELETE FROM vacation_days WHERE year = ?`, year); err != nil {
			return err
		}
		_, err := h.db.Exec(`DELETE FROM optimal_vacations WHERE year = ?`, year)
		action["cleared"] = "all"
		return err
	case "update_config":
		var strategy *string
		if s, ok := action["optimization_strategy"].(string); ok {
			strategy = &s
		}
		if err := applyConfigUpdate(&config, intField(action, "vacation_days"), intField(action, "reserved_days"), strategy, stringList(action["work_week"]), nil); err != nil {
			return err
		}
		return h.saveYearConfig(config)
	case "optimize":
		// The frontend calls the optimize endpoint.
		action["triggerOptimize"] = true
	default:
		return fmt.Errorf("unknown action %q", actionType)
	}
	return nil
}
