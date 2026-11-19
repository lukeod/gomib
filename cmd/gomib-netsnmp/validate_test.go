//go:build cgo

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gosnmp/gomib/internal/testutil"
)

func TestFixtureRoundTripWithAnonymousArcs(t *testing.T) {
	sourceDir := t.TempDir()
	for i, module := range []string{"AAA-MIB", "BBB-MIB"} {
		source := fmt.Sprintf("%s DEFINITIONS ::= BEGIN\nleaf OBJECT IDENTIFIER ::= { iso %d 17 3 }\nEND\n", module, 111+i)
		if err := os.WriteFile(filepath.Join(sourceDir, module+".mib"), []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c := cli{paths: []string{sourceDir}}
	dir := t.TempDir()
	if code := c.cmdFixturegen([]string{"-dir", dir, "BBB-MIB", "AAA-MIB"}); code != 0 {
		t.Fatalf("fixturegen exited %d", code)
	}
	path := filepath.Join(dir, "AAA-MIB.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Mix a label from an older fixture with the newly generated labels.
	const stable = `"anonymous#1.111.17"`
	legacy := strings.Replace(string(data), stable, `"anonymous#57"`, 1)
	if legacy == string(data) {
		t.Fatalf("generated fixture lacks %s", stable)
	}
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := validateFixtures(dir, c.paths)
	if err != nil {
		t.Fatal(err)
	}
	if result.TestsPassed != 6 || result.TestsFailed != 0 {
		t.Fatalf("validation result: %+v", result)
	}
}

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

func TestReadFixturesRejectsInvalidJSONFixtures(t *testing.T) {
	for _, tc := range []struct{ name, data, want string }{
		{"duplicate OID", `{"1.3":{"Name":"wrong"},"1.3":{"Name":"correct"}}`, `duplicate OID "1.3"`},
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

func TestFixtureRoundTripWithNonUTF8Reference(t *testing.T) {
	const module = "ENCODING-MIB"
	const source = `ENCODING-MIB DEFINITIONS ::= BEGIN
IMPORTS OBJECT-TYPE, enterprises FROM SNMPv2-SMI;
encodingRoot OBJECT IDENTIFIER ::= { enterprises 99999 }
encodingValue OBJECT-TYPE
    SYNTAX INTEGER
    MAX-ACCESS read-only
    STATUS current
    DESCRIPTION "Test object"
    REFERENCE "caf` + "\xe9" + `"
    ::= { encodingRoot 1 }
END`
	sourceDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(sourceDir, module+".mib"), []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	c := cli{paths: []string{sourceDir, testutil.PrimaryCorpusDir(t)}}
	dir := t.TempDir()
	if code := c.cmdFixturegen([]string{"-dir", dir, module}); code != 0 {
		t.Fatalf("fixturegen exited %d", code)
	}
	fixtures, err := readFixtures(dir)
	if err != nil {
		t.Fatal(err)
	}
	if node := fixtures[module]["1.3.6.1.4.1.99999.1"]; node == nil || node.Reference != "caf\uFFFD" {
		t.Fatalf("unexpected fixture node: %+v", node)
	}
	if code := c.cmdValidate([]string{"-tests", dir}); code != 0 {
		t.Fatalf("validate exited %d", code)
	}
}

func TestFixturegenMissingModule(t *testing.T) {
	c := cli{paths: []string{testutil.PrimaryCorpusDir(t)}}
	dir := t.TempDir()
	if code := c.cmdFixturegen([]string{"-dir", dir, "ABSENT-TEST-MIB", "IF-MIB"}); code == 0 {
		t.Fatal("fixturegen succeeded with a missing requested module")
	}
	if _, err := os.Stat(filepath.Join(dir, "IF-MIB.json")); err != nil {
		t.Fatal(err)
	}
}

func TestFixtureLoadIgnoresMIBFILES(t *testing.T) {
	dir := t.TempDir()
	const module = "EXTERNAL-MIB"
	path := filepath.Join(t.TempDir(), module+".mib")
	const source = `EXTERNAL-MIB DEFINITIONS ::= BEGIN
externalRoot OBJECT IDENTIFIER ::= { iso 42 }
END`
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MIBFILES", path)
	c := cli{paths: []string{dir}}
	if code := c.cmdFixturegen([]string{"-dir", t.TempDir(), module}); code == 0 {
		t.Fatal("generated a fixture from MIBFILES outside the search path")
	}
}

func TestPartialLoadRejectsFixture(t *testing.T) {
	const module = "PARTIAL-MIB"
	const valid = `PARTIAL-MIB DEFINITIONS ::= BEGIN
leaf OBJECT IDENTIFIER ::= { iso 17 }
END`
	const broken = `PARTIAL-MIB DEFINITIONS ::= BEGIN
IMPORTS absentRoot FROM ABSENT-MIB;
leaf OBJECT IDENTIFIER ::= { iso 17 }
lostLeaf OBJECT IDENTIFIER ::= { absentRoot 1 }
END`
	src, fixtures := t.TempDir(), t.TempDir()
	path := filepath.Join(src, module+".mib")
	if err := os.WriteFile(path, []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}
	c := cli{paths: []string{src}}
	args := []string{"-dir", fixtures, module}
	if code := c.cmdFixturegen(args); code != 0 {
		t.Fatalf("fixturegen exited %d", code)
	}
	fixture := filepath.Join(fixtures, module+".json")
	// Leading whitespace detects a rewrite even if the partial tree has the same nodes.
	data, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	original := append([]byte("\n"), data...)
	if err := os.WriteFile(fixture, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := c.cmdFixturegen(args); code == 0 {
		t.Fatal("fixturegen accepted a partial load")
	}
	got, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, original) {
		t.Fatal("fixturegen overwrote the existing fixture")
	}
	if _, err := validateFixtures(fixtures, c.paths); err == nil || !strings.Contains(err.Error(), "parse error") {
		t.Fatalf("expected a net-snmp parse error, got %v", err)
	}
}
