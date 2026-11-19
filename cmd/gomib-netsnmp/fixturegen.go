//go:build cgo

package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gosnmp/gomib/cmd/internal/cliutil"
)

func (c *cli) cmdFixturegen(args []string) int {
	fs := flag.NewFlagSet("fixturegen", flag.ContinueOnError)

	var outDir string
	fs.StringVar(&outDir, "dir", "", "Output directory for fixture files (default: stdout for single module)")

	fs.Usage = func() {
		_, _ = fmt.Fprintf(fs.Output(), `Usage: gomib-netsnmp fixturegen [options] MODULE [MODULE...]

Generate JSON fixture files from net-snmp for ground-truth testing.
Each module is loaded independently with its imports and produces a JSON
file containing its NormalizedNode entries keyed by OID.

Options:
`)
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		return 1
	}

	modules := fs.Args()
	if len(modules) == 0 {
		fmt.Fprintln(os.Stderr, "error: at least one MODULE argument is required")
		fs.Usage()
		return 1
	}

	fmt.Fprintln(os.Stderr, "Loading MIBs with net-snmp...")
	exitCode := 0
	for _, mod := range modules {
		data, count, err := generateFixture(c.paths, mod)
		if err != nil {
			cliutil.PrintError("cannot generate fixture for %s: %v", mod, err)
			exitCode = 1
			continue
		}
		if count == 0 {
			cliutil.PrintError("no nodes found for module %s", mod)
			exitCode = 1
			continue
		}

		if outDir != "" {
			if err := os.MkdirAll(outDir, 0o750); err != nil {
				cliutil.PrintError("cannot create output directory: %v", err)
				return 1
			}
			path := filepath.Join(outDir, mod+".json")
			if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
				cliutil.PrintError("cannot write %s: %v", path, err)
				return 1
			}
			fmt.Fprintf(os.Stderr, "wrote %s (%d nodes)\n", path, count)
		} else {
			fmt.Println(string(data))
		}
	}

	return exitCode
}

// generateFixture loads one module with its imports and encodes its nodes in
// the JSON representation shared by fixturegen and validate.
func generateFixture(mibPaths []string, module string) (data []byte, nodeCount int, err error) {
	// MIBFILES can load additional MIBs from outside the requested paths.
	if err := os.Unsetenv("MIBFILES"); err != nil {
		return nil, 0, err
	}
	modules := []string{module}
	nodes, outcome := loadNativeWithDiagnostics(mibPaths, modules)
	for _, msg := range outcome.Diagnostics {
		fmt.Fprintln(os.Stderr, msg)
	}
	if outcome.Error != "" {
		return nil, 0, errors.New(outcome.Error)
	}
	if outcome.ParseErrors > 0 || outcome.UnresolvedReferences > 0 {
		return nil, 0, fmt.Errorf("net-snmp loading %s: %d parse errors, %d unresolved OIDs", module, outcome.ParseErrors, outcome.UnresolvedReferences)
	}
	filtered := filterByModules(nodes, modules)
	normalizeAnonymousLabels(filtered)
	data, err = json.MarshalIndent(filtered, "", "  ")
	return data, len(filtered), err
}

// Net-snmp numbers unnamed OID arcs with a process-wide counter. Use their
// OID for a stable, unique fixture label, including when reading older files.
func normalizeAnonymousLabels(nodes map[string]*NormalizedNode) {
	const prefix = "anonymous#"
	for oid, node := range nodes {
		if node == nil {
			continue
		}
		if suffix, ok := strings.CutPrefix(node.Name, prefix); ok {
			if _, err := strconv.ParseUint(suffix, 10, 64); err == nil {
				node.Name = prefix + oid
			}
		}
	}
}
