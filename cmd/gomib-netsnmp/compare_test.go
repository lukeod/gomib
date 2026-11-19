//go:build cgo

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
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
		"1": {Module: "NEW-MIB", Name: "shared", Status: "current", Varbinds: []string{"y"}},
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
	if strings.Contains(report.String(), "::shared)") ||
		!strings.Contains(report.String(), "::same)") || !strings.Contains(report.String(), "::unknownOwner)") {
		t.Errorf("unexpected investigation report:\n%s", report.String())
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
	c := cli{paths: []string{testutil.PrimaryCorpusDir(t)}, jsonOutput: true, outputFile: filepath.Join(t.TempDir(), "compare.json")}
	if code := c.cmdCompare([]string{"-field", "type", "-investigate", "SNMPv2-MIB"}); code != 0 {
		t.Fatalf("compare exited %d", code)
	}
	data, err := os.ReadFile(c.outputFile)
	if err != nil {
		t.Fatal(err)
	}
	var r ComparisonResult
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatal(err)
	}
	// SNMPv2-MIB includes object syntax, notifications, groups, compliance and module identity.
	if r.Summary.Type.Match == 0 || len(r.Mismatches) != 0 {
		t.Fatalf("type matches = %d, investigate = %+v", r.Summary.Type.Match, r.Mismatches)
	}
}
