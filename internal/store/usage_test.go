package store

import (
	"math"
	"path/filepath"
	"testing"
)

// Usage recorded before costs were is priced once, at the model's prices, when the store
// next opens; later rows keep the cost they were recorded with.
func TestOldUsageIsPricedOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO models(id,provider_id,name,caps) VALUES('pv/m','pv','m','{"price_in":3,"price_out":15}')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO usage(project_id,thread_id,model_id,input,output,cached,ts) VALUES('p','t','pv/m',1000000,100000,0,1)`); err != nil {
		t.Fatal(err)
	}
	s.db.Exec(`DELETE FROM settings WHERE key='usage_backfilled'`) // as before this version
	s.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var cost float64
	if err := s.db.QueryRow(`SELECT cost FROM usage`).Scan(&cost); err != nil {
		t.Fatal(err)
	}
	if math.Abs(cost-4.5) > 1e-9 { // 1M in at $3 + 0.1M out at $15
		t.Fatalf("cost = %v, want 4.5", cost)
	}
}
