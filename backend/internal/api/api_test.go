package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/bruno.lopes/calendar/backend/internal/database"
	"github.com/bruno.lopes/calendar/backend/internal/holidays"
)

func newTestServer(t *testing.T, token string) http.Handler {
	t.Helper()
	gin.SetMode(gin.TestMode)
	t.Setenv("AUTH_TOKEN", token)
	db, err := database.Initialize(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	holidays.SetDB(db)
	holidays.ClearCache()
	return NewServer(db).Handler()
}

func do(t *testing.T, h http.Handler, method, path string, body interface{}, token string) (int, map[string]interface{}, []byte) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var m map[string]interface{}
	json.Unmarshal(rec.Body.Bytes(), &m)
	return rec.Code, m, rec.Body.Bytes()
}

func TestSecretsAreNeverReturned(t *testing.T) {
	h := newTestServer(t, "")
	code, _, _ := do(t, h, "PUT", "/api/settings", map[string]string{
		"openai_api_key": "sk-secret", "ai_provider": "openai_compatible", "ai_base_url": "http://192.168.1.160:30560/v1/", "ai_model": "claude-sonnet",
	}, "")
	if code != 200 {
		t.Fatalf("save failed: %d", code)
	}
	_, s, raw := do(t, h, "GET", "/api/settings", nil, "")
	if bytes.Contains(raw, []byte("sk-secret")) {
		t.Fatal("API key leaked in GET /api/settings")
	}
	if s["openai_api_key_set"] != "true" || s["ai_base_url"] != "http://192.168.1.160:30560/v1" {
		t.Errorf("unexpected settings %v", s)
	}
	// Saving the page again with an empty key keeps it.
	do(t, h, "PUT", "/api/settings", map[string]string{"openai_api_key": "", "ai_model": "claude-haiku"}, "")
	_, s, _ = do(t, h, "GET", "/api/settings", nil, "")
	if s["openai_api_key_set"] != "true" {
		t.Error("empty value must keep the stored key")
	}
	if _, _, raw := do(t, h, "GET", "/api/settings/openai_api_key", nil, ""); bytes.Contains(raw, []byte("sk-secret")) {
		t.Fatal("API key leaked in GET /api/settings/:key")
	}
}

func TestUnknownAndInvalidSettingsRejected(t *testing.T) {
	h := newTestServer(t, "")
	if code, _, _ := do(t, h, "PUT", "/api/settings", map[string]string{"evil": "x"}, ""); code != 400 {
		t.Errorf("unknown key accepted: %d", code)
	}
	if code, _, _ := do(t, h, "PUT", "/api/settings", map[string]string{"ai_base_url": "file:///etc/passwd"}, ""); code != 400 {
		t.Errorf("bad URL accepted: %d", code)
	}
	if code, _, _ := do(t, h, "PUT", "/api/settings", map[string]string{"ai_provider": "nope"}, ""); code != 400 {
		t.Errorf("bad provider accepted: %d", code)
	}
}

func TestAuthToken(t *testing.T) {
	h := newTestServer(t, "s3cret")
	if code, _, _ := do(t, h, "GET", "/api/health", nil, ""); code != 200 {
		t.Errorf("health must be public, got %d", code)
	}
	if code, _, _ := do(t, h, "GET", "/api/settings", nil, ""); code != 401 {
		t.Errorf("want 401 without token, got %d", code)
	}
	if code, _, _ := do(t, h, "GET", "/api/settings", nil, "wrong"); code != 401 {
		t.Errorf("want 401 with a wrong token, got %d", code)
	}
	if code, _, _ := do(t, h, "GET", "/api/settings", nil, "s3cret"); code != 200 {
		t.Errorf("want 200 with token, got %d", code)
	}
}

func TestCalendar2027AndOptimize(t *testing.T) {
	h := newTestServer(t, "")
	code, cal, _ := do(t, h, "GET", "/api/calendar/2027", nil, "")
	if code != 200 {
		t.Fatalf("calendar 2027: %d", code)
	}
	hols := cal["holidays"].([]interface{})
	if len(hols) != 13 {
		t.Errorf("want 13 holidays in 2027, got %d", len(hols))
	}
	if len(cal["days"].([]interface{})) != 365 {
		t.Error("2027 has 365 days")
	}

	// A holiday and a weekend cannot be vacation days.
	if code, _, _ := do(t, h, "POST", "/api/vacations/2027", map[string]string{"date": "2027-03-26"}, ""); code != 400 {
		t.Errorf("Good Friday accepted as vacation: %d", code)
	}
	if code, _, _ := do(t, h, "POST", "/api/vacations/2027", map[string]string{"date": "2027-03-27"}, ""); code != 400 {
		t.Errorf("Saturday accepted as vacation: %d", code)
	}
	if code, _, _ := do(t, h, "POST", "/api/vacations/2027", map[string]string{"date": "2026-03-25"}, ""); code != 400 {
		t.Errorf("date of another year accepted: %d", code)
	}
	if code, _, _ := do(t, h, "POST", "/api/vacations/2027", map[string]string{"date": "2027-05-28"}, ""); code != 200 {
		t.Errorf("valid day rejected: %d", code)
	}

	do(t, h, "PUT", "/api/config/2027", map[string]interface{}{"vacation_days": 22, "reserved_days": 2, "optimization_strategy": "balanced"}, "")
	if code, _, _ := do(t, h, "POST", "/api/calendar/2027/optimize", nil, ""); code != 200 {
		t.Fatalf("optimize: %d", code)
	}
	_, cal, _ = do(t, h, "GET", "/api/calendar/2027", nil, "")
	sum := cal["summary"].(map[string]interface{})
	if sum["used_vacation_days"].(float64) != 20 || sum["remaining_vacation_days"].(float64) != 0 {
		t.Errorf("22 days - 2 reserved should all be planned: %v", sum)
	}
	// 28 May (Fri) bridges Corpus Christi Thu 27 May: Thu..Sun is 4 days.
	if sum["longest_vacation_block"].(float64) < 4 || sum["total_days_off"].(float64) < 40 {
		t.Errorf("unexpected summary %v", sum)
	}
}

func TestConfigValidation(t *testing.T) {
	h := newTestServer(t, "")
	for _, body := range []map[string]interface{}{
		{"vacation_days": -1},
		{"vacation_days": 5, "reserved_days": 6},
		{"optimization_strategy": "yolo"},
		{"work_week": []string{"funday"}},
	} {
		if code, _, _ := do(t, h, "PUT", "/api/config/2027", body, ""); code != 400 {
			t.Errorf("%v accepted: %d", body, code)
		}
	}
	if code, _, _ := do(t, h, "GET", "/api/calendar/99999", nil, ""); code != 400 {
		t.Errorf("absurd year accepted: %d", code)
	}
}

func TestSuggestionsAreCached(t *testing.T) {
	var calls int
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		json.NewEncoder(w).Encode(map[string]interface{}{
			"id": "x", "object": "chat.completion",
			"choices": []map[string]interface{}{{"index": 0, "message": map[string]string{"role": "assistant", "content": "Move 2027-02-03 to 2027-05-28."}}},
		})
	}))
	defer fake.Close()

	h := newTestServer(t, "")
	path := "/api/calendar/2027/suggestions?language=en"

	// No AI configured: the cached-only request is fine, it just has nothing.
	if code, m, _ := do(t, h, "GET", path+"&cached=1", nil, ""); code != 200 || m["suggestion"] != nil {
		t.Fatalf("cached-only without AI: %d %v", code, m)
	}
	do(t, h, "PUT", "/api/settings", map[string]string{"ai_provider": "openai_compatible", "ai_base_url": fake.URL + "/v1", "ai_model": "m"}, "")
	do(t, h, "POST", "/api/vacations/2027", map[string]string{"date": "2027-02-03"}, "")

	if _, m, _ := do(t, h, "GET", path+"&cached=1", nil, ""); m["suggestion"] != nil || calls != 0 {
		t.Fatalf("cached-only must not call the AI: %v, %d calls", m, calls)
	}
	if code, m, _ := do(t, h, "GET", path, nil, ""); code != 200 || m["suggestion"] == nil || calls != 1 {
		t.Fatalf("first request: %d %v, %d calls", code, m, calls)
	}
	do(t, h, "GET", path, nil, "")
	if _, m, _ := do(t, h, "GET", path+"&cached=1", nil, ""); m["suggestion"] == nil || m["cached"] != true {
		t.Errorf("want cached answer, got %v", m)
	}
	if calls != 1 {
		t.Errorf("same calendar asked the AI %d times", calls)
	}
	// Changing the vacation days changes the question.
	do(t, h, "POST", "/api/vacations/2027", map[string]string{"date": "2027-02-04"}, "")
	if _, m, _ := do(t, h, "GET", path+"&cached=1", nil, ""); m["suggestion"] != nil {
		t.Errorf("stale answer returned after a change: %v", m)
	}
}
