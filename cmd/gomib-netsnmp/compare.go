//go:build cgo

package main

import (
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/gosnmp/gomib/cmd/internal/cliutil"
)

const (
	loadComplete = "complete"
	loadPartial  = "partial"
	loadFailed   = "failed"
)

type loadOutcome struct {
	Status               string   `json:"status"`
	Error                string   `json:"error,omitempty"`
	ParseErrors          int      `json:"parse_errors,omitempty"`
	UnresolvedReferences int      `json:"unresolved_references,omitempty"`
	Diagnostics          []string `json:"diagnostics,omitempty"`
}

func newLoadOutcome(hasTree bool, err error) loadOutcome {
	outcome := loadOutcome{Status: loadComplete}
	if err != nil {
		outcome.Status = loadPartial
		outcome.Error = err.Error()
	}
	if !hasTree {
		outcome.Status = loadFailed
	}
	return outcome
}

// ComparisonResult holds the results of comparing gomib against net-snmp.
type ComparisonResult struct {
	NetSnmpLoad          loadOutcome        `json:"netsnmp_load"`
	GomibLoad            loadOutcome        `json:"gomib_load"`
	UnconfirmedInGomib   []string           `json:"unconfirmed_in_gomib,omitempty"`
	UnconfirmedInNetSnmp []string           `json:"unconfirmed_in_netsnmp,omitempty"`
	TotalNetSnmp         int                `json:"total_netsnmp"`
	TotalGomib           int                `json:"total_gomib"`
	MatchedNodes         int                `json:"matched_nodes"`
	Unavailable          []UnavailableField `json:"unavailable,omitempty"`
	Mismatches           []Mismatch         `json:"mismatches,omitempty"`
	MissingInGomib       []string           `json:"missing_in_gomib,omitempty"`
	MissingInNetSnmp     []string           `json:"missing_in_netsnmp,omitempty"`
	Summary              FieldCounts        `json:"summary"`
}

type UnavailableField struct {
	Gomib   string `json:"gomib,omitempty"`
	NetSnmp string `json:"netsnmp,omitempty"`
	OID     string `json:"oid"`
	Field   string `json:"field"`
	Side    string `json:"side"`
	Reason  string `json:"reason"`
}

// Mismatch describes a difference between gomib and net-snmp.
type Mismatch struct {
	OID           string `json:"oid"`
	Name          string `json:"name"`
	Module        string `json:"module"`
	Field         string `json:"field"`
	Gomib         string `json:"gomib"`
	NetSnmp       string `json:"netsnmp"`
	GomibModule   string `json:"gomib_module,omitempty"`   // Module per gomib (for overlap detection)
	NetSnmpModule string `json:"netsnmp_module,omitempty"` // Module per net-snmp (for overlap detection)
	GomibName     string `json:"gomib_name,omitempty"`
	smiv1Access   bool
	ModuleOverlap bool `json:"module_overlap,omitempty"`
}

// FieldCounts tracks match/mismatch counts per field.
type FieldCounts struct {
	Definition   CountPair `json:"definition"`
	Type         CountPair `json:"type"`
	Access       CountPair `json:"access"`
	Status       CountPair `json:"status"`
	Enums        CountPair `json:"enums"`
	Index        CountPair `json:"index"`
	Augments     CountPair `json:"augments"`
	Hint         CountPair `json:"hint"`
	TCName       CountPair `json:"tc_name"`
	Units        CountPair `json:"units"`
	Ranges       CountPair `json:"ranges"`
	DefaultValue CountPair `json:"default_value"`
	Bits         CountPair `json:"bits"`
	Varbinds     CountPair `json:"varbinds"`
}

// CountPair counts field agreements, mismatches, missing values, and module overlaps.
type CountPair struct {
	Match         int `json:"match"`
	Mismatch      int `json:"mismatch"`
	Missing       int `json:"missing,omitempty"`        // one side has value, other doesn't
	ModuleOverlap int `json:"module_overlap,omitempty"` // differing values from two known modules
}

func (c *cli) cmdCompare(args []string) int {
	fs := flag.NewFlagSet("compare", flag.ContinueOnError)

	var fieldFilter string
	var exampleLimit int
	var categorize bool
	var investigateOnly bool

	fs.StringVar(&fieldFilter, "field", "", "Show only mismatches for this field (definition, type, access, status, enums, index, augments, hint, tc_name, units, ranges, defval, bits, varbinds)")
	fs.IntVar(&exampleLimit, "limit", 5, "Number of examples to show per category (0 for all)")
	fs.BoolVar(&categorize, "categorize", false, "Categorize mismatches by likely cause")
	fs.BoolVar(&investigateOnly, "investigate", false, "Only show mismatches that need investigation (hide known benign differences)")

	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), `Usage: gomib-netsnmp compare [options] [MODULE...]

Compares all nodes between gomib and net-snmp:
- OID resolution
- Type mapping
- Access levels
- Enum values
- Index structures
- AUGMENTS relationships

Options:
`)
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		return 1
	}

	if exampleLimit < 0 {
		cliutil.PrintError("-limit must be zero or greater")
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
	netsnmpNodes, nativeLoad := loadNativeWithDiagnostics(mibPaths, modules)
	fmt.Fprintln(os.Stderr, "Loading MIBs with gomib...")
	gomibNodes, gomibLoad := loadGomibNodes(mibPaths, modules)

	netsnmpNodes, gomibNodes = comparisonNodes(netsnmpNodes, gomibNodes, modules)

	fmt.Fprintf(os.Stderr, "net-snmp: %d nodes, gomib: %d nodes\n", len(netsnmpNodes), len(gomibNodes))

	result := compareNodes(netsnmpNodes, gomibNodes)

	result.setLoadOutcomes(nativeLoad, gomibLoad)
	code := c.writeComparison(out, result, fieldFilter, exampleLimit, categorize, investigateOnly)
	if nativeLoad.Status != loadComplete || gomibLoad.Status != loadComplete {
		return 1
	}
	return code
}

// Absence on an incomplete side cannot establish a missing definition.
func (r *ComparisonResult) setLoadOutcomes(nativeLoad, gomibLoad loadOutcome) {
	r.NetSnmpLoad = nativeLoad
	r.GomibLoad = gomibLoad
	if nativeLoad.Status != loadComplete {
		r.UnconfirmedInNetSnmp, r.MissingInNetSnmp = r.MissingInNetSnmp, nil
	}
	if gomibLoad.Status != loadComplete {
		r.UnconfirmedInGomib, r.MissingInGomib = r.MissingInGomib, nil
	}
}

func (c *cli) writeComparison(out io.Writer, result *ComparisonResult, fieldFilter string, exampleLimit int, categorize, investigateOnly bool) int {
	if fieldFilter != "" {
		var filtered []Mismatch
		for i := range result.Mismatches {
			if result.Mismatches[i].Field == fieldFilter {
				filtered = append(filtered, result.Mismatches[i])
			}
		}
		result.Unavailable = slices.DeleteFunc(result.Unavailable, func(v UnavailableField) bool { return v.Field != fieldFilter })
		result.Mismatches = filtered
	}

	if c.jsonOutput {
		if investigateOnly {
			var investigate []Mismatch
			for _, categories := range mismatchCategoriesByField(mismatchesByField(result.Mismatches)) {
				for _, cat := range categories {
					if cat.Class != classBenign {
						investigate = append(investigate, cat.Mismatches...)
					}
				}
			}
			sortMismatches(investigate)
			result.Mismatches = investigate
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(result); err != nil {
			cliutil.PrintError("json encode failed: %v", err)
			return 1
		}
	} else {
		printComparisonResult(out, result, exampleLimit, categorize, investigateOnly)
	}

	return 0
}

// compareStringField compares a string field, tracking match/mismatch/missing.
func (r *ComparisonResult) compareStringField(counts *CountPair, oid, field, gVal, nsVal string, eq func(string, string) bool, gNode, nsNode *NormalizedNode) {
	if (gVal == "") == (nsVal == "") && eq(gVal, nsVal) {
		counts.Match++
		return
	}
	r.recordMismatch(counts, oid, field, gVal, nsVal, gNode, nsNode, gVal == "" || nsVal == "")
}

// compareCollectionField compares a collection field, tracking match/mismatch.
func (r *ComparisonResult) compareCollectionField(counts *CountPair, oid, field, gFmt, nsFmt string, equal, missing bool, gNode, nsNode *NormalizedNode) {
	if equal {
		counts.Match++
		return
	}
	r.recordMismatch(counts, oid, field, gFmt, nsFmt, gNode, nsNode, missing)
}

func (r *ComparisonResult) recordMismatch(counts *CountPair, oid, field, gomibVal, netsnmpVal string, gNode, nsNode *NormalizedNode, missing bool) {
	m := Mismatch{
		OID:     oid,
		Name:    nsNode.Name,
		Module:  nsNode.Module,
		Field:   field,
		Gomib:   gomibVal,
		NetSnmp: netsnmpVal,
	}
	m.GomibModule, m.GomibName = gNode.fieldSource(field)
	m.NetSnmpModule = nsNode.Module
	m.ModuleOverlap = m.GomibModule != "" && nsNode.Module != "" && m.GomibModule != nsNode.Module
	m.smiv1Access = gNode.smiv1Access
	switch {
	case m.ModuleOverlap:
		counts.ModuleOverlap++
	case missing:
		counts.Missing++
	default:
		counts.Mismatch++
	}
	r.Mismatches = append(r.Mismatches, m)
}

func (n *NormalizedNode) fieldSource(field string) (module, name string) {
	switch field {
	case "definition":
		return n.Module, n.Name
	case "type":
		if n.NodeType != "OBJECT-TYPE" {
			return n.Module, n.Name
		}
	case "varbinds":
		return cmp.Or(n.notificationModule, n.Module), cmp.Or(n.notificationName, n.Name)
	case "status":
		if n.notificationName != "" {
			return cmp.Or(n.notificationModule, n.Module), n.notificationName
		}
	}
	return cmp.Or(n.objectModule, n.Module), cmp.Or(n.objectName, n.Name)
}

func sortMismatches(rows []Mismatch) {
	sort.Slice(rows, func(i, j int) bool {
		a, b := &rows[i], &rows[j]
		return cmp.Or(cmp.Compare(a.OID, b.OID), cmp.Compare(a.GomibModule, b.GomibModule), cmp.Compare(a.GomibName, b.GomibName), cmp.Compare(a.Field, b.Field)) < 0
	})
}

// compareNodes performs a full comparison between net-snmp and gomib nodes.
func compareNodes(netsnmp, gomib map[string]*NormalizedNode) *ComparisonResult {
	result := &ComparisonResult{
		TotalNetSnmp: len(netsnmp),
		TotalGomib:   len(gomib),
	}

	allOIDs := make(map[string]bool)
	for oid := range netsnmp {
		allOIDs[oid] = true
	}
	for oid := range gomib {
		allOIDs[oid] = true
	}

	eq := func(a, b string) bool { return a == b }

	for _, oid := range slices.Sorted(maps.Keys(allOIDs)) {
		nsNode := netsnmp[oid]
		gNode := gomib[oid]

		if nsNode == nil {
			result.MissingInNetSnmp = append(result.MissingInNetSnmp, oid)
			continue
		}
		if gNode == nil {
			result.MissingInGomib = append(result.MissingInGomib, oid)
			continue
		}

		result.MatchedNodes++

		// Different preferred definitions are observable even if their fields agree.
		if nsNode.Module != "" && nsNode.Name != "" && gNode.Module != "" && gNode.Name != "" {
			result.compareStringField(&result.Summary.Definition, oid, "definition", gNode.Module+"::"+gNode.Name, nsNode.Module+"::"+nsNode.Name, eq, gNode, nsNode)
		}
		// String fields: match / mismatch / missing
		if nsNode.Type == "UNKNOWN" || (nsNode.Type == "OTHER" && gNode.Type != "" && gNode.Type != "OTHER") {
			result.Unavailable = append(result.Unavailable, UnavailableField{OID: oid, Field: "type", Side: "net-snmp", Reason: "no specific native type code", Gomib: gNode.Type, NetSnmp: nsNode.Type})
		} else if nsNode.Type != "OTHER" && nsNode.Type != "UNKNOWN" && (nsNode.Type != "" || gNode.Type != "") {
			result.compareStringField(&result.Summary.Type, oid, "type", gNode.Type, nsNode.Type, typesEquivalent, gNode, nsNode)
		}
		if nsNode.Access != "" || gNode.Access != "" {
			result.compareStringField(&result.Summary.Access, oid, "access", gNode.Access, nsNode.Access, eq, gNode, nsNode)
		}
		if nsNode.Status != "" || gNode.Status != "" {
			result.compareStringField(&result.Summary.Status, oid, "status", gNode.Status, nsNode.Status, eq, gNode, nsNode)
		}
		if nsNode.Hint != "" || gNode.Hint != "" {
			result.compareStringField(&result.Summary.Hint, oid, "hint", gNode.Hint, nsNode.Hint, hintsEquivalent, gNode, nsNode)
		}
		if nsNode.TCName != "" || gNode.TCName != "" {
			result.compareStringField(&result.Summary.TCName, oid, "tc_name", gNode.TCName, nsNode.TCName, eq, gNode, nsNode)
		}
		if nsNode.Units != "" || gNode.Units != "" {
			result.compareStringField(&result.Summary.Units, oid, "units", gNode.Units, nsNode.Units, eq, gNode, nsNode)
		}
		if nsNode.DefaultValue != "" || gNode.DefaultValue != "" {
			result.compareStringField(&result.Summary.DefaultValue, oid, "defval", gNode.DefaultValue, nsNode.DefaultValue, defaultValuesEquivalent, gNode, nsNode)
		}

		// Collection fields: match / mismatch
		if len(nsNode.EnumValues) > 0 || len(gNode.EnumValues) > 0 {
			result.compareCollectionField(&result.Summary.Enums, oid, "enums",
				formatEnums(gNode.EnumValues), formatEnums(nsNode.EnumValues),
				maps.Equal(nsNode.EnumValues, gNode.EnumValues), len(nsNode.EnumValues) == 0 || len(gNode.EnumValues) == 0, gNode, nsNode)
		}
		if len(nsNode.Indexes) > 0 || len(gNode.Indexes) > 0 {
			result.compareCollectionField(&result.Summary.Index, oid, "index",
				indexString(gNode.Indexes), indexString(nsNode.Indexes),
				indexesEqual(nsNode.Indexes, gNode.Indexes), len(nsNode.Indexes) == 0 || len(gNode.Indexes) == 0, gNode, nsNode)
		}
		if nsNode.Augments != "" || gNode.Augments != "" {
			result.compareStringField(&result.Summary.Augments, oid, "augments", gNode.Augments, nsNode.Augments, eq, gNode, nsNode)
		}
		if gNode.rangesUnavailable {
			result.Unavailable = append(result.Unavailable, UnavailableField{OID: oid, Field: "ranges", Side: "gomib", Reason: "constraint endpoint cannot be represented as int64", NetSnmp: rangesString(nsNode.Ranges)})
		} else if len(nsNode.Ranges) > 0 || len(gNode.Ranges) > 0 {
			result.compareCollectionField(&result.Summary.Ranges, oid, "ranges",
				rangesString(gNode.Ranges), rangesString(nsNode.Ranges),
				rangesEqual(nsNode.Ranges, gNode.Ranges), len(nsNode.Ranges) == 0 || len(gNode.Ranges) == 0, gNode, nsNode)
		}
		if len(nsNode.BitValues) > 0 || len(gNode.BitValues) > 0 {
			result.compareCollectionField(&result.Summary.Bits, oid, "bits",
				formatEnums(gNode.BitValues), formatEnums(nsNode.BitValues),
				maps.Equal(nsNode.BitValues, gNode.BitValues), len(nsNode.BitValues) == 0 || len(gNode.BitValues) == 0, gNode, nsNode)
		}
		if len(nsNode.Varbinds) > 0 || len(gNode.Varbinds) > 0 {
			result.compareCollectionField(&result.Summary.Varbinds, oid, "varbinds",
				varbindsString(gNode.Varbinds), varbindsString(nsNode.Varbinds),
				slices.Equal(nsNode.Varbinds, gNode.Varbinds), len(nsNode.Varbinds) == 0 || len(gNode.Varbinds) == 0, gNode, nsNode)
		}
	}

	// Sort missing lists for deterministic output
	slices.Sort(result.MissingInGomib)
	slices.Sort(result.MissingInNetSnmp)

	return result
}

// typesEquivalent checks if two type names are semantically equivalent.
// Handles differences in naming conventions between net-snmp and mib.
func typesEquivalent(a, b string) bool {
	if a == b {
		return true
	}
	return normalizeTypeName(a) == normalizeTypeName(b)
}

// normalizeTypeName maps type names to canonical forms for comparison.
func normalizeTypeName(t string) string {
	switch t {
	case "INTEGER", "Integer32":
		return "Integer32"
	case "COUNTER", "Counter", "Counter32":
		return "Counter32"
	case "GAUGE", "Gauge", "Gauge32":
		return "Gauge32"
	case "UNSIGNED32", "Unsigned32", "UInteger32":
		return "Unsigned32"
	case "TIMETICKS", "TimeTicks":
		return "TimeTicks"
	case "IPADDR", "IpAddress":
		return "IpAddress"
	case "OCTETSTR", "OCTET STRING", "OctetString":
		return "OCTET STRING"
	case "OBJID", "OBJECT IDENTIFIER", "ObjectIdentifier":
		return "OBJECT IDENTIFIER"
	case "COUNTER64", "Counter64":
		return "Counter64"
	case "BITS", "BITSTRING":
		return "BITS"
	case "OPAQUE", "Opaque":
		return "Opaque"
	default:
		return t
	}
}

func indexesEqual(a, b []IndexInfo) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name || a[i].Implied != b[i].Implied {
			return false
		}
	}
	return true
}

// hintsEquivalent checks if two display hints are semantically equivalent.
func hintsEquivalent(a, b string) bool {
	if a == b {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// rangesEqual checks if two range lists are equivalent.
func rangesEqual(a, b []RangeInfo) bool {
	if len(a) != len(b) {
		return false
	}
	// Sort both for comparison (order may differ)
	aCopy := make([]RangeInfo, len(a))
	bCopy := make([]RangeInfo, len(b))
	copy(aCopy, a)
	copy(bCopy, b)
	slices.SortFunc(aCopy, func(a, b RangeInfo) int {
		if c := cmp.Compare(a.Low, b.Low); c != 0 {
			return c
		}
		return cmp.Compare(a.High, b.High)
	})
	slices.SortFunc(bCopy, func(a, b RangeInfo) int {
		if c := cmp.Compare(a.Low, b.Low); c != 0 {
			return c
		}
		return cmp.Compare(a.High, b.High)
	})
	for i := range aCopy {
		if aCopy[i].Low != bCopy[i].Low || aCopy[i].High != bCopy[i].High {
			return false
		}
	}
	return true
}

// defaultValuesEquivalent checks if two default values are semantically equivalent.
func defaultValuesEquivalent(a, b string) bool {
	if a == b {
		return true
	}
	if strings.HasPrefix(a, `"`) || strings.HasPrefix(b, `"`) {
		return false // Quoted strings have already been compared verbatim above.
	}
	aNorm := strings.Trim(strings.TrimSpace(a), "\"'")
	bNorm := strings.Trim(strings.TrimSpace(b), "\"'")
	if aNorm == bNorm {
		return true
	}

	if hexZerosEquivalent(aNorm, bNorm) {
		return true
	}

	if hexOnesEquivalent(aNorm, bNorm) {
		return true
	}

	if oidSymbolicEquivalent(aNorm, bNorm) {
		return true
	}

	return false
}

// hexZerosEquivalent checks if one value is hex zeros and the other is "0".
func hexZerosEquivalent(a, b string) bool {
	return (isHexZeros(a) && b == "0") || (isHexZeros(b) && a == "0")
}

// hexOnesEquivalent checks if one value is hex all-ones (0xFFF...) and the other is "-1".
func hexOnesEquivalent(a, b string) bool {
	return (isHexAllOnes(a) && b == "-1") || (isHexAllOnes(b) && a == "-1")
}

// isHexAllOnes checks if a string is 0x followed by only F's (all bits set).
func isHexAllOnes(s string) bool {
	if !strings.HasPrefix(s, "0x") && !strings.HasPrefix(s, "0X") {
		return false
	}
	hex := strings.ToUpper(s[2:])
	if hex == "" {
		return false
	}
	for _, c := range hex {
		if c != 'F' {
			return false
		}
	}
	return true
}

// isHexZeros checks if a string is 0x followed by only zeros.
func isHexZeros(s string) bool {
	if !strings.HasPrefix(s, "0x") && !strings.HasPrefix(s, "0X") {
		return false
	}
	hex := s[2:]
	if hex == "" {
		return false
	}
	for _, c := range hex {
		if c != '0' {
			return false
		}
	}
	return true
}

// oidSymbolicEquivalent checks if two OID representations are equivalent
// using a table of known OID name-to-numeric mappings.
func oidSymbolicEquivalent(a, b string) bool {
	knownOIDs := map[string]string{
		"zeroDotZero":              "0.0",
		"snmpUDPDomain":            "1.3.6.1.6.1.1",
		"usmNoAuthProtocol":        "1.3.6.1.6.3.10.1.1.1",
		"usmNoPrivProtocol":        "1.3.6.1.6.3.10.1.2.1",
		"usmHMACMD5AuthProtocol":   "1.3.6.1.6.3.10.1.1.2",
		"usmHMACSHAAuthProtocol":   "1.3.6.1.6.3.10.1.1.3",
		"usmDESPrivProtocol":       "1.3.6.1.6.3.10.1.2.2",
		"pingIcmpEcho":             "1.3.6.1.2.1.80.3.1",
		"traceRouteUsingUdpProbes": "1.3.6.1.2.1.81.3.1",
		"sysUpTimeInstance":        "1.3.6.1.2.1.1.3.0",
	}

	if numeric, ok := knownOIDs[a]; ok && numeric == b {
		return true
	}
	if numeric, ok := knownOIDs[b]; ok && numeric == a {
		return true
	}

	return false
}

func formatEnums(enums map[int]string) string {
	if len(enums) == 0 {
		return "{}"
	}

	var keys []int
	for k := range enums {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s(%d)", enums[k], k))
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

func printComparisonResult(w io.Writer, result *ComparisonResult, exampleLimit int, categorize, investigateOnly bool) {
	fmt.Fprintln(w, strings.Repeat("=", 70))
	fmt.Fprintln(w, "GOMIB vs NET-SNMP COMPARISON RESULTS")
	fmt.Fprintln(w, strings.Repeat("=", 70))

	printLoadOutcome(w, "net-snmp", result.NetSnmpLoad, exampleLimit)
	printLoadOutcome(w, "gomib", result.GomibLoad, exampleLimit)
	fmt.Fprintf(w, "\nNode counts:\n")
	fmt.Fprintf(w, "  net-snmp nodes:      %6d\n", result.TotalNetSnmp)
	fmt.Fprintf(w, "  gomib nodes:         %6d\n", result.TotalGomib)
	fmt.Fprintf(w, "  common nodes:        %6d\n", result.MatchedNodes)
	fmt.Fprintf(w, "  missing in gomib:    %6d\n", len(result.MissingInGomib))
	fmt.Fprintf(w, "  missing in net-snmp: %6d\n", len(result.MissingInNetSnmp))

	fmt.Fprintf(w, "\nField agreement (for common OIDs):\n")
	printFieldAgreement(w, "definition", result.Summary.Definition)
	printFieldAgreement(w, "type", result.Summary.Type)
	printFieldAgreement(w, "access", result.Summary.Access)
	printFieldAgreement(w, "status", result.Summary.Status)
	printFieldAgreement(w, "enums", result.Summary.Enums)
	printFieldAgreement(w, "index", result.Summary.Index)
	printFieldAgreement(w, "augments", result.Summary.Augments)
	printFieldAgreement(w, "hint", result.Summary.Hint)
	printFieldAgreement(w, "tc_name", result.Summary.TCName)
	printFieldAgreement(w, "units", result.Summary.Units)
	printFieldAgreement(w, "ranges", result.Summary.Ranges)
	printFieldAgreement(w, "defval", result.Summary.DefaultValue)
	printFieldAgreement(w, "bits", result.Summary.Bits)
	printFieldAgreement(w, "varbinds", result.Summary.Varbinds)

	if len(result.Unavailable) > 0 {
		fmt.Fprintf(w, "\nUnavailable fields (%d):\n", len(result.Unavailable))
		limit := displayLimit(len(result.Unavailable), exampleLimit)
		for _, v := range result.Unavailable[:limit] {
			fmt.Fprintf(w, "  %s %s (%s): %s; gomib=%q net-snmp=%q\n", v.OID, v.Field, v.Side, v.Reason, v.Gomib, v.NetSnmp)
		}
	}
	if len(result.Mismatches) > 0 {
		byField := mismatchesByField(result.Mismatches)
		byCategory := mismatchCategoriesByField(byField)
		overlap, benign, investigate := countMismatchCategories(byCategory)
		fmt.Fprintf(w, "\nMismatch classification:\n")
		fmt.Fprintf(w, "  total:       %6d\n", len(result.Mismatches))
		fmt.Fprintf(w, "  module overlap: %3d  (different modules selected for the same OID)\n", overlap)
		fmt.Fprintf(w, "  benign:      %6d  (known representation differences)\n", benign)
		fmt.Fprintf(w, "  investigate: %6d  (including module overlaps)\n", investigate+overlap)

		fieldOrder := []string{"definition", "type", "access", "status", "enums", "index", "augments", "hint", "tc_name", "units", "ranges", "defval", "bits", "varbinds"}

		if categorize || investigateOnly {
			if investigateOnly {
				fmt.Fprintf(w, "\nMismatches needing investigation:\n")
				printOverlapFindings(w, result.Mismatches, exampleLimit)
			} else {
				fmt.Fprintf(w, "\nMismatches by field and category:\n")
			}
			for _, field := range fieldOrder {
				printCategorizedMismatches(w, field, byCategory[field], exampleLimit, investigateOnly)
			}
		} else {
			limitStr := fmt.Sprintf("up to %d each", exampleLimit)
			if exampleLimit == 0 {
				limitStr = "all"
			}
			fmt.Fprintf(w, "\nMismatches by field (%s):\n", limitStr)
			for _, field := range fieldOrder {
				mismatches, ok := byField[field]
				if !ok || len(mismatches) == 0 {
					continue
				}
				fmt.Fprintf(w, "\n  [%s] (%d total)\n", field, len(mismatches))
				limit := exampleLimit
				if limit == 0 || len(mismatches) < limit {
					limit = len(mismatches)
				}
				for i := range mismatches[:limit] {
					fmt.Fprintf(w, "    %s (%s::%s)\n", mismatches[i].OID, mismatches[i].Module, mismatches[i].Name)
					if mismatches[i].ModuleOverlap {
						fmt.Fprintf(w, "      module overlap: gomib=%s net-snmp=%s\n", mismatches[i].GomibModule, mismatches[i].NetSnmpModule)
					}
					fmt.Fprintf(w, "      gomib=%q net-snmp=%q\n", mismatches[i].Gomib, mismatches[i].NetSnmp)
				}
				if exampleLimit > 0 && len(mismatches) > limit {
					fmt.Fprintf(w, "    ... and %d more\n", len(mismatches)-limit)
				}
			}
		}
	}

	printMissingOIDs(w, "Missing in gomib", result.MissingInGomib)
	printMissingOIDs(w, "Missing in net-snmp", result.MissingInNetSnmp)
	printMissingOIDs(w, "Unconfirmed in gomib (incomplete load)", result.UnconfirmedInGomib)
	printMissingOIDs(w, "Unconfirmed in net-snmp (incomplete load)", result.UnconfirmedInNetSnmp)
}

func displayLimit(total, limit int) int {
	if limit <= 0 {
		return total
	}
	return min(total, limit)
}

func printLoadOutcome(w io.Writer, name string, outcome loadOutcome, limit int) {
	fmt.Fprintf(w, "\n%s load: %s\n", name, outcome.Status)
	if outcome.Error != "" {
		fmt.Fprintln(w, " ", outcome.Error)
	}
	if outcome.ParseErrors > 0 {
		fmt.Fprintf(w, "  parse errors: %d\n", outcome.ParseErrors)
	}
	if outcome.UnresolvedReferences > 0 {
		fmt.Fprintf(w, "  unresolved references: %d\n", outcome.UnresolvedReferences)
	}
	shown := displayLimit(len(outcome.Diagnostics), limit)
	for _, line := range outcome.Diagnostics[:shown] {
		fmt.Fprintln(w, " ", line)
	}
	if shown < len(outcome.Diagnostics) {
		fmt.Fprintf(w, "  ... and %d more diagnostics (-limit 0 for all)\n", len(outcome.Diagnostics)-shown)
	}
}

func printMissingOIDs(w io.Writer, label string, oids []string) {
	if len(oids) == 0 {
		return
	}
	fmt.Fprintf(w, "\n%s (%d):\n", label, len(oids))
	limit := min(20, len(oids))
	for _, oid := range oids[:limit] {
		fmt.Fprintf(w, "  %s\n", oid)
	}
	if len(oids) > limit {
		fmt.Fprintf(w, "  ... and %d more\n", len(oids)-limit)
	}
}

// Group overlap details by OID; an attached definition may supply only some fields.
func printOverlapFindings(w io.Writer, mismatches []Mismatch, limit int) {
	byOID := make(map[string][]Mismatch)
	for i := range mismatches {
		m := &mismatches[i]
		if m.ModuleOverlap {
			byOID[m.OID] = append(byOID[m.OID], *m)
		}
	}
	oids := slices.Sorted(maps.Keys(byOID))
	if len(oids) == 0 {
		return
	}
	fmt.Fprintf(w, "\n  Module selection differences (OIDs: %d):\n", len(oids))
	if limit > 0 && len(oids) > limit {
		oids = oids[:limit]
	}
	for _, oid := range oids {
		fmt.Fprintf(w, "    %s\n", oid)
		rows := byOID[oid]
		sortMismatches(rows)
		for i := range rows {
			m := &rows[i]
			if i == 0 || m.GomibModule != rows[i-1].GomibModule || m.GomibName != rows[i-1].GomibName {
				fmt.Fprintf(w, "      gomib=%s::%s net-snmp=%s::%s\n", m.GomibModule, m.GomibName, m.NetSnmpModule, m.Name)
			}
			if m.Field != "definition" {
				fmt.Fprintf(w, "        %s: gomib=%q net-snmp=%q\n", m.Field, m.Gomib, m.NetSnmp)
			}
		}
	}
	if len(oids) < len(byOID) {
		fmt.Fprintf(w, "    ... and %d more OIDs\n", len(byOID)-len(oids))
	}
}

type mismatchClass uint8

const (
	classInvestigate mismatchClass = iota
	classBenign
	classModuleOverlap
)

// MismatchCategory describes a category of mismatch with likely cause.
type MismatchCategory struct {
	Name        string
	Description string
	Class       mismatchClass
	Mismatches  []Mismatch
}

func printCategorizedMismatches(w io.Writer, field string, categories []MismatchCategory, limit int, investigateOnly bool) {
	var total, totalToShow int
	for _, cat := range categories {
		total += len(cat.Mismatches)
		if investigateOnly && cat.Class != classInvestigate {
			continue
		}
		totalToShow += len(cat.Mismatches)
	}

	if totalToShow == 0 {
		return
	}

	if investigateOnly {
		fmt.Fprintf(w, "\n  [%s] (%d investigate, %d total)\n", field, totalToShow, total)
	} else {
		fmt.Fprintf(w, "\n  [%s] (%d total)\n", field, total)
	}

	for _, cat := range categories {
		if len(cat.Mismatches) == 0 {
			continue
		}
		if investigateOnly && cat.Class != classInvestigate {
			continue
		}

		benignTag := ""
		if cat.Class == classBenign {
			benignTag = " [benign]"
		}
		fmt.Fprintf(w, "\n    %s (%d)%s - %s\n", cat.Name, len(cat.Mismatches), benignTag, cat.Description)

		showLimit := limit
		if showLimit == 0 || len(cat.Mismatches) < showLimit {
			showLimit = len(cat.Mismatches)
		}
		for i := range cat.Mismatches[:showLimit] {
			m := &cat.Mismatches[i]
			fmt.Fprintf(w, "      %s (%s::%s)\n", m.OID, m.Module, m.Name)
			if m.ModuleOverlap {
				fmt.Fprintf(w, "        module overlap: gomib=%s net-snmp=%s\n", m.GomibModule, m.NetSnmpModule)
			}
			fmt.Fprintf(w, "        gomib=%q net-snmp=%q\n", m.Gomib, m.NetSnmp)
		}
		if limit > 0 && len(cat.Mismatches) > showLimit {
			fmt.Fprintf(w, "      ... and %d more\n", len(cat.Mismatches)-showLimit)
		}
	}
}

func categorizeMismatches(field string, mismatches []Mismatch) []MismatchCategory {
	var overlaps, remaining []Mismatch
	for i := range mismatches {
		if mismatches[i].ModuleOverlap {
			overlaps = append(overlaps, mismatches[i])
		} else {
			remaining = append(remaining, mismatches[i])
		}
	}
	categories := categorizeField(field, remaining)
	if len(overlaps) > 0 {
		categories = append(categories, MismatchCategory{
			Name: "module overlap", Description: "different modules selected for the same OID",
			Class: classModuleOverlap, Mismatches: overlaps,
		})
	}
	return categories
}

func categorizeField(field string, mismatches []Mismatch) []MismatchCategory {
	switch field {
	case "ranges":
		return categorizeRanges(mismatches)
	case "defval":
		return categorizeDefval(mismatches)
	case "status":
		return categorizeStatus(mismatches)
	case "access":
		return categorizeAccess(mismatches)
	case "type":
		return categorizeType(mismatches)
	case "enums":
		return categorizeEnums(mismatches)
	case "varbinds":
		return categorizeVarbinds(mismatches)
	case "index":
		return categorizeIndex(mismatches)
	default:
		return []MismatchCategory{{Name: "uncategorized", Description: "all mismatches", Mismatches: mismatches}}
	}
}

func mismatchesByField(mismatches []Mismatch) map[string][]Mismatch {
	byField := make(map[string][]Mismatch)
	for i := range mismatches {
		byField[mismatches[i].Field] = append(byField[mismatches[i].Field], mismatches[i])
	}
	return byField
}

func mismatchCategoriesByField(byField map[string][]Mismatch) map[string][]MismatchCategory {
	result := make(map[string][]MismatchCategory)
	for field, group := range byField {
		result[field] = categorizeMismatches(field, group)
	}
	return result
}

func countMismatchCategories(byField map[string][]MismatchCategory) (overlap, benign, investigate int) {
	for _, categories := range byField {
		for _, cat := range categories {
			switch cat.Class {
			case classModuleOverlap:
				overlap += len(cat.Mismatches)
			case classBenign:
				benign += len(cat.Mismatches)
			case classInvestigate:
				investigate += len(cat.Mismatches)
			}
		}
	}

	return overlap, benign, investigate
}

func categorizeRanges(mismatches []Mismatch) []MismatchCategory {
	var signedUnsigned, countDiff, valueDiff, other []Mismatch

	for i := range mismatches {
		m := &mismatches[i]
		switch {
		case isSignedUnsignedDiff(m.Gomib, m.NetSnmp):
			signedUnsigned = append(signedUnsigned, mismatches[i])
		case countRanges(m.Gomib) != countRanges(m.NetSnmp):
			countDiff = append(countDiff, mismatches[i])
		case m.Gomib != m.NetSnmp:
			valueDiff = append(valueDiff, mismatches[i])
		default:
			other = append(other, mismatches[i])
		}
	}

	return []MismatchCategory{
		{Name: "signed/unsigned", Description: "net-snmp shows signed interpretation of unsigned values", Class: classBenign, Mismatches: signedUnsigned},
		{Name: "range-count", Description: "different number of range constraints", Mismatches: countDiff},
		{Name: "value-diff", Description: "different range values", Mismatches: valueDiff},
		{Name: "other", Description: "uncategorized", Mismatches: other},
	}
}

func categorizeDefval(mismatches []Mismatch) []MismatchCategory {
	var quoteDiff, hexZeros, hexDiff, oidSymbolic, enumDiff, emptyVsValue, spaceDiff, other []Mismatch

	for i := range mismatches {
		m := &mismatches[i]
		gNorm := normalizeDefval(m.Gomib)
		nNorm := normalizeDefval(m.NetSnmp)

		switch {
		case strings.HasPrefix(m.Gomib, `"`) || strings.HasPrefix(m.NetSnmp, `"`):
			other = append(other, *m)
		case gNorm == nNorm:
			quoteDiff = append(quoteDiff, mismatches[i])
		case strings.ReplaceAll(gNorm, " ", "") == strings.ReplaceAll(nNorm, " ", ""):
			spaceDiff = append(spaceDiff, mismatches[i])
		case gNorm == "" && nNorm != "":
			emptyVsValue = append(emptyVsValue, mismatches[i])
		case nNorm == "" && gNorm != "":
			emptyVsValue = append(emptyVsValue, mismatches[i])
		case isHexZeroDiff(gNorm, nNorm):
			hexZeros = append(hexZeros, mismatches[i])
		case strings.HasPrefix(gNorm, "0x") || strings.HasPrefix(nNorm, "0x") ||
			strings.Contains(gNorm, "'H") || strings.Contains(nNorm, "'H"):
			hexDiff = append(hexDiff, mismatches[i])
		case isOidSymbolicDiff(gNorm, nNorm):
			oidSymbolic = append(oidSymbolic, mismatches[i])
		case strings.Contains(gNorm, "(") || strings.Contains(nNorm, "("):
			enumDiff = append(enumDiff, mismatches[i])
		default:
			other = append(other, mismatches[i])
		}
	}

	return []MismatchCategory{
		{Name: "quoting", Description: "only differs in quote/escape style", Class: classBenign, Mismatches: quoteDiff},
		{Name: "whitespace", Description: "different whitespace in default values", Mismatches: spaceDiff},
		{Name: "hex-zeros", Description: "gomib 0x0000... vs net-snmp 0 (same semantic value)", Class: classBenign, Mismatches: hexZeros},
		{Name: "hex-format", Description: "hex string format difference", Mismatches: hexDiff},
		{Name: "oid-symbolic", Description: "gomib numeric OID vs net-snmp symbolic name", Mismatches: oidSymbolic},
		{Name: "enum-format", Description: "enum name vs numeric value", Mismatches: enumDiff},
		{Name: "empty-vs-value", Description: "one side has value, other empty", Mismatches: emptyVsValue},
		{Name: "other", Description: "uncategorized value difference", Mismatches: other},
	}
}

// isHexZeroDiff checks if gomib shows 0x0000... and net-snmp shows "0".
func isHexZeroDiff(gomib, netsnmp string) bool {
	if !strings.HasPrefix(gomib, "0x") {
		return false
	}
	hexPart := strings.TrimPrefix(gomib, "0x")
	for _, c := range hexPart {
		if c != '0' {
			return false
		}
	}
	return netsnmp == "0"
}

// isOidSymbolicDiff checks if gomib shows numeric OID and net-snmp shows symbolic name.
func isOidSymbolicDiff(gomib, netsnmp string) bool {
	if !strings.Contains(gomib, ".") {
		return false
	}
	isNumericOID := true
	for _, c := range gomib {
		if c != '.' && (c < '0' || c > '9') {
			isNumericOID = false
			break
		}
	}
	if !isNumericOID {
		return false
	}
	hasLetter := false
	for _, c := range netsnmp {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			hasLetter = true
			break
		}
	}
	return hasLetter && !strings.Contains(netsnmp, ".")
}

// normalizeDefval removes quoting/escaping to get the semantic value.
func normalizeDefval(s string) string {
	s = strings.ReplaceAll(s, "\\\"", "\"")
	s = strings.ReplaceAll(s, "\\\\", "\\")
	s = strings.Trim(strings.TrimSpace(s), "\"'")
	return s
}

func categorizeStatus(mismatches []Mismatch) []MismatchCategory {
	var deprecatedObsolete, currentMandatory, other []Mismatch

	for i := range mismatches {
		m := &mismatches[i]
		g, n := strings.ToLower(m.Gomib), strings.ToLower(m.NetSnmp)
		switch {
		case (g == "deprecated" && n == "obsolete") || (g == "obsolete" && n == "deprecated"):
			deprecatedObsolete = append(deprecatedObsolete, mismatches[i])
		case (g == "current" && n == "mandatory") || (g == "mandatory" && n == "current"):
			currentMandatory = append(currentMandatory, mismatches[i])
		default:
			other = append(other, mismatches[i])
		}
	}

	return []MismatchCategory{
		{Name: "deprecated/obsolete", Description: "deprecated vs obsolete (often equivalent)", Mismatches: deprecatedObsolete},
		{Name: "current/mandatory", Description: "SMIv1 mandatory vs SMIv2 current", Class: classBenign, Mismatches: currentMandatory},
		{Name: "other", Description: "other status differences", Mismatches: other},
	}
}

func categorizeAccess(mismatches []Mismatch) []MismatchCategory {
	var rwCreate, naReadOnly, other []Mismatch

	for i := range mismatches {
		m := &mismatches[i]
		g, n := strings.ToLower(m.Gomib), strings.ToLower(m.NetSnmp)
		switch {
		case m.smiv1Access && ((g == "read-create" && n == "read-write") || (g == "read-write" && n == "read-create")):
			rwCreate = append(rwCreate, mismatches[i])
		case (g == "not-accessible" && n == "read-only") || (g == "read-only" && n == "not-accessible"):
			naReadOnly = append(naReadOnly, mismatches[i])
		default:
			other = append(other, mismatches[i])
		}
	}

	return []MismatchCategory{
		{Name: "read-write/read-create", Description: "SMIv1 read-write vs SMIv2 read-create", Class: classBenign, Mismatches: rwCreate},
		{Name: "access-level", Description: "not-accessible vs read-only", Mismatches: naReadOnly},
		{Name: "other", Description: "other access differences", Mismatches: other},
	}
}

func categorizeType(mismatches []Mismatch) []MismatchCategory {
	var networkAddr, other []Mismatch

	for i := range mismatches {
		m := &mismatches[i]
		g, n := normalizeTypeName(m.Gomib), normalizeTypeName(m.NetSnmp)
		if (g == "NetworkAddress" && n == "IpAddress") || (g == "IpAddress" && n == "NetworkAddress") {
			networkAddr = append(networkAddr, *m)
		} else {
			other = append(other, *m)
		}
	}

	return []MismatchCategory{
		{Name: "address-types", Description: "NetworkAddress vs IpAddress (SMIv1 legacy)", Class: classBenign, Mismatches: networkAddr},
		{Name: "other", Description: "other type differences", Mismatches: other},
	}
}

func categorizeEnums(mismatches []Mismatch) []MismatchCategory {
	var gomibMoreValues, netsnmpMoreValues, valueDiff, other []Mismatch

	for i := range mismatches {
		m := &mismatches[i]
		gCount := strings.Count(m.Gomib, "(")
		nCount := strings.Count(m.NetSnmp, "(")
		switch {
		case gCount > nCount:
			gomibMoreValues = append(gomibMoreValues, mismatches[i])
		case nCount > gCount:
			netsnmpMoreValues = append(netsnmpMoreValues, mismatches[i])
		case gCount != nCount:
			other = append(other, mismatches[i])
		default:
			valueDiff = append(valueDiff, mismatches[i])
		}
	}

	return []MismatchCategory{
		{Name: "gomib-more-values", Description: "gomib has more enum values (check MIB source)", Mismatches: gomibMoreValues},
		{Name: "netsnmp-more-values", Description: "net-snmp has more enum values (check for import shadowing)", Mismatches: netsnmpMoreValues},
		{Name: "enum-values", Description: "different enum names or numbers", Mismatches: valueDiff},
		{Name: "other", Description: "uncategorized", Mismatches: other},
	}
}

func categorizeVarbinds(mismatches []Mismatch) []MismatchCategory {
	return categorizeByCommaCount(mismatches, "objects", "OBJECTS")
}

func categorizeIndex(mismatches []Mismatch) []MismatchCategory {
	return categorizeByCommaCount(mismatches, "indexes", "INDEX items")
}

func categorizeByCommaCount(mismatches []Mismatch, field, label string) []MismatchCategory {
	var netsnmpMore, gomibMore, different, other []Mismatch

	for i := range mismatches {
		m := &mismatches[i]
		gCount := strings.Count(m.Gomib, ",") + 1
		nCount := strings.Count(m.NetSnmp, ",") + 1
		if m.Gomib == "" || m.Gomib == "{}" {
			gCount = 0
		}
		if m.NetSnmp == "" || m.NetSnmp == "{}" {
			nCount = 0
		}

		switch {
		case nCount > gCount:
			netsnmpMore = append(netsnmpMore, mismatches[i])
		case gCount > nCount:
			gomibMore = append(gomibMore, mismatches[i])
		case gCount == nCount && gCount > 0:
			different = append(different, mismatches[i])
		default:
			other = append(other, mismatches[i])
		}
	}

	return []MismatchCategory{
		{Name: "netsnmp-more-" + field, Description: "net-snmp has more " + label + " (check for unresolved refs)", Mismatches: netsnmpMore},
		{Name: "gomib-more-" + field, Description: "gomib has more " + label, Mismatches: gomibMore},
		{Name: "different-" + field, Description: "same count but different " + field + " names", Mismatches: different},
		{Name: "other", Description: "uncategorized", Mismatches: other},
	}
}

func countRanges(s string) int {
	return strings.Count(s, "..")
}

// isSignedUnsignedDiff checks if the range difference is due to signed vs
// unsigned interpretation. Each value that differs must differ by exactly
// 2^32, which is the C int overflow that causes net-snmp to display unsigned
// values as signed (e.g. 4294967295 as -1).
func isSignedUnsignedDiff(gomib, netsnmp string) bool {
	gVals := parseRangeValues(gomib)
	nVals := parseRangeValues(netsnmp)
	if len(gVals) == 0 || len(gVals) != len(nVals) {
		return false
	}
	hasDiff := false
	for i := range gVals {
		if gVals[i] == nVals[i] {
			continue
		}
		diff := gVals[i] - nVals[i]
		if diff != 1<<32 && diff != -(1<<32) {
			return false
		}
		hasDiff = true
	}
	return hasDiff
}

// parseRangeValues extracts all int64 values from a range string like
// "(0..255 | 1024..2048)" into a flat slice [0, 255, 1024, 2048].
func parseRangeValues(s string) []int64 {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "()")
	var vals []int64
	for part := range strings.SplitSeq(s, "|") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if low, high, ok := strings.Cut(part, ".."); ok {
			if v, err := strconv.ParseInt(strings.TrimSpace(low), 10, 64); err == nil {
				vals = append(vals, v)
			} else {
				return nil
			}
			if v, err := strconv.ParseInt(strings.TrimSpace(high), 10, 64); err == nil {
				vals = append(vals, v)
			} else {
				return nil
			}
		} else {
			if v, err := strconv.ParseInt(part, 10, 64); err == nil {
				vals = append(vals, v)
			} else {
				return nil
			}
		}
	}
	return vals
}

func printFieldAgreement(w io.Writer, name string, c CountPair) {
	total := c.Match + c.Mismatch + c.Missing + c.ModuleOverlap
	if total == 0 {
		return
	}
	fmt.Fprintf(w, "  %-10s %5d match, %5d mismatch", name+":", c.Match, c.Mismatch)
	if c.Missing > 0 {
		fmt.Fprintf(w, ", %5d missing", c.Missing)
	}
	if c.ModuleOverlap > 0 {
		fmt.Fprintf(w, ", %5d module overlap", c.ModuleOverlap)
	}
	fmt.Fprintf(w, " (%.1f%% agreement)\n", 100*float64(c.Match)/float64(total))
}
