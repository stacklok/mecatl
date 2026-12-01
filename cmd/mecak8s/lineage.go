package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/stacklok/mecatl/internal/auditlineage"
	"github.com/stacklok/mecatl/internal/flaghelp"
)

// lineageCommand is the subcommand that walks audit records.
const lineageCommand = "lineage"

// runLineage is `mecak8s lineage`: it reads audit records, one JSON event
// per line, from the files args name or from standard input, and writes the
// trail from the start its flags name as JSON. It only reads: it starts no
// server and reaches no broker. It returns the exit status: 0 when it wrote
// a trail, complete or not; 1 when it could not read the records or start
// the walk; 2 for a usage error.
func runLineage(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mecak8s "+lineageCommand, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var start auditlineage.Start
	fs.StringVar(&start.Record, "record", "", "Start from the event with this `AUDIT_ID`: a gateway event, or a broker ID-JAG, decision, dispatch, outcome, registration, or delegation record")
	fs.StringVar(&start.GatewayTokenJTI, "gateway-token-jti", "", "Start from the decision that issued the gateway token with this `JTI`")
	fs.StringVar(&start.OperationID, "operation-id", "", "Start from the latest decision of the call with this `OPERATION_ID`")
	fs.StringVar(&start.Agent, "agent", "", "Start from the latest registration of the agent with this `SPIFFE_ID`, such as a gateway event's act.sub; finds its creation ancestry only")
	fs.Usage = func() {
		_, _ = fmt.Fprint(fs.Output(), `Usage: mecak8s lineage (--record | --gateway-token-jti | --operation-id | --agent) VALUE [FILE...]

Reads audit records, one JSON event per line, from each FILE, or from standard
input when there is none or FILE is -, and writes as JSON the trail from one
start: the delegation chain and creation ancestry of the agent that acted, up
to the root or a stand-in mark, and the session and its user. A chain that
cannot be followed is reported as incomplete, with where and why it stopped.

`)
		flaghelp.PrintDefaults(fs.Output(), fs)
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	// Check the start before reading, which can wait on standard input.
	if err := start.Validate(); err != nil {
		_, _ = fmt.Fprintf(stderr, "mecak8s lineage: %v: pass one of --record, --gateway-token-jti, --operation-id, or --agent\n", err)
		return 2
	}
	x := auditlineage.NewIndex()
	files := fs.Args()
	if len(files) == 0 {
		files = []string{"-"}
	}
	for _, name := range files {
		if err := readAudit(x, name, stdin); err != nil {
			_, _ = fmt.Fprintf(stderr, "mecak8s lineage: %v\n", err)
			return 1
		}
	}
	trail, err := x.Trace(start)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "mecak8s lineage: %v (read %d records)\n", err, x.Len())
		return 1
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(trail); err != nil {
		_, _ = fmt.Fprintf(stderr, "mecak8s lineage: %v\n", err)
		return 1
	}
	return 0
}

// readAudit adds the records in file name, or in stdin for "-", to x.
func readAudit(x *auditlineage.Index, name string, stdin io.Reader) error {
	if name == "-" {
		if err := x.Read(stdin); err != nil {
			return fmt.Errorf("standard input: %w", err)
		}
		return nil
	}
	f, err := os.Open(name) // #nosec G304 -- the operator names the audit files to read.
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := x.Read(f); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}
