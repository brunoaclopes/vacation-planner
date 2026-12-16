package holidays

// Company calendar: a company can publish its own set of holidays (for example a Google
// Calendar). When one is configured it replaces the computed national + municipal holidays
// (mode "replace", the default) or is added to them (mode "add"). The calendar is read as
// iCalendar (.ics), cached in memory and in the database, and refreshed in the background.

import (
	"bufio"
	"database/sql"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	CompanyModeReplace = "replace"
	CompanyModeAdd     = "add"

	companyRefreshAfter = 12 * time.Hour
	maxCalendarBytes    = 10 << 20
	maxEventDays        = 62 // longer all-day events are not holidays (e.g. "Q1")
)

type companyEntry struct {
	source    string // the configured value the data came from
	holidays  []PortugueseHoliday
	name      string // calendar name (X-WR-CALNAME)
	err       string
	fetchedAt time.Time
}

var (
	companySource     string
	companyMode       = CompanyModeReplace
	companyCache      *companyEntry
	companyRefreshing bool
	// fetchCompany is a variable so tests can replace the network call.
	fetchCompany = fetchCompanyCalendar
)

// SetCompanyCalendar sets the company calendar (a Google Calendar link or ID, or an iCal URL;
// empty disables it) and how it combines with the standard holidays.
func SetCompanyCalendar(source, mode string) {
	source = strings.TrimSpace(source)
	if mode != CompanyModeAdd {
		mode = CompanyModeReplace
	}
	mu.Lock()
	defer mu.Unlock()
	if source != companySource {
		companyCache = nil
	}
	companySource, companyMode = source, mode
}

// CompanyCalendarURLs turns what the user pasted into the iCal URLs to download:
//   - a Google Calendar embed link (…/calendar/embed?src=ID&src=ID2…): every src
//   - a Google "add calendar" link (…?cid=ID, possibly base64): that calendar
//   - a bare Google calendar ID (xxx@group.calendar.google.com)
//   - any http(s) or webcal iCal address, used as is
func CompanyCalendarURLs(source string) ([]string, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return nil, nil
	}
	if !strings.Contains(source, "://") {
		if strings.Contains(source, "@") && !strings.ContainsAny(source, " /") {
			return []string{googleICalURL(source)}, nil
		}
		return nil, fmt.Errorf("the company calendar must be a link (Google Calendar or iCal) or a Google calendar ID")
	}
	u, err := url.Parse(source)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("the company calendar link is not a valid URL")
	}
	switch u.Scheme {
	case "webcal", "webcals":
		u.Scheme = "https"
		return []string{u.String()}, nil
	case "http", "https":
	default:
		return nil, fmt.Errorf("the company calendar link must start with http(s):// or webcal://")
	}

	if u.Host == "calendar.google.com" && !strings.Contains(u.Path, "/ical/") {
		q := u.Query()
		var ids []string
		for _, id := range q["src"] {
			if id = strings.TrimSpace(id); id != "" {
				ids = append(ids, id)
			}
		}
		for _, cid := range q["cid"] {
			ids = append(ids, decodeGoogleCID(cid))
		}
		if len(ids) == 0 {
			return nil, fmt.Errorf("this Google Calendar link does not name a calendar; use the calendar's public or secret iCal address (Calendar settings > Integrate calendar)")
		}
		var urls []string
		for _, id := range ids {
			urls = append(urls, googleICalURL(id))
		}
		return urls, nil
	}
	return []string{u.String()}, nil
}

func googleICalURL(id string) string {
	// QueryEscape also encodes '@' (PathEscape keeps it), the form Google itself uses.
	return "https://calendar.google.com/calendar/ical/" + url.QueryEscape(id) + "/public/basic.ics"
}

// decodeGoogleCID handles "add calendar" links, whose cid is the calendar ID either plain
// or base64-encoded.
func decodeGoogleCID(cid string) string {
	cid = strings.TrimSpace(cid)
	if strings.Contains(cid, "@") {
		return cid
	}
	for _, enc := range []*base64.Encoding{base64.RawURLEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.StdEncoding} {
		if b, err := enc.DecodeString(cid); err == nil && strings.Contains(string(b), "@") {
			return string(b)
		}
	}
	return cid
}

// companyState returns the configured mode and the company holidays (all years), loading or
// refreshing them as needed. configured is false when no company calendar is set.
func companyState() (configured bool, mode string, e *companyEntry) {
	mu.Lock()
	source, mode, e, db := companySource, companyMode, companyCache, store
	if source == "" {
		mu.Unlock()
		return false, mode, nil
	}
	if e != nil {
		stale := time.Since(e.fetchedAt) > companyRefreshAfter ||
			(e.err != "" && time.Since(e.fetchedAt) > retryAfter)
		if stale && !companyRefreshing {
			companyRefreshing = true
			go refreshCompany(source, e)
		}
		mu.Unlock()
		return true, mode, e
	}
	mu.Unlock()

	// First use: the database copy (instant, survives outages), else download now.
	if db != nil {
		if body, fetchedAt, ok := loadCompanyFromDB(db, source); ok {
			name, list := parseCompanyICS(body)
			e = &companyEntry{source: source, holidays: list, name: name, fetchedAt: fetchedAt}
			mu.Lock()
			if companySource == source && companyCache == nil {
				companyCache = e
			}
			mu.Unlock()
			return companyState() // applies the staleness check
		}
	}
	e = loadCompany(source, nil)
	return true, mode, e
}

func refreshCompany(source string, prev *companyEntry) {
	defer func() {
		mu.Lock()
		companyRefreshing = false
		mu.Unlock()
	}()
	loadCompany(source, prev)
}

// loadCompany downloads the calendar and stores the result; on failure the previous
// holidays are kept and the error is reported.
func loadCompany(source string, prev *companyEntry) *companyEntry {
	entry := &companyEntry{source: source, fetchedAt: time.Now()}
	body, err := fetchCompany(source)
	if err != nil {
		log.Printf("company calendar: %v", err)
		entry.err = err.Error()
		if prev != nil {
			entry.holidays, entry.name = prev.holidays, prev.name
		}
	} else {
		entry.name, entry.holidays = parseCompanyICS(body)
		mu.Lock()
		db := store
		mu.Unlock()
		if db != nil {
			saveCompanyToDB(db, source, body)
		}
	}
	mu.Lock()
	if companySource == source {
		companyCache = entry
	}
	mu.Unlock()
	return entry
}

// RefreshCompanyCalendar downloads the company calendar again (if one is configured).
func RefreshCompanyCalendar() {
	mu.Lock()
	source, prev := companySource, companyCache
	mu.Unlock()
	if source != "" {
		loadCompany(source, prev)
	}
}

// CompanyPreview downloads a calendar without saving it, so the settings page can show
// what it contains before it is used.
func CompanyPreview(source string) (name string, list []PortugueseHoliday, err error) {
	body, err := fetchCompany(source)
	if err != nil {
		return "", nil, err
	}
	name, list = parseCompanyICS(body)
	return name, list, nil
}

func fetchCompanyCalendar(source string) (string, error) {
	urls, err := CompanyCalendarURLs(source)
	if err != nil {
		return "", err
	}
	var parts []string
	for _, u := range urls {
		body, err := fetchICS(u)
		if err != nil {
			return "", err
		}
		parts = append(parts, body)
	}
	return strings.Join(parts, "\n"), nil
}

func fetchICS(u string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return "", fmt.Errorf("invalid company calendar address")
	}
	req.Header.Set("Accept", "text/calendar, */*")
	req.Header.Set("User-Agent", "vacation-planner")
	resp, err := httpClient.Do(req)
	if err != nil {
		// Secret iCal addresses carry a token in the URL: keep the URL out of the message.
		return "", fmt.Errorf("could not reach the company calendar (%s)", hostOf(u))
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		msg := fmt.Sprintf("the company calendar is not public (status %d)", resp.StatusCode)
		if strings.Contains(u, "calendar.google.com") {
			msg += "; make it public or use its \"Secret address in iCal format\" from Google Calendar settings"
		}
		return "", fmt.Errorf("%s", msg)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the company calendar returned status %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxCalendarBytes))
	if err != nil {
		return "", fmt.Errorf("failed to read the company calendar")
	}
	body := string(b)
	if !strings.Contains(body, "BEGIN:VCALENDAR") {
		return "", fmt.Errorf("the company calendar address did not return an iCal calendar")
	}
	return body, nil
}

func hostOf(u string) string {
	if p, err := url.Parse(u); err == nil {
		return p.Host
	}
	return "?"
}

// ---------- iCalendar parsing ----------

type icsProp struct {
	name   string
	params map[string]string
	value  string
}

// unfoldICS splits the text into logical lines (RFC 5545 §3.1: a line starting with a space
// or tab continues the previous one).
func unfoldICS(text string) []string {
	var lines []string
	sc := bufio.NewScanner(strings.NewReader(text))
	sc.Buffer(make([]byte, 64*1024), maxCalendarBytes)
	for sc.Scan() {
		l := strings.TrimRight(sc.Text(), "\r")
		if len(l) > 0 && (l[0] == ' ' || l[0] == '\t') && len(lines) > 0 {
			lines[len(lines)-1] += l[1:]
			continue
		}
		lines = append(lines, l)
	}
	return lines
}

func parseProp(line string) (icsProp, bool) {
	// The value starts at the first ':' that is not inside a quoted parameter.
	inQuote, colon := false, -1
	for i, r := range line {
		if r == '"' {
			inQuote = !inQuote
		} else if r == ':' && !inQuote {
			colon = i
			break
		}
	}
	if colon < 0 {
		return icsProp{}, false
	}
	head := strings.Split(line[:colon], ";")
	p := icsProp{name: strings.ToUpper(head[0]), params: map[string]string{}, value: line[colon+1:]}
	for _, kv := range head[1:] {
		if k, v, ok := strings.Cut(kv, "="); ok {
			p.params[strings.ToUpper(k)] = strings.Trim(v, `"`)
		}
	}
	return p, true
}

func unescapeText(s string) string {
	r := strings.NewReplacer(`\n`, "\n", `\N`, "\n", `\,`, ",", `\;`, ";", `\\`, `\`)
	return r.Replace(s)
}

// parseICSDate reads a DATE value; allDay is false for DATE-TIME values.
func parseICSDate(p icsProp) (t time.Time, allDay bool, ok bool) {
	v := strings.TrimSpace(p.value)
	if len(v) < 8 {
		return time.Time{}, false, false
	}
	d, err := time.Parse("20060102", v[:8])
	if err != nil {
		return time.Time{}, false, false
	}
	allDay = p.params["VALUE"] == "DATE" || len(v) == 8
	return d, allDay, true
}

type icsEvent struct {
	summary, description, status string
	start, end                   time.Time
	hasEnd, allDay, ok           bool
	rrule                        string
	exdates                      map[string]bool
}

// parseCompanyICS returns the calendar name and every all-day event as a holiday, one
// entry per day (multi-day events are expanded, yearly recurrences are repeated). Timed
// events (meetings) are ignored, as are cancelled events and Google's "Observance" entries
// (Valentine's Day, daylight saving…), which are not days off.
func parseCompanyICS(text string) (string, []PortugueseHoliday) {
	var calName string
	var events []icsEvent
	var cur *icsEvent
	depth := 0 // nested components inside VEVENT (VALARM)
	for _, line := range unfoldICS(text) {
		p, ok := parseProp(line)
		if !ok {
			continue
		}
		switch {
		case p.name == "BEGIN" && strings.EqualFold(p.value, "VEVENT"):
			cur = &icsEvent{exdates: map[string]bool{}}
			depth = 0
			continue
		case p.name == "END" && strings.EqualFold(p.value, "VEVENT"):
			if cur != nil {
				events = append(events, *cur)
			}
			cur = nil
			continue
		case p.name == "X-WR-CALNAME" && calName == "":
			calName = unescapeText(p.value)
		}
		if cur == nil {
			continue
		}
		if p.name == "BEGIN" {
			depth++
			continue
		}
		if p.name == "END" {
			depth--
			continue
		}
		if depth > 0 {
			continue
		}
		switch p.name {
		case "SUMMARY":
			cur.summary = strings.TrimSpace(unescapeText(p.value))
		case "DESCRIPTION":
			cur.description = unescapeText(p.value)
		case "STATUS":
			cur.status = strings.ToUpper(strings.TrimSpace(p.value))
		case "DTSTART":
			cur.start, cur.allDay, cur.ok = parseICSDate(p)
		case "DTEND":
			if t, _, ok := parseICSDate(p); ok {
				cur.end, cur.hasEnd = t, true
			}
		case "RRULE":
			cur.rrule = strings.ToUpper(p.value)
		case "EXDATE":
			for _, v := range strings.Split(p.value, ",") {
				if t, _, ok := parseICSDate(icsProp{value: v, params: p.params}); ok {
					cur.exdates[t.Format(dateLayout)] = true
				}
			}
		}
	}

	seen := map[string]int{} // date -> index in list
	var list []PortugueseHoliday
	add := func(d time.Time, name string) {
		ds := d.Format(dateLayout)
		if i, ok := seen[ds]; ok {
			if !strings.Contains(list[i].Name, name) {
				list[i].Name += " / " + name
			}
			return
		}
		seen[ds] = len(list)
		list = append(list, PortugueseHoliday{Date: ds, Name: name, Type: "company"})
	}

	for _, ev := range events {
		if !ev.ok || !ev.allDay || ev.status == "CANCELLED" {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(ev.description), "Observance") {
			continue
		}
		name := ev.summary
		if name == "" {
			name = "Company holiday"
		}
		days := 1
		if ev.hasEnd && ev.end.After(ev.start) {
			days = int(ev.end.Sub(ev.start).Hours()/24 + 0.5) // DTEND is exclusive for dates
		}
		if days > maxEventDays {
			continue
		}
		for _, start := range occurrences(ev) {
			for i := 0; i < days; i++ {
				add(start.AddDate(0, 0, i), name)
			}
		}
	}
	sortHolidays(list)
	return calName, list
}

const dateLayout = "2006-01-02"

// occurrences expands yearly rules (the usual way to enter a fixed holiday once); any other
// rule keeps only the first occurrence.
func occurrences(ev icsEvent) []time.Time {
	if ev.rrule == "" {
		return []time.Time{ev.start}
	}
	rule := map[string]string{}
	for _, part := range strings.Split(ev.rrule, ";") {
		if k, v, ok := strings.Cut(part, "="); ok {
			rule[k] = v
		}
	}
	if rule["FREQ"] != "YEARLY" {
		return []time.Time{ev.start}
	}
	interval := 1
	if n, err := strconv.Atoi(rule["INTERVAL"]); err == nil && n > 0 {
		interval = n
	}
	count := -1
	if n, err := strconv.Atoi(rule["COUNT"]); err == nil && n > 0 {
		count = n
	}
	until := time.Date(2100, 12, 31, 0, 0, 0, 0, time.UTC)
	if v := rule["UNTIL"]; len(v) >= 8 {
		if t, err := time.Parse("20060102", v[:8]); err == nil {
			until = t
		}
	}
	var out []time.Time
	for i := 0; count < 0 || i < count; i++ {
		d := ev.start.AddDate(i*interval, 0, 0)
		if d.After(until) || d.Year() > 2100 {
			break
		}
		if d.Day() != ev.start.Day() { // 29 February in a non-leap year
			continue
		}
		if !ev.exdates[d.Format(dateLayout)] {
			out = append(out, d)
		}
	}
	return out
}

// companyForYear returns the company holidays of year. use is true when they replace the
// standard holidays; add is true when they are added to them.
func companyForYear(year int) (list []PortugueseHoliday, replace, add bool) {
	configured, mode, e := companyState()
	if !configured || e == nil {
		return nil, false, false
	}
	prefix := fmt.Sprintf("%04d-", year)
	for _, h := range e.holidays {
		if strings.HasPrefix(h.Date, prefix) {
			list = append(list, h)
		}
	}
	if len(list) == 0 {
		// Nothing for this year (not published yet, or the download failed): keep the
		// standard holidays rather than a year without any.
		return nil, false, false
	}
	return list, mode == CompanyModeReplace, mode == CompanyModeAdd
}

// ---------- persistence ----------

func loadCompanyFromDB(db *sql.DB, source string) (body string, fetchedAt time.Time, ok bool) {
	var ts int64
	err := db.QueryRow(`SELECT body, fetched_at FROM company_calendar WHERE source = ?`, source).Scan(&body, &ts)
	if err != nil {
		return "", time.Time{}, false
	}
	return body, time.Unix(ts, 0), true
}

func saveCompanyToDB(db *sql.DB, source, body string) {
	tx, err := db.Begin()
	if err != nil {
		return
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM company_calendar`); err != nil {
		return
	}
	if _, err := tx.Exec(`INSERT INTO company_calendar (source, body, fetched_at) VALUES (?, ?, ?)`, source, body, time.Now().Unix()); err != nil {
		return
	}
	tx.Commit()
}
