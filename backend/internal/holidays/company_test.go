package holidays

import (
	"errors"
	"strings"
	"testing"
)

const sampleICS = "BEGIN:VCALENDAR\r\n" +
	"VERSION:2.0\r\n" +
	"X-WR-CALNAME:ACME Holidays\r\n" +
	// plain all-day holiday, with a folded, escaped summary
	"BEGIN:VEVENT\r\nDTSTART;VALUE=DATE:20270101\r\nDTEND;VALUE=DATE:20270102\r\nSUMMARY:New Year\\, compa\r\n ny closed\r\nDESCRIPTION:Public holiday\r\nEND:VEVENT\r\n" +
	// Google observance: not a day off
	"BEGIN:VEVENT\r\nDTSTART;VALUE=DATE:20270214\r\nDTEND;VALUE=DATE:20270215\r\nSUMMARY:Valentine's Day\r\nDESCRIPTION:Observance\\nTo hide observances\\, go to Google Calendar Setting\r\nEND:VEVENT\r\n" +
	// timed event: a meeting, not a holiday
	"BEGIN:VEVENT\r\nDTSTART:20270301T090000Z\r\nDTEND:20270301T100000Z\r\nSUMMARY:All hands\r\nEND:VEVENT\r\n" +
	// cancelled
	"BEGIN:VEVENT\r\nDTSTART;VALUE=DATE:20270402\r\nSUMMARY:Cancelled day\r\nSTATUS:CANCELLED\r\nEND:VEVENT\r\n" +
	// multi-day company shutdown: 24 to 26 December (DTEND exclusive)
	"BEGIN:VEVENT\r\nDTSTART;VALUE=DATE:20271224\r\nDTEND;VALUE=DATE:20271227\r\nSUMMARY:Christmas shutdown\r\n" +
	"BEGIN:VALARM\r\nACTION:DISPLAY\r\nDESCRIPTION:Reminder\r\nEND:VALARM\r\nEND:VEVENT\r\n" +
	// yearly recurrence with an exception
	"BEGIN:VEVENT\r\nDTSTART;VALUE=DATE:20260624\r\nDTEND;VALUE=DATE:20260625\r\nRRULE:FREQ=YEARLY;COUNT=4\r\nEXDATE;VALUE=DATE:20280624\r\nSUMMARY:Company day\r\nEND:VEVENT\r\n" +
	"END:VCALENDAR\r\n"

func TestParseCompanyICS(t *testing.T) {
	name, list := parseCompanyICS(sampleICS)
	if name != "ACME Holidays" {
		t.Errorf("calendar name %q", name)
	}
	got := dates(list)
	want := map[string]string{
		"2027-01-01": "New Year, company closed",
		"2027-12-24": "Christmas shutdown",
		"2027-12-25": "Christmas shutdown",
		"2027-12-26": "Christmas shutdown",
		"2026-06-24": "Company day",
		"2027-06-24": "Company day",
		"2029-06-24": "Company day",
	}
	for d, n := range want {
		if got[d] != n {
			t.Errorf("%s: want %q, got %q", d, n, got[d])
		}
	}
	for _, d := range []string{"2027-02-14", "2027-03-01", "2027-04-02", "2027-12-27", "2028-06-24", "2030-06-24"} {
		if _, ok := got[d]; ok {
			t.Errorf("%s must not be a holiday", d)
		}
	}
	if len(got) != len(want) {
		t.Errorf("want %d holidays, got %d: %v", len(want), len(got), got)
	}
	for _, h := range list {
		if h.Type != "company" {
			t.Errorf("type %q", h.Type)
		}
	}
}

func TestCompanyCalendarURLs(t *testing.T) {
	gical := "https://calendar.google.com/calendar/ical/en.portuguese%23holiday%40group.v.calendar.google.com/public/basic.ics"
	cases := map[string]string{
		"https://calendar.google.com/calendar/embed?src=en.portuguese%23holiday%40group.v.calendar.google.com&ctz=Europe%2FLisbon": gical,
		"en.portuguese#holiday@group.v.calendar.google.com": gical,
		"https://calendar.google.com/calendar/u/0?cid=ZW4ucG9ydHVndWVzZSNob2xpZGF5QGdyb3VwLnYuY2FsZW5kYXIuZ29vZ2xlLmNvbQ": gical,
		"webcal://example.com/hol.ics":   "https://example.com/hol.ics",
		"https://example.com/a.ics?x=1": "https://example.com/a.ics?x=1",
		gical:                           gical,
	}
	for in, want := range cases {
		got, err := CompanyCalendarURLs(in)
		if err != nil || len(got) != 1 || got[0] != want {
			t.Errorf("%s: got %v %v, want %s", in, got, err, want)
		}
	}
	got, _ := CompanyCalendarURLs("https://calendar.google.com/calendar/embed?src=a%40x.com&src=b%40y.com")
	if len(got) != 2 {
		t.Errorf("two src: %v", got)
	}
	for _, bad := range []string{"not a calendar", "ftp://x/y.ics", "file:///etc/passwd", "https://calendar.google.com/calendar/embed"} {
		if _, err := CompanyCalendarURLs(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func useCompanyICS(t *testing.T, body string, err error, mode string) *int {
	t.Helper()
	ClearCache()
	SetDB(nil)
	calls := 0
	fetchCompany = func(string) (string, error) { calls++; return body, err }
	SetCompanyCalendar("https://example.com/cal.ics", mode)
	t.Cleanup(func() { fetchCompany = fetchCompanyCalendar; SetCompanyCalendar("", ""); ClearCache() })
	return &calls
}

func TestCompanyCalendarReplaces(t *testing.T) {
	calls := useCompanyICS(t, sampleICS, nil, CompanyModeReplace)
	got := dates(GetPortugueseHolidaysWithCity(2027, ""))
	if _, ok := got["2027-12-25"]; !ok || len(got) != 5 {
		t.Errorf("want the 5 company days of 2027 only, got %v", got)
	}
	if _, ok := got["2027-04-25"]; ok {
		t.Error("national holiday kept in replace mode")
	}
	st := GetStatus(2027, "Porto")
	if !st.CompanyLoaded || st.CompanyHolidays != 5 || st.HasErrors || st.CompanyName != "ACME Holidays" {
		t.Errorf("status %+v", st)
	}
	// A year the calendar does not cover keeps the standard holidays, with a warning.
	if n := len(GetPortugueseHolidaysWithCity(2031, "")); n != 13 {
		t.Errorf("uncovered year: want 13 national holidays, got %d", n)
	}
	if st := GetStatus(2031, ""); st.CompanyLoaded || !st.HasErrors {
		t.Errorf("uncovered year status %+v", st)
	}
	if *calls != 1 {
		t.Errorf("calendar downloaded %d times, want once", *calls)
	}
}

func TestCompanyCalendarAdds(t *testing.T) {
	useCompanyICS(t, sampleICS, nil, CompanyModeAdd)
	got := dates(GetPortugueseHolidaysWithCity(2027, ""))
	// 13 national + 24 Dec, 26 Dec and 24 Jun (1 Jan and 25 Dec are already national)
	if len(got) != 16 {
		t.Errorf("want 16 holidays, got %d: %v", len(got), got)
	}
	if got["2027-01-01"] != "Ano Novo" {
		t.Errorf("national name must win on shared days, got %q", got["2027-01-01"])
	}
}

func TestCompanyCalendarFailureFallsBack(t *testing.T) {
	useCompanyICS(t, "", errors.New("the company calendar is not public (status 404)"), CompanyModeReplace)
	if n := len(GetPortugueseHolidaysWithCity(2027, "")); n != 13 {
		t.Errorf("want the national holidays when the calendar fails, got %d", n)
	}
	st := GetStatus(2027, "")
	if !st.HasErrors || !strings.Contains(st.CompanyError, "not public") {
		t.Errorf("status %+v", st)
	}
}

func TestCompanyCalendarChangeClearsCache(t *testing.T) {
	calls := useCompanyICS(t, sampleICS, nil, CompanyModeReplace)
	GetPortugueseHolidaysWithCity(2027, "")
	SetCompanyCalendar("https://example.com/cal.ics", CompanyModeAdd) // same URL: cached
	GetPortugueseHolidaysWithCity(2027, "")
	SetCompanyCalendar("https://example.com/other.ics", CompanyModeAdd)
	GetPortugueseHolidaysWithCity(2027, "")
	if *calls != 2 {
		t.Errorf("want 2 downloads, got %d", *calls)
	}
	SetCompanyCalendar("", "")
	if n := len(GetPortugueseHolidaysWithCity(2027, "")); n != 13 {
		t.Errorf("disabled: want 13, got %d", n)
	}
}
