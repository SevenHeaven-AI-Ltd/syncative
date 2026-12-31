package extras

import (
	"encoding/json"
	"testing"
)

// Proton's schema gives "More" of this endpoint as a boolean; older endpoints send 1 and 0.
func TestFlagReadsBothForms(t *testing.T) {
	for text, want := range map[string]bool{"true": true, "false": false, "1": true, "0": false, "null": false} {
		var res struct{ More flag }
		if err := json.Unmarshal([]byte(`{"More":`+text+`}`), &res); err != nil || bool(res.More) != want {
			t.Errorf("%s: %v, %v", text, res.More, err)
		}
	}
	var res struct{ More flag }
	if err := json.Unmarshal([]byte(`{"More":"yes"}`), &res); err == nil {
		t.Error("a text was taken for a boolean")
	}
}
