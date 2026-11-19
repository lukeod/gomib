//go:build cgo

package main

import (
	"bytes"
	"encoding/gob"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// Some net-snmp releases retain orphan nodes across shutdown_mib calls.
// Run each reference load in a fresh instance of this executable. Stdout is
// the private response channel; stderr carries native parser diagnostics.
const nativeWorkerArg = "--internal-read-net-snmp"

type (
	nativeRequest  struct{ Paths, Modules []string }
	nativeResponse struct {
		Nodes   map[string]*NormalizedNode
		Outcome loadOutcome
	}
)

func runNativeWorker(input io.Reader, output io.Writer) error {
	var req nativeRequest
	if err := gob.NewDecoder(input).Decode(&req); err != nil {
		return err
	}
	enableNativeParseDiagnostics()
	nodes, count, err := loadNetSnmpNodes(req.Paths, req.Modules)
	outcome := newLoadOutcome(nodes != nil, err)
	outcome.ParseErrors = count
	return gob.NewEncoder(output).Encode(nativeResponse{nodes, outcome})
}

func loadNativeWithDiagnostics(paths, modules []string) (nodes map[string]*NormalizedNode, outcome loadOutcome) {
	executable, err := os.Executable()
	if err != nil {
		return nil, newLoadOutcome(false, err)
	}
	var req bytes.Buffer
	if err := gob.NewEncoder(&req).Encode(nativeRequest{paths, modules}); err != nil {
		return nil, newLoadOutcome(false, err)
	}
	cmd := exec.Command(executable, nativeWorkerArg)
	cmd.Stdin = &req
	var log bytes.Buffer
	cmd.Stderr = &log
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, newLoadOutcome(false, err)
	}
	if err := cmd.Start(); err != nil {
		return nil, newLoadOutcome(false, err)
	}
	var reply nativeResponse
	decodeErr := gob.NewDecoder(stdout).Decode(&reply)
	// Close the pipe even on a decoding error so the worker cannot block in Write.
	_ = stdout.Close()
	if err := cmd.Wait(); err != nil {
		reply = nativeResponse{Outcome: newLoadOutcome(false, fmt.Errorf("net-snmp worker: %w", err))}
	} else if decodeErr != nil {
		reply = nativeResponse{Outcome: newLoadOutcome(false, fmt.Errorf("net-snmp worker response: %w", decodeErr))}
	}
	outcome = reply.Outcome
	if messages := strings.TrimSuffix(log.String(), "\n"); messages != "" {
		outcome.Diagnostics = strings.Split(messages, "\n")
	}
	outcome.UnresolvedReferences = countUnresolvedNativeNodes(outcome.Diagnostics, reply.Nodes)
	if outcome.Status != loadFailed && (outcome.ParseErrors > 0 || outcome.UnresolvedReferences > 0) {
		outcome.Status = loadPartial
	}
	return reply.Nodes, outcome
}

// Net-snmp has no accessor for outstanding orphans. Match its old and new
// warning formats and discard provisional warnings for nodes later adopted.
func countUnresolvedNativeNodes(diagnostics []string, nodes map[string]*NormalizedNode) int {
	type definition struct{ module, name string }
	unresolved := make(map[definition]bool)
	for _, line := range diagnostics {
		rest, ok := strings.CutPrefix(line, "Cannot adopt OID in ")
		if !ok {
			rest, ok = strings.CutPrefix(line, "Cannot resolve OID in ")
		}
		if !ok {
			continue
		}
		module, rest, ok := strings.Cut(rest, ": ")
		if !ok {
			continue
		}
		name, _, ok := strings.Cut(rest, " ::= ")
		if ok {
			unresolved[definition{module, name}] = true
		}
	}
	if len(unresolved) > 0 {
		for _, node := range nodes {
			delete(unresolved, definition{node.Module, node.Name})
		}
	}
	return len(unresolved)
}
