package handlers

import "testing"

func TestFindActions(t *testing.T) {
	msg := "Sure! I'll add those.\n```json\n{\"action\": \"add_vacation\", \"dates\": [\"2027-05-28\"]}\n```\nAnd {\"action\":\"optimize\"} then {not json} {\"note\": \"x}\"}"
	got := findActions(msg)
	if len(got) != 2 || got[0]["action"] != "add_vacation" || got[1]["action"] != "optimize" {
		t.Fatalf("unexpected %v", got)
	}
}
