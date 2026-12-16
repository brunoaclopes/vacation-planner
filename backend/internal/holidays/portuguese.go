// Package holidays provides Portuguese national holidays (computed locally, so any year works
// without network access) and municipal holidays (fetched from Calendarific, cached in memory
// and in the database so a failing API never loses them).
package holidays

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// PortugueseHoliday represents a Portuguese holiday
type PortugueseHoliday struct {
	Date     string `json:"date"`
	Name     string `json:"name"`
	Type     string `json:"type"`     // "national", "municipal" or "company"
	Location string `json:"location"` // City/location for municipal holidays
}

// Status describes whether the holiday data for a year is complete.
type Status struct {
	Year            int       `json:"year"`
	NationalLoaded  bool      `json:"national_loaded"`
	MunicipalLoaded bool      `json:"municipal_loaded"`
	MunicipalError  string    `json:"municipal_error,omitempty"`
	LastUpdated     time.Time `json:"last_updated"`
	// Kept for the frontend notification; there is no background retry loop any more:
	// a failed municipal fetch is retried on the next request after retryAfter.
	RetryCount int  `json:"retry_count"`
	MaxRetries int  `json:"max_retries"`
	IsRetrying bool `json:"is_retrying"`
	HasErrors  bool `json:"has_errors"`

	// Company calendar (only when one is configured).
	CompanyConfigured bool   `json:"company_configured"`
	CompanyMode       string `json:"company_mode,omitempty"`
	CompanyName       string `json:"company_name,omitempty"`
	CompanyLoaded     bool   `json:"company_loaded"`   // it has holidays for this year and they are used
	CompanyHolidays   int    `json:"company_holidays"` // how many, for this year
	CompanyError      string `json:"company_error,omitempty"`
}

// CalendarificResponse represents the response from Calendarific API
type CalendarificResponse struct {
	Meta struct {
		Code int `json:"code"`
	} `json:"meta"`
	Response struct {
		Holidays []CalendarificHoliday `json:"holidays"`
	} `json:"response"`
}

// CalendarificHoliday represents a holiday from Calendarific API
type CalendarificHoliday struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Date        struct {
		ISO string `json:"iso"`
	} `json:"date"`
	Type        []string    `json:"type"`
	PrimaryType string      `json:"primary_type"`
	Locations   string      `json:"locations"`
	States      interface{} `json:"states"` // Can be "All" string or array of state objects
}

const (
	calendarificURL = "https://calendarific.com/api/v2/holidays"
	retryAfter      = 10 * time.Minute
)

type municipalEntry struct {
	holidays  []PortugueseHoliday // every municipal holiday of the year (all cities)
	err       string
	fetchedAt time.Time
}

var (
	mu                 sync.Mutex
	municipalCache     = map[int]*municipalEntry{}
	calendarificAPIKey string
	store              *sql.DB
	httpClient         = &http.Client{Timeout: 15 * time.Second}
	// fetchMunicipal is a variable so tests can replace the network call.
	fetchMunicipal = fetchMunicipalHolidays
)

// SetDB lets the package persist municipal holidays, so they survive restarts and API outages.
func SetDB(db *sql.DB) {
	mu.Lock()
	defer mu.Unlock()
	store = db
}

// SetCalendarificAPIKey sets the API key for Calendarific (for municipal holidays).
// A new key clears failed lookups so they are retried at once.
func SetCalendarificAPIKey(apiKey string) {
	mu.Lock()
	defer mu.Unlock()
	if apiKey != calendarificAPIKey {
		for year, e := range municipalCache {
			if e.err != "" {
				delete(municipalCache, year)
			}
		}
	}
	calendarificAPIKey = apiKey
}

// NationalHolidays returns the 13 mandatory Portuguese national holidays (Código do Trabalho,
// art. 234) for any year. Carnival is optional and therefore not included.
func NationalHolidays(year int) []PortugueseHoliday {
	easter := calculateEaster(year)
	list := []PortugueseHoliday{
		{Date: formatDate(year, 1, 1), Name: "Ano Novo"},
		{Date: easter.AddDate(0, 0, -2).Format("2006-01-02"), Name: "Sexta-feira Santa"},
		{Date: easter.Format("2006-01-02"), Name: "Domingo de Páscoa"},
		{Date: formatDate(year, 4, 25), Name: "Dia da Liberdade"},
		{Date: formatDate(year, 5, 1), Name: "Dia do Trabalhador"},
		{Date: easter.AddDate(0, 0, 60).Format("2006-01-02"), Name: "Corpo de Deus"},
		{Date: formatDate(year, 6, 10), Name: "Dia de Portugal, de Camões e das Comunidades Portuguesas"},
		{Date: formatDate(year, 8, 15), Name: "Assunção de Nossa Senhora"},
		{Date: formatDate(year, 10, 5), Name: "Implantação da República"},
		{Date: formatDate(year, 11, 1), Name: "Dia de Todos os Santos"},
		{Date: formatDate(year, 12, 1), Name: "Restauração da Independência"},
		{Date: formatDate(year, 12, 8), Name: "Imaculada Conceição"},
		{Date: formatDate(year, 12, 25), Name: "Natal"},
	}
	for i := range list {
		list[i].Type = "national"
	}
	sortHolidays(list)
	return list
}

// GetPortugueseHolidays returns all Portuguese national holidays for a given year
func GetPortugueseHolidays(year int) []PortugueseHoliday {
	return NationalHolidays(year)
}

// GetPortugueseHolidaysWithCity returns national holidays plus the municipal ones of city.
// It never blocks on the network for national holidays; municipal holidays come from the
// memory cache, then the database, then Calendarific.
// When a company calendar is configured and has holidays for the year, it replaces this list
// (mode "replace") or is added to it (mode "add").
func GetPortugueseHolidaysWithCity(year int, city string) []PortugueseHoliday {
	company, replace, add := companyForYear(year)
	if replace {
		return company
	}
	list := NationalHolidays(year)
	seen := map[string]bool{}
	for _, h := range list {
		seen[h.Date] = true
	}
	if strings.TrimSpace(city) != "" {
		for _, mh := range municipalHolidays(year) {
			if containsCity(mh.Location, city) && !seen[mh.Date] {
				seen[mh.Date] = true
				list = append(list, mh)
			}
		}
	}
	if add {
		for _, ch := range company {
			if !seen[ch.Date] {
				seen[ch.Date] = true
				list = append(list, ch)
			}
		}
	}
	sortHolidays(list)
	return list
}

// GetStatus reports whether municipal holidays for the city could be loaded.
func GetStatus(year int, city string) Status {
	st := Status{Year: year, NationalLoaded: true, MunicipalLoaded: true, LastUpdated: time.Now()}

	if configured, mode, e := companyState(); configured {
		st.CompanyConfigured, st.CompanyMode = true, mode
		company, replace, add := companyForYear(year)
		st.CompanyLoaded, st.CompanyHolidays = replace || add, len(company)
		if e != nil {
			st.CompanyName = e.name
			st.CompanyError = e.err
		}
		if !st.CompanyLoaded && st.CompanyError == "" {
			st.CompanyError = fmt.Sprintf("the company calendar has no holidays for %d; using the standard holidays", year)
		}
		if st.CompanyError != "" {
			st.HasErrors = true
		}
		if replace {
			return st // national and municipal holidays are not used
		}
	}

	if strings.TrimSpace(city) == "" {
		return st
	}
	municipalHolidays(year) // make sure a lookup was attempted
	mu.Lock()
	defer mu.Unlock()
	if e := municipalCache[year]; e != nil {
		st.LastUpdated = e.fetchedAt
		if e.err != "" && len(e.holidays) == 0 {
			st.MunicipalLoaded = false
			st.MunicipalError = e.err
			st.HasErrors = true
		}
	}
	return st
}

// Refresh drops cached municipal holidays for year and fetches them again, and downloads the
// company calendar again.
func Refresh(year int) {
	mu.Lock()
	delete(municipalCache, year)
	mu.Unlock()
	municipalHolidays(year)
	RefreshCompanyCalendar()
}

func municipalHolidays(year int) []PortugueseHoliday {
	mu.Lock()
	e := municipalCache[year]
	if e != nil && (e.err == "" || time.Since(e.fetchedAt) < retryAfter) {
		list := e.holidays
		mu.Unlock()
		return list
	}
	key, db := calendarificAPIKey, store
	mu.Unlock()

	var fromDB []PortugueseHoliday
	if db != nil && e == nil {
		fromDB = loadMunicipalFromDB(db, year)
	}

	entry := &municipalEntry{fetchedAt: time.Now()}
	if len(fromDB) > 0 {
		entry.holidays = fromDB
	} else if key == "" {
		entry.err = "Calendarific API key not configured (needed for municipal holidays)"
	} else if list, err := fetchMunicipal(year, key); err != nil {
		log.Printf("municipal holidays %d: %v", year, err)
		entry.err = err.Error()
		if e != nil {
			entry.holidays = e.holidays
		}
	} else {
		entry.holidays = list
		if db != nil {
			saveMunicipalToDB(db, year, list)
		}
	}

	mu.Lock()
	municipalCache[year] = entry
	mu.Unlock()
	return entry.holidays
}

func loadMunicipalFromDB(db *sql.DB, year int) []PortugueseHoliday {
	rows, err := db.Query(`SELECT date, name, COALESCE(location, '') FROM holidays WHERE year = ? AND type = 'municipal' AND COALESCE(location, '') != ''`, year)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var list []PortugueseHoliday
	for rows.Next() {
		h := PortugueseHoliday{Type: "municipal"}
		if rows.Scan(&h.Date, &h.Name, &h.Location) == nil {
			list = append(list, h)
		}
	}
	return list
}

func saveMunicipalToDB(db *sql.DB, year int, list []PortugueseHoliday) {
	tx, err := db.Begin()
	if err != nil {
		return
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM holidays WHERE year = ? AND type = 'municipal'`, year); err != nil {
		return
	}
	for _, h := range list {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO holidays (year, date, name, type, location) VALUES (?, ?, ?, 'municipal', ?)`, year, h.Date, h.Name, h.Location); err != nil {
			return
		}
	}
	tx.Commit()
}

// fetchMunicipalHolidays fetches municipal/local holidays from Calendarific API
func fetchMunicipalHolidays(year int, apiKey string) ([]PortugueseHoliday, error) {
	q := url.Values{"api_key": {apiKey}, "country": {"PT"}, "year": {fmt.Sprint(year)}, "type": {"local"}}
	resp, err := httpClient.Get(calendarificURL + "?" + q.Encode())
	if err != nil {
		// The error text contains the URL and therefore the key; keep it out of logs and the UI.
		return nil, fmt.Errorf("could not reach Calendarific")
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Calendarific API returned status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, fmt.Errorf("failed to read Calendarific response")
	}

	var calResponse CalendarificResponse
	if err := json.Unmarshal(body, &calResponse); err != nil {
		return nil, fmt.Errorf("failed to parse Calendarific response")
	}

	var list []PortugueseHoliday
	for _, ch := range calResponse.Response.Holidays {
		isLocal := false
		for _, t := range ch.Type {
			if t == "Local holiday" || t == "Local" || t == "Common local holiday" {
				isLocal = true
				break
			}
		}
		if !isLocal {
			continue
		}
		location := ch.Locations
		if location == "" || location == "All" {
			if statesArray, ok := ch.States.([]interface{}); ok && len(statesArray) > 0 {
				if stateMap, ok := statesArray[0].(map[string]interface{}); ok {
					if name, ok := stateMap["name"].(string); ok {
						location = name
					}
				}
			}
		}
		if location == "" || location == "All" || len(ch.Date.ISO) < 10 {
			continue
		}
		list = append(list, PortugueseHoliday{
			Date:     ch.Date.ISO[:10],
			Name:     fmt.Sprintf("%s (%s)", ch.Name, location),
			Type:     "municipal",
			Location: location,
		})
	}
	return list, nil
}

// GetAvailableCities returns cities that have municipal holidays
func GetAvailableCities() []string {
	cities := []string{
		"Lisboa", "Porto", "Braga", "Coimbra", "Setúbal", "Funchal", "Aveiro", "Viseu", "Leiria",
		"Faro", "Évora", "Guimarães", "Vila Nova de Gaia", "Matosinhos", "Almada", "Oeiras",
		"Cascais", "Sintra", "Loures", "Amadora", "Gondomar", "Maia", "Santarém", "Beja",
		"Castelo Branco", "Portalegre", "Vila Real", "Bragança", "Viana do Castelo", "Guarda",
		"Ponta Delgada", "Angra do Heroísmo", "Horta",
	}
	sort.Strings(cities)
	return cities
}

// ClearCache clears the municipal and company holiday caches.
func ClearCache() {
	mu.Lock()
	municipalCache = map[int]*municipalEntry{}
	companyCache = nil
	mu.Unlock()
}

// containsCity checks if a holiday location (possibly "Porto, Braga") matches the city
func containsCity(holidayLocation, city string) bool {
	cityLower := strings.ToLower(strings.TrimSpace(city))
	for _, loc := range strings.Split(strings.ToLower(holidayLocation), ",") {
		if strings.TrimSpace(loc) == cityLower {
			return true
		}
	}
	return false
}

// calculateEaster calculates Easter Sunday for a given year using the Anonymous Gregorian algorithm
func calculateEaster(year int) time.Time {
	a := year % 19
	b := year / 100
	c := year % 100
	d := b / 4
	e := b % 4
	f := (b + 8) / 25
	g := (b - f + 1) / 3
	h := (19*a + b - d - g + 15) % 30
	i := c / 4
	k := c % 4
	l := (32 + 2*e + 2*i - h - k) % 7
	m := (a + 11*h + 22*l) / 451
	month := (h + l - 7*m + 114) / 31
	day := ((h + l - 7*m + 114) % 31) + 1

	return time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
}

func formatDate(year, month, day int) string {
	return time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
}

func sortHolidays(list []PortugueseHoliday) {
	sort.SliceStable(list, func(i, j int) bool { return list[i].Date < list[j].Date })
}

// IsHoliday checks if a given date is a holiday
func IsHoliday(date time.Time, holidays []PortugueseHoliday) (bool, string) {
	dateStr := date.Format("2006-01-02")
	for _, h := range holidays {
		if h.Date == dateStr {
			return true, h.Name
		}
	}
	return false, ""
}
