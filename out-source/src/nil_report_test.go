package main

import (
	"encoding/json"
	"testing"
)

func TestNilExemptInReports(t *testing.T) {
	var p map[string]any
	json.Unmarshal([]byte(`{"b2cs":[{"rt":5,"pos":"33","sply_ty":"INTRA","txval":1000,"camt":25,"samt":25}],
	 "nil":{"inv":[{"sply_ty":"INTRAB2B","expt_amt":700,"nil_amt":200,"ngsup_amt":0},{"sply_ty":"INTRAB2C","expt_amt":100}]}}`), &p)
	ex := 0.0
	for _, d := range g1PortalDocs(p) {
		if d.Sec == "NIL / EXEMPT" {
			ex += d.sum().Txval
		}
	}
	if ex != 1000 {
		t.Fatalf("GSTR-1 table 8 = %v, want 1000", ex)
	}
	var g3 map[string]any
	json.Unmarshal([]byte(`{"sup_details":{"osup_det":{"txval":1000},"osup_nil_exmp":{"txval":900},"osup_nongst":{"txval":100}}}`), &g3)
	if v := g3Exempt(g3); v != 1000 {
		t.Fatalf("3B exempt = %v", v)
	}
	if v := g3Out(g3).Txval; v != 1000 {
		t.Fatalf("3B taxable = %v", v)
	}
}
