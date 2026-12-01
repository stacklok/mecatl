// Command check reports the mecatl-idbroker profile's gateway flow from what
// `task mecak8s-idbroker:check` fetched: the tokens the gateway fixture's
// provider issued (/test/issued), the calls its backend received
// (/test/calls), and the audit events in the mecak8s log. It prints only the
// last six characters of a token. An empty input file means the fetch
// failed; its section says so.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"
)

type issuedToken struct {
	Username    string `json:"username"`
	AccessToken string `json:"access_token"`
}

type toolCall struct {
	Authorization string `json:"authorization"`
	Tool          string `json:"tool"`
}

// auditEvent is the part of a toolhive-core audit log line the report reads.
type auditEvent struct {
	AuditID  string            `json:"audit_id"`
	Type     string            `json:"type"`
	LoggedAt time.Time         `json:"logged_at"`
	Outcome  string            `json:"outcome"`
	Subjects map[string]string `json:"subjects"`
	Data     struct {
		Reason       string `json:"reason"`
		GatewayToken *struct {
			JTI string `json:"jti"`
		} `json:"gateway_token"`
	} `json:"data"`
	Delegation *struct {
		Chain []struct {
			Sub string `json:"sub"`
		} `json:"chain"`
	} `json:"delegation"`
}

const (
	typeSessionOpen = "mecatl_session_open"
	typeIDJAG       = "mecatl_id_jag"
	typeDecision    = "mecatl_tool_decision"
	typeToolCall    = "mcp_tool_call"
)

func main() {
	issued := flag.String("issued", "", "file holding the provider's /test/issued response")
	calls := flag.String("calls", "", "file holding the backend's /test/calls response")
	logs := flag.String("log", "", "file holding the mecak8s log")
	flag.Parse()
	if *issued == "" || *calls == "" || *logs == "" {
		fmt.Fprintln(os.Stderr, "usage: check -issued FILE -calls FILE -log FILE")
		os.Exit(2)
	}
	read := func(path string) []byte {
		b, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return b
	}
	report(os.Stdout, read(*issued), read(*calls), read(*logs))
}

func report(w io.Writer, issuedJSON, callsJSON, logText []byte) {
	var issued []issuedToken
	fmt.Fprintln(w, "Provider tokens issued (/test/issued):")
	if err := decode(issuedJSON, &issued); err != nil {
		fmt.Fprintf(w, "  unavailable: %v\n", err)
	} else if len(issued) == 0 {
		fmt.Fprintln(w, "  none")
	}
	for _, i := range issued {
		fmt.Fprintf(w, "  %-20s %s\n", i.Username, tail(i.AccessToken))
	}

	var calls []toolCall
	fmt.Fprintln(w, "\nBackend calls (/test/calls):")
	callsErr := decode(callsJSON, &calls)
	if callsErr != nil {
		fmt.Fprintf(w, "  unavailable: %v\n", callsErr)
	} else if len(calls) == 0 {
		fmt.Fprintln(w, "  none")
	}
	for _, c := range calls {
		fmt.Fprintf(w, "  %-20s %s\n", c.Tool, tail(bearer(c.Authorization)))
	}
	if len(calls) > 0 {
		latest := bearer(calls[len(calls)-1].Authorization)
		owner := ""
		for _, i := range issued {
			if latest != "" && i.AccessToken == latest {
				owner = i.Username
			}
		}
		if owner != "" {
			fmt.Fprintf(w, "Latest call's bearer: MATCH, issued to %s\n", owner)
		} else {
			fmt.Fprintln(w, "Latest call's bearer: NO MATCH, not a token the provider issued")
		}
	}

	events := auditEvents(logText)
	fmt.Fprintln(w, "\nAudit events (mecak8s log):")
	if len(events) == 0 {
		fmt.Fprintln(w, "  none (the log starts at the pod's last restart)")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  TIME\tTYPE\tOUTCOME\tREASON\tOWNER/USER\tACTOR\tGATEWAY JTI")
	var decisionJTI, callJTI string
	for _, e := range events {
		jti := e.Subjects["gateway_token_jti"]
		if e.Data.GatewayToken != nil {
			jti = e.Data.GatewayToken.JTI
		}
		switch {
		case e.Type == typeDecision && e.Outcome == "success" && jti != "":
			decisionJTI = jti
		case e.Type == typeToolCall && jti != "":
			callJTI = jti
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\t%s\t%s\n", e.LoggedAt.UTC().Format("01-02 15:04:05"), e.Type, e.Outcome,
			dash(e.Data.Reason), dash(first(e.Subjects["owner_id"], e.Subjects["user_id"])), dash(actor(e)), dash(jti))
	}
	tw.Flush()
	switch {
	case decisionJTI == "" || callJTI == "":
		fmt.Fprintln(w, "Gateway token: no successful decision and gateway call to compare")
	case decisionJTI == callJTI:
		fmt.Fprintf(w, "Gateway token: MATCH, the latest successful decision's jti %s is the latest mcp_tool_call's\n", decisionJTI)
	default:
		fmt.Fprintf(w, "Gateway token: NO MATCH, latest successful decision %s, latest mcp_tool_call %s\n", decisionJTI, callJTI)
	}
}

// decode decodes a fetched JSON array; empty input is a failed fetch.
func decode(b []byte, into any) error {
	if len(strings.TrimSpace(string(b))) == 0 {
		return fmt.Errorf("not fetched")
	}
	return json.Unmarshal(b, into)
}

// auditEvents returns the log's audit events of the reported types, in log
// order. Other lines, JSON or not, are skipped.
func auditEvents(logText []byte) []auditEvent {
	var events []auditEvent
	for line := range strings.Lines(string(logText)) {
		var e auditEvent
		if json.Unmarshal([]byte(line), &e) != nil || e.AuditID == "" {
			continue
		}
		switch e.Type {
		case typeSessionOpen, typeIDJAG, typeDecision, typeToolCall:
			events = append(events, e)
		}
	}
	return events
}

// actor is the agent the event names: the broker's agent_actor_id subject,
// or the gateway event's acting party, the first in its delegation chain.
func actor(e auditEvent) string {
	if a := e.Subjects["agent_actor_id"]; a != "" {
		return a
	}
	if e.Delegation != nil && len(e.Delegation.Chain) > 0 {
		return e.Delegation.Chain[0].Sub
	}
	return ""
}

func bearer(authorization string) string {
	scheme, token, ok := strings.Cut(authorization, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return token
}

// tail returns a token's last six characters, never the whole token.
func tail(token string) string {
	if token == "" {
		return "(no bearer)"
	}
	if len(token) <= 6 {
		return "(short token)"
	}
	return "…" + token[len(token)-6:]
}

func first(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
