package holidays

import (
	"errors"
	"testing"
)

func dates(list []PortugueseHoliday) map[string]string {
	m := map[string]string{}
	for _, h := range list {
		m[h.Date] = h.Name
	}
	return m
}

func TestNationalHolidays2026(t *testing.T) {
	got := dates(NationalHolidays(2026))
	for _, d := range []string{"2026-01-01", "2026-04-03", "2026-04-05", "2026-04-25", "2026-05-01",
		"2026-06-04", "2026-06-10", "2026-08-15", "2026-10-05", "2026-11-01", "2026-12-01", "2026-12-08", "2026-12-25"} {
		if _, ok := got[d]; !ok {
			t.Errorf("missing %s", d)
		}
	}
	if len(got) != 13 {
		t.Errorf("want 13 holidays, got %d", len(got))
	}
}

func TestNationalHolidays2027(t *testing.T) {
	got := dates(NationalHolidays(2027))
	want := map[string]string{
		"2027-03-26": "Sexta-feira Santa",
		"2027-03-28": "Domingo de Páscoa",
		"2027-05-27": "Corpo de Deus",
		"2027-04-25": "Dia da Liberdade",
		"2027-12-25": "Natal",
	}
	for d, name := range want {
		if got[d] != name {
			t.Errorf("%s: want %q, got %q", d, name, got[d])
		}
	}
	if len(got) != 13 {
		t.Errorf("want 13 holidays, got %d", len(got))
	}
}

func TestMunicipalHolidaysForCity(t *testing.T) {
	ClearCache()
	SetDB(nil)
	SetCalendarificAPIKey("test")
	calls := 0
	fetchMunicipal = func(year int, key string) ([]PortugueseHoliday, error) {
		calls++
		return []PortugueseHoliday{
			{Date: "2027-06-24", Name: "São João (Porto)", Type: "municipal", Location: "Porto, Braga"},
			{Date: "2027-06-13", Name: "Santo António (Lisboa)", Type: "municipal", Location: "Lisboa"},
		}, nil
	}
	defer func() { fetchMunicipal = fetchMunicipalHolidays; ClearCache() }()

	got := dates(GetPortugueseHolidaysWithCity(2027, "porto"))
	if _, ok := got["2027-06-24"]; !ok {
		t.Error("São João missing for Porto")
	}
	if _, ok := got["2027-06-13"]; ok {
		t.Error("Lisbon holiday must not apply to Porto")
	}
	GetPortugueseHolidaysWithCity(2027, "Lisboa")
	if calls != 1 {
		t.Errorf("expected one API call (cached), got %d", calls)
	}
}

func TestMunicipalFailureIsReported(t *testing.T) {
	ClearCache()
	SetDB(nil)
	SetCalendarificAPIKey("test2")
	fetchMunicipal = func(int, string) ([]PortugueseHoliday, error) { return nil, errors.New("boom") }
	defer func() { fetchMunicipal = fetchMunicipalHolidays; ClearCache() }()

	if n := len(GetPortugueseHolidaysWithCity(2027, "Porto")); n != 13 {
		t.Errorf("national holidays must still be returned, got %d", n)
	}
	st := GetStatus(2027, "Porto")
	if !st.HasErrors || st.MunicipalError == "" {
		t.Errorf("expected municipal error in status: %+v", st)
	}
	if GetStatus(2027, "").HasErrors {
		t.Error("no city means no municipal error")
	}
}
