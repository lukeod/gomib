//go:build cgo

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gosnmp/gomib/internal/testutil"
)

func TestValidateEmptyInputs(t *testing.T) {
	c := cli{paths: []string{testutil.PrimaryCorpusDir(t)}, jsonOutput: true}
	for _, tc := range []struct {
		name string
		file string
		data string
	}{
		{name: "empty directory"},
		{name: "legacy Go tests", file: "tables_test.go", data: "package tables"},
		{name: "empty fixture", file: "IF-MIB.json", data: "{}"},
		{name: "malformed fixture", file: "IF-MIB.json", data: "{"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.file != "" {
				if err := os.WriteFile(filepath.Join(dir, tc.file), []byte(tc.data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if code := c.cmdValidate([]string{"-tests", dir}); code == 0 {
				t.Fatal("validate succeeded with no usable fixture nodes")
			}
		})
	}
	missing := filepath.Join(t.TempDir(), "missing")
	if _, err := validateFixtures(missing, c.paths); !os.IsNotExist(err) {
		t.Fatalf("missing fixture directory: got %v", err)
	}
}

func TestReadFixturesRejectsUnknownFieldAndTrailingData(t *testing.T) {
	for _, tc := range []struct{ name, data, want string }{
		{"unknown index field", `{"1":{"Indexes":[{"Name":"ifIndex","IsImplied":true}]}}`, `unknown field "IsImplied"`},
		{"second value", `{"1":{}} {}`, "trailing data"},
		{"trailing garbage", `{"1":{}} garbage`, "trailing data"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "IF-MIB.json")
			if err := os.WriteFile(path, []byte(tc.data), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := readFixtures(dir); err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want error containing %q and %q", err, path, tc.want)
			}
		})
	}
}

func TestFixtureRoundTripWithSharedOIDs(t *testing.T) {
	c := cli{paths: []string{testutil.PrimaryCorpusDir(t)}}
	dir := t.TempDir()
	if code := c.cmdFixturegen([]string{"-dir", dir, "SNMPv2-MIB", "RFC1213-MIB"}); code != 0 {
		t.Fatalf("fixturegen exited %d", code)
	}
	fixtures, err := readFixtures(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, module := range []string{"SNMPv2-MIB", "RFC1213-MIB"} {
		const sysDescr = "1.3.6.1.2.1.1.1"
		if node := fixtures[module][sysDescr]; node == nil || node.Module != module {
			t.Errorf("fixture for %s lacks its definition of sysDescr", module)
		}
	}
	result, err := validateFixtures(dir, c.paths)
	if err != nil {
		t.Fatal(err)
	}
	if result.TestsFailed != 0 {
		t.Fatalf("validation failures: %v", result.Failures)
	}
}

func TestCompareFixture(t *testing.T) {
	fixture := map[string]*NormalizedNode{
		"1": {Name: "same"},
		"2": {Name: "changed"},
		"3": {Name: "missing"},
	}
	actual := map[string]*NormalizedNode{
		"1": {Name: "same"},
		"2": {Name: "original"},
		"4": {Name: "added"},
	}
	var result validationResult
	result.compareFixture("TEST-MIB.json", fixture, actual)
	if result.TestsValidated != 4 {
		t.Errorf("compared %d nodes, want 4", result.TestsValidated)
	}
	want := []validationIssue{
		{"TEST-MIB.json", "2", "node differs from net-snmp"},
		{"TEST-MIB.json", "3", "missing from net-snmp"},
		{"TEST-MIB.json", "4", "missing from fixture"},
	}
	if !slices.Equal(result.Failures, want) {
		t.Errorf("got failures %v, want %v", result.Failures, want)
	}
}
