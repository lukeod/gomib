//go:build cgo

package main

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/gosnmp/gomib/internal/model"
	"github.com/gosnmp/gomib/internal/testutil"
)

func TestCompareFieldsAtAliasedOID(t *testing.T) {
	node := model.GetOrCreateChild(model.NewMib().Root(), 1)
	model.SetNodeModule(node, model.NewModule("ALIAS-MIB"))
	obj := model.NewObject("value")
	model.SetObjectModule(obj, model.NewModule("OBJECT-MIB"))
	model.SetObjectUnits(obj, "seconds")
	model.SetNodeObject(node, obj)
	notif := model.NewNotification("event")
	model.SetNotificationModule(notif, model.NewModule("EVENT-MIB"))
	model.SetNotificationStatus(notif, model.StatusCurrent)
	model.AddNotificationObject(notif, obj)
	model.SetNodeNotification(node, notif)

	gomib := map[string]*NormalizedNode{"1": normalizeGomibNode(node)}
	for _, tc := range []struct {
		module                  string
		units, status, varbinds CountPair
	}{
		{"OBJECT-MIB", CountPair{Mismatch: 1}, CountPair{ModuleOverlap: 1}, CountPair{ModuleOverlap: 1}},
		{"EVENT-MIB", CountPair{ModuleOverlap: 1}, CountPair{Mismatch: 1}, CountPair{Mismatch: 1}},
	} {
		t.Run(tc.module, func(t *testing.T) {
			ref := map[string]*NormalizedNode{"1": {Module: tc.module, Units: "minutes", Status: "obsolete", Varbinds: []string{"other"}}}
			r := compareNodes(ref, gomib)
			if r.Summary.Units != tc.units || r.Summary.Status != tc.status || r.Summary.Varbinds != tc.varbinds {
				t.Errorf("units = %+v, status = %+v, varbinds = %+v", r.Summary.Units, r.Summary.Status, r.Summary.Varbinds)
			}
		})
	}
}

func TestCompareModuleOverlap(t *testing.T) {
	netsnmp := map[string]*NormalizedNode{
		"1": {Module: "OLD-MIB", Name: "shared", Status: "mandatory", Units: "seconds", Varbinds: []string{"x"}},
		"2": {Module: "SAME-MIB", Name: "same", Units: "seconds"},
		"3": {Module: "KNOWN-MIB", Name: "unknownOwner", Units: "seconds"},
	}
	gomib := map[string]*NormalizedNode{
		"1": {Module: "NEW-MIB", Name: "alias", Status: "current", Varbinds: []string{"y"}},
		"2": {Module: "SAME-MIB", Name: "same", Units: "minutes"},
		"3": {Name: "unknownOwner"},
	}
	r := compareNodes(netsnmp, gomib)
	if got, want := r.Summary.Units, (CountPair{ModuleOverlap: 1, Mismatch: 1, Missing: 1}); got != want {
		t.Errorf("units counts = %+v, want %+v", got, want)
	}
	for _, counts := range []CountPair{r.Summary.Status, r.Summary.Varbinds} {
		if counts != (CountPair{ModuleOverlap: 1}) {
			t.Errorf("shared OID counts = %+v, want one module overlap", counts)
		}
	}
	for _, m := range r.Mismatches {
		if m.ModuleOverlap != (m.OID == "1") {
			t.Errorf("unexpected overlap classification for %+v", m)
		}
	}
	var report strings.Builder
	printComparisonResult(&report, r, 0, false, true)
	if strings.Count(report.String(), "gomib=NEW-MIB::alias net-snmp=OLD-MIB::shared") != 1 || !strings.Contains(report.String(), `status: gomib="current" net-snmp="mandatory"`) ||
		!strings.Contains(report.String(), "::same)") || !strings.Contains(report.String(), "::unknownOwner)") {
		t.Errorf("unexpected investigation report:\n%s", report.String())
	}
	filtered := investigateJSON(t, netsnmp, gomib, "")
	var overlaps int
	for _, m := range filtered.Mismatches {
		if m.ModuleOverlap && m.OID == "1" && m.GomibName == "alias" && m.Name == "shared" {
			overlaps++
		}
	}
	if overlaps != 3 {
		t.Fatalf("investigate JSON overlaps: %+v", filtered.Mismatches)
	}
}

func TestCompareTypeClassification(t *testing.T) {
	for _, tc := range []struct {
		gomib, netsnmp             string
		match, benign, investigate int
	}{
		{"Integer32", "OCTET STRING", 0, 0, 1},
		{"OCTET STRING", "INTEGER", 0, 0, 1},
		{"IpAddress", "Counter32", 0, 0, 1},
		{"", "IpAddress", 0, 0, 1},
		{"IpAddress", "NetworkAddress", 0, 1, 0},
		{"NetworkAddress", "IpAddress", 0, 1, 0},
		{"Integer32", "INTEGER", 1, 0, 0},
	} {
		t.Run(tc.gomib+"/"+tc.netsnmp, func(t *testing.T) {
			r := compareNodes(map[string]*NormalizedNode{"1": {Type: tc.netsnmp}}, map[string]*NormalizedNode{"1": {Type: tc.gomib}})
			_, benign, investigate := countMismatchCategories(mismatchCategoriesByField(mismatchesByField(r.Mismatches)))
			if r.Summary.Type.Match != tc.match || benign != tc.benign || investigate != tc.investigate {
				t.Errorf("got %d matches, %d benign, %d to investigate", r.Summary.Type.Match, benign, investigate)
			}
		})
	}
}

func TestCompareScopedOIDs(t *testing.T) {
	ns := map[string]*NormalizedNode{
		"1": {Module: "BASE", Units: "minutes"},
		"2": {Module: "SELECTED", Units: "seconds"},
		"3": {Module: "IMPORTED"},
		"4": {Module: "SELECTED"},
	}
	gs := map[string]*NormalizedNode{
		"1": {Module: "SELECTED", Units: "seconds"},
		"2": {Module: "BASE", Units: "minutes"},
		"3": {Module: "IMPORTED"},
		"5": {Module: "ALIAS", objectModule: "SELECTED"},
	}
	ns, gs = comparisonNodes(ns, gs, []string{"SELECTED"})
	r := compareNodes(ns, gs)
	if r.TotalGomib != 3 || r.TotalNetSnmp != 3 || r.MatchedNodes != 2 || r.Summary.Units.ModuleOverlap != 2 {
		t.Fatalf("unexpected scoped comparison: %+v", r)
	}
	if !slices.Equal(r.MissingInGomib, []string{"4"}) || !slices.Equal(r.MissingInNetSnmp, []string{"5"}) {
		t.Errorf("missing in gomib = %v, missing in net-snmp = %v", r.MissingInGomib, r.MissingInNetSnmp)
	}
}

func TestCompareModuleNodeKinds(t *testing.T) {
	const oid = "1.3.6.1.6.3.1.1.5.1"
	paths := []string{testutil.PrimaryCorpusDir(t)}
	modules := []string{"SNMPv2-MIB"}
	ns, parseErrors, err := loadNetSnmpNodes(paths, modules)
	if err != nil || parseErrors != 0 {
		t.Fatalf("net-snmp load: %d parse errors, %v", parseErrors, err)
	}
	gs, err := loadGomibNodes(paths, modules)
	if err != nil {
		t.Fatal(err)
	}
	for _, tree := range []map[string]*NormalizedNode{ns, gs} {
		n := tree[oid]
		if n == nil || n.Name != "coldStart" || n.Type != "NOTIFICATION-TYPE" {
			t.Fatalf("coldStart = %+v", n)
		}
	}
	ns = map[string]*NormalizedNode{oid: ns[oid]}
	gs = map[string]*NormalizedNode{oid: gs[oid]}
	if r := compareNodes(ns, gs); r.Summary.Type.Match != 1 {
		t.Fatal(r.Summary.Type)
	}
	gs[oid].Type = "TRAP-TYPE"
	r := investigateJSON(t, ns, gs, "type")
	if len(r.Mismatches) != 1 {
		t.Fatal(r.Mismatches)
	}
	m := r.Mismatches[0]
	if m.OID != oid || m.Gomib != "TRAP-TYPE" || m.NetSnmp != "NOTIFICATION-TYPE" || m.GomibModule != "SNMPv2-MIB" || m.NetSnmpModule != "SNMPv2-MIB" {
		t.Fatal(m)
	}
}

func investigateJSON(t *testing.T, ns, gs map[string]*NormalizedNode, field string) ComparisonResult {
	t.Helper()
	var b bytes.Buffer
	c := cli{jsonOutput: true}
	if c.writeComparison(&b, compareNodes(ns, gs), field, 0, false, true) != 0 {
		t.Fatal("report failed")
	}
	var r ComparisonResult
	if err := json.Unmarshal(b.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestCompareOneSidedFields(t *testing.T) {
	value := map[string]*NormalizedNode{"1": {Indexes: []IndexInfo{{Name: "key", Implied: true}}, Augments: "base", Ranges: []RangeInfo{{1, 2}}, Varbinds: []string{"v"}}}
	empty := map[string]*NormalizedNode{"1": {}}
	for _, reverse := range []bool{false, true} {
		ns, gs := empty, value
		if reverse {
			ns, gs = gs, ns
		}
		r := investigateJSON(t, ns, gs, "")
		want := map[string]string{"index": "{ IMPLIED key }", "augments": "base", "ranges": "(1..2)", "varbinds": "{ v }"}
		if len(r.Mismatches) != len(want) {
			t.Fatal(r.Mismatches)
		}
		for _, m := range r.Mismatches {
			populated, absent := m.Gomib, m.NetSnmp
			if reverse {
				populated, absent = absent, populated
			}
			if populated != want[m.Field] || absent != "" || m.OID != "1" {
				t.Fatal(m)
			}
		}
		tables := compareTables(ns, gs, true)
		if tables.TotalTables != 1 || len(tables.IndexMismatches) != 1 || len(tables.AugmentMisses) != 1 {
			t.Fatal(tables)
		}
	}
	r := investigateJSON(t, empty, map[string]*NormalizedNode{"1": {rangesUnavailable: true}}, "ranges")
	if len(r.Unavailable) != 1 || r.Unavailable[0].Side != "gomib" || r.Summary.Ranges != (CountPair{}) {
		t.Fatal(r)
	}
}

func TestInvestigateAccessAndStringDefaults(t *testing.T) {
	ns := map[string]*NormalizedNode{"1": {Access: "read-create", DefaultValue: `"ab"`}}
	gs := map[string]*NormalizedNode{"1": {Access: "read-write", DefaultValue: `"a b"`}}
	for _, smiv1 := range []bool{false, true} {
		gs["1"].smiv1Access = smiv1
		access := investigateJSON(t, ns, gs, "access")
		if (len(access.Mismatches) == 0) != smiv1 {
			t.Fatal(access)
		}
		defaults := investigateJSON(t, ns, gs, "defval")
		if len(defaults.Mismatches) != 1 || defaults.Mismatches[0].Gomib != `"a b"` || defaults.Mismatches[0].NetSnmp != `"ab"` {
			t.Fatal(defaults)
		}
	}
}
