//go:build cgo

package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/gosnmp/gomib/cmd/internal/cliutil"
)

// TableComparisonResult holds INDEX and AUGMENTS comparison results.
type TableComparisonResult struct {
	TotalTables     int               `json:"total_tables"`
	MatchedTables   int               `json:"matched_tables"`
	IndexMatches    int               `json:"index_matches"`
	IndexMismatches []TableMismatch   `json:"index_mismatches,omitempty"`
	AugmentMatches  int               `json:"augment_matches"`
	AugmentMisses   []TableMismatch   `json:"augment_mismatches,omitempty"`
	Tables          []TableComparison `json:"tables,omitempty"`
}

// TableMismatch describes an INDEX or AUGMENTS difference for one row.
type TableMismatch struct {
	RowName string `json:"row_name"`
	Module  string `json:"module"`
	OID     string `json:"oid"`
	Field   string `json:"field"`
	Gomib   string `json:"gomib"`
	NetSnmp string `json:"netsnmp"`
}

// TableComparison holds per-row comparison data for detailed output.
type TableComparison struct {
	TableName     string      `json:"table_name"`
	RowName       string      `json:"row_name"`
	Module        string      `json:"module"`
	OID           string      `json:"oid"`
	NetSnmpIndex  []IndexInfo `json:"netsnmp_index"`
	GomibIndex    []IndexInfo `json:"gomib_index"`
	IndexMatch    bool        `json:"index_match"`
	NetSnmpAug    string      `json:"netsnmp_augments,omitempty"`
	GomibAug      string      `json:"gomib_augments,omitempty"`
	AugmentsMatch bool        `json:"augments_match"`
}

func (c *cli) cmdTables(args []string) int {
	fs := flag.NewFlagSet("tables", flag.ContinueOnError)
	detailed := fs.Bool("detailed", false, "Show detailed per-table comparison")

	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), `Usage: gomib-netsnmp tables [options] [MODULE...]

Table-specific comparison:
- INDEX clause (names, order, IMPLIED)
- AUGMENTS targets
- Column membership

Options:
`)
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		return 1
	}

	modules := fs.Args()
	mibPaths := c.paths

	out, cleanup, err := c.getOutput()
	if err != nil {
		cliutil.PrintError("cannot open output: %v", err)
		return 1
	}
	defer cleanup()

	fmt.Fprintln(os.Stderr, "Loading MIBs with net-snmp...")
	netsnmpNodes, _, err := loadNetSnmpNodes(mibPaths, modules)
	if err != nil {
		cliutil.PrintError("net-snmp load failed: %v", err)
		return 1
	}

	fmt.Fprintln(os.Stderr, "Loading MIBs with mib...")
	gomibNodes, outcome := loadGomibNodes(mibPaths, modules)
	if outcome.Error != "" {
		cliutil.PrintError("gomib load failed: %s", outcome.Error)
		return 1
	}

	netsnmpNodes, gomibNodes = comparisonNodes(netsnmpNodes, gomibNodes, modules)

	result := compareTables(netsnmpNodes, gomibNodes, *detailed)

	if c.jsonOutput {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(result); err != nil {
			cliutil.PrintError("json encode failed: %v", err)
			return 1
		}
	} else {
		printTableComparisonResult(out, result, *detailed)
	}

	return 0
}

func compareTables(netsnmp, gomib map[string]*NormalizedNode, detailed bool) *TableComparisonResult {
	result := &TableComparisonResult{}

	// A row may carry INDEX or AUGMENTS on only one side.
	rowOIDs := make(map[string]bool)
	for _, tree := range []map[string]*NormalizedNode{netsnmp, gomib} {
		for oid, node := range tree {
			if len(node.Indexes) > 0 || node.Augments != "" {
				rowOIDs[oid] = true
			}
		}
	}
	result.TotalTables = len(rowOIDs)
	for _, oid := range slices.Sorted(maps.Keys(rowOIDs)) {
		ns, g := netsnmp[oid], gomib[oid]
		if ns == nil {
			result.IndexMismatches = append(result.IndexMismatches, TableMismatch{RowName: g.Name, Module: g.Module, OID: oid, Field: "missing", Gomib: indexString(g.Indexes), NetSnmp: "(not found)"})
			if detailed {
				result.Tables = append(result.Tables, TableComparison{RowName: g.Name, Module: g.Module, OID: oid, GomibIndex: g.Indexes, GomibAug: g.Augments})
			}
			continue
		}
		tc := TableComparison{
			RowName:      ns.Name,
			Module:       ns.Module,
			OID:          oid,
			NetSnmpIndex: ns.Indexes,
			NetSnmpAug:   ns.Augments,
		}

		if g != nil {
			result.MatchedTables++
			tc.GomibIndex = g.Indexes
			tc.GomibAug = g.Augments

			if indexesEqual(ns.Indexes, g.Indexes) {
				result.IndexMatches++
				tc.IndexMatch = true
			} else {
				result.IndexMismatches = append(result.IndexMismatches, TableMismatch{
					RowName: ns.Name,
					Module:  ns.Module,
					OID:     oid,
					Field:   "INDEX",
					Gomib:   indexString(g.Indexes),
					NetSnmp: indexString(ns.Indexes),
				})
			}

			if ns.Augments != "" || g.Augments != "" {
				if ns.Augments == g.Augments {
					result.AugmentMatches++
					tc.AugmentsMatch = true
				} else {
					result.AugmentMisses = append(result.AugmentMisses, TableMismatch{
						RowName: ns.Name,
						Module:  ns.Module,
						OID:     oid,
						Field:   "AUGMENTS",
						Gomib:   g.Augments,
						NetSnmp: ns.Augments,
					})
				}
			}
		} else {
			result.IndexMismatches = append(result.IndexMismatches, TableMismatch{
				RowName: ns.Name,
				Module:  ns.Module,
				OID:     oid,
				Field:   "missing",
				Gomib:   "(not found)",
				NetSnmp: indexString(ns.Indexes),
			})
		}

		if detailed {
			result.Tables = append(result.Tables, tc)
		}
	}

	return result
}

func printTableComparisonResult(w io.Writer, result *TableComparisonResult, detailed bool) {
	fmt.Fprintln(w, strings.Repeat("=", 70))
	fmt.Fprintln(w, "TABLE COMPARISON RESULTS")
	fmt.Fprintln(w, strings.Repeat("=", 70))

	fmt.Fprintf(w, "\nTable/Row counts:\n")
	fmt.Fprintf(w, "  Total rows with INDEX/AUGMENTS: %d\n", result.TotalTables)
	fmt.Fprintf(w, "  Matched in both libraries:      %d\n", result.MatchedTables)

	if result.MatchedTables > 0 {
		idxTotal := result.IndexMatches + len(result.IndexMismatches)
		fmt.Fprintf(w, "\nINDEX accuracy:\n")
		fmt.Fprintf(w, "  Matches:    %d / %d\n", result.IndexMatches, idxTotal)
		fmt.Fprintf(w, "  Mismatches: %d\n", len(result.IndexMismatches))

		augTotal := result.AugmentMatches + len(result.AugmentMisses)
		if augTotal > 0 {
			fmt.Fprintf(w, "\nAUGMENTS accuracy:\n")
			fmt.Fprintf(w, "  Matches:    %d / %d\n", result.AugmentMatches, augTotal)
			fmt.Fprintf(w, "  Mismatches: %d\n", len(result.AugmentMisses))
		}
	}

	if len(result.IndexMismatches) > 0 {
		fmt.Fprintf(w, "\nINDEX mismatches:\n")
		for _, m := range result.IndexMismatches {
			fmt.Fprintf(w, "  %s::%s (%s)\n", m.Module, m.RowName, m.OID)
			fmt.Fprintf(w, "    net-snmp: %s\n", m.NetSnmp)
			fmt.Fprintf(w, "    gomib:    %s\n", m.Gomib)
		}
	}

	if len(result.AugmentMisses) > 0 {
		fmt.Fprintf(w, "\nAUGMENTS mismatches:\n")
		for _, m := range result.AugmentMisses {
			fmt.Fprintf(w, "  %s::%s (%s)\n", m.Module, m.RowName, m.OID)
			fmt.Fprintf(w, "    net-snmp: AUGMENTS { %s }\n", m.NetSnmp)
			fmt.Fprintf(w, "    gomib:    AUGMENTS { %s }\n", m.Gomib)
		}
	}

	if detailed && len(result.Tables) > 0 {
		fmt.Fprintf(w, "\nDetailed table comparison:\n")
		for i := range result.Tables {
			tc := &result.Tables[i]
			status := "OK"
			if !tc.IndexMatch {
				status = "INDEX MISMATCH"
			}
			if tc.NetSnmpAug != "" && !tc.AugmentsMatch {
				if status == "OK" {
					status = "AUGMENTS MISMATCH"
				} else {
					status += ", AUGMENTS MISMATCH"
				}
			}

			fmt.Fprintf(w, "\n  %s::%s [%s]\n", tc.Module, tc.RowName, status)
			fmt.Fprintf(w, "    OID: %s\n", tc.OID)
			fmt.Fprintf(w, "    net-snmp INDEX: %s\n", indexString(tc.NetSnmpIndex))
			fmt.Fprintf(w, "    gomib INDEX:    %s\n", indexString(tc.GomibIndex))
			if tc.NetSnmpAug != "" || tc.GomibAug != "" {
				fmt.Fprintf(w, "    net-snmp AUGMENTS: %s\n", tc.NetSnmpAug)
				fmt.Fprintf(w, "    gomib AUGMENTS:    %s\n", tc.GomibAug)
			}
		}
	}
}
