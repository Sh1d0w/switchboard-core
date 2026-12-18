package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// PATCH /models/{id} sets a display name the model list shows as caps.label (the user's own in
// caps.label_user), refuses a bad one with nothing saved, and "" clears it.
func TestPatchModelLabel(t *testing.T) {
	_, st, h := newStreamTestAPI(t)
	pv, err := st.CreateProvider("local", "openai-compatible", "http://127.0.0.1:1/v1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SyncModels(pv.ID, []string{"qwen"}, map[string]store.Caps{"qwen": {Label: "Qwen 4"}}); err != nil {
		t.Fatal(err)
	}
	id := pv.ID + "/qwen"
	caps := func() map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/models", nil))
		var ms []struct {
			Caps map[string]any `json:"caps"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &ms); err != nil || len(ms) != 1 {
			t.Fatalf("GET /models: %s", rec.Body.String())
		}
		return ms[0].Caps
	}
	if code, r := do(t, h, "PATCH", "/api/v1/models/"+id, "", `{"label":"Box Qwen","price_in":2}`); code != 200 || r["ok"] != true {
		t.Fatalf("PATCH: %d %v", code, r)
	}
	if c := caps(); c["label"] != "Box Qwen" || c["label_user"] != "Box Qwen" || c["price_in"] != 2.0 {
		t.Errorf("caps %v", c)
	}
	code, r := do(t, h, "PATCH", "/api/v1/models/"+id, "", `{"label":"two\nlines","price_in":5}`)
	if code != 400 || !strings.Contains(r["error"].(string), "one line") {
		t.Errorf("a bad label: %d %v", code, r)
	}
	if c := caps(); c["label"] != "Box Qwen" || c["price_in"] != 2.0 {
		t.Errorf("a refused patch saved: %v", c)
	}
	if code, _ := do(t, h, "PATCH", "/api/v1/models/"+id, "", `{"label":""}`); code != 200 {
		t.Fatalf("clearing: %d", code)
	}
	if c := caps(); c["label"] != "Qwen 4" || c["label_user"] != nil {
		t.Errorf("cleared: %v", c)
	}
	if code, _ := do(t, h, "PATCH", "/api/v1/models/"+pv.ID+"/gone", "", `{"label":"x"}`); code != 404 {
		t.Errorf("an unknown model: %d", code)
	}
}
