//go:build cgo

package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/gosnmp/gomib/cmd/internal/cliutil"
)

type validationResult struct {
	FilesChecked   int               `json:"files_checked"`
	TestsValidated int               `json:"tests_validated"`
	TestsPassed    int               `json:"tests_passed"`
	TestsFailed    int               `json:"tests_failed"`
	Failures       []validationIssue `json:"failures,omitempty"`
}

type validationIssue struct {
	File    string `json:"file"`
	OID     string `json:"oid"`
	Message string `json:"message"`
}

func (c *cli) cmdValidate(args []string) int {
	flags := flag.NewFlagSet("validate", flag.ContinueOnError)
	dir := flags.String("tests", "testdata/fixtures/netsnmp", "Directory of MODULE.json files written by fixturegen")
	if err := flags.Parse(args); err != nil {
		return 1
	}
	if flags.NArg() != 0 {
		cliutil.PrintError("unexpected argument %q", flags.Arg(0))
		return 1
	}

	result, err := validateFixtures(*dir, c.paths)
	if err != nil {
		cliutil.PrintError("%v", err)
		return 1
	}

	out, cleanup, err := c.getOutput()
	if err != nil {
		cliutil.PrintError("cannot open output: %v", err)
		return 1
	}
	defer cleanup()

	if c.jsonOutput {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(result); err != nil {
			cliutil.PrintError("json encode failed: %v", err)
			return 1
		}
	} else {
		fmt.Fprintf(out, "%d fixtures checked, %d nodes compared, %d passed, %d failed\n",
			result.FilesChecked, result.TestsValidated, result.TestsPassed, result.TestsFailed)
		for _, issue := range result.Failures {
			fmt.Fprintf(out, "%s: %s: %s\n", issue.File, issue.OID, issue.Message)
		}
	}
	if result.TestsFailed > 0 {
		return 1
	}
	return 0
}

func validateFixtures(dir string, mibPaths []string) (*validationResult, error) {
	fixtures, err := readFixtures(dir)
	if err != nil {
		return nil, err
	}
	result := &validationResult{FilesChecked: len(fixtures)}
	for _, module := range slices.Sorted(maps.Keys(fixtures)) {
		path := filepath.Join(dir, module+".json")
		actual, err := loadFixtureNodes(mibPaths, module)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		result.compareFixture(path, fixtures[module], actual)
	}
	result.TestsFailed = len(result.Failures)
	result.TestsPassed = result.TestsValidated - result.TestsFailed
	return result, nil
}

func readFixtures(dir string) (map[string]map[string]*NormalizedNode, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	fixtures := make(map[string]map[string]*NormalizedNode)
	for _, entry := range entries {
		module, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || entry.IsDir() {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var nodes map[string]*NormalizedNode
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&nodes); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if len(bytes.Trim(data[decoder.InputOffset():], " \t\r\n")) != 0 {
			return nil, fmt.Errorf("%s: trailing data after fixture", path)
		}
		if len(nodes) == 0 {
			return nil, fmt.Errorf("%s contains no fixture nodes", path)
		}
		fixtures[module] = nodes
	}
	if len(fixtures) == 0 {
		return nil, fmt.Errorf("no JSON fixtures in %s", dir)
	}
	return fixtures, nil
}

func (r *validationResult) compareFixture(path string, fixture, actual map[string]*NormalizedNode) {
	var issues []validationIssue
	for oid, want := range fixture {
		r.TestsValidated++
		got, ok := actual[oid]
		switch {
		case !ok:
			issues = append(issues, validationIssue{path, oid, "missing from net-snmp"})
		case !reflect.DeepEqual(want, got):
			issues = append(issues, validationIssue{path, oid, "node differs from net-snmp"})
		}
	}
	for oid := range actual {
		if _, ok := fixture[oid]; !ok {
			r.TestsValidated++
			issues = append(issues, validationIssue{path, oid, "missing from fixture"})
		}
	}
	slices.SortFunc(issues, func(a, b validationIssue) int { return cmp.Compare(a.OID, b.OID) })
	r.Failures = append(r.Failures, issues...)
}
