package main

import (
	"cmp"
	"slices"
	"strings"
	"time"

	ib "github.com/stacklok/mecatl/internal/identitybroker"
)

// atOnce is how close two calls of one run must be decided to count as
// made at once. No record names the model step a call came from, so the
// grouped view guesses from timing.
const atOnce = 100 * time.Millisecond

// sessionGroup is one session in the grouped calls view.
type sessionGroup struct {
	Name, Kind, KindClass, ID, Opened string
	Owner, OwnerFrom                  string
	Calls, Agents                     int
	Runs                              []runGroup
	Open                              bool
}

// runGroup is one agent run's calls, oldest first, made-at-once calls
// together.
type runGroup struct {
	Agent, Parent, Run, RunShort string
	Calls                        int
	Steps                        [][]groupedCall
	// Listings says when the run listed which server's tools, when the view
	// folds tool listings into one line.
	Listings string
}

// groupedCall is a call row with what tells it apart from its run's other
// calls to the same tool.
type groupedCall struct {
	callRow
	Args, ArgsNote, ArgsClass string
}

// groups lays rows out by session, newest first, then by agent run: each
// session's main agent first, then its helpers. With no filter, a session
// or agent with no calls still shows.
func (v *view) groups(rows []callRow, f filters) []sessionGroup {
	filtered := f.Session != "" || f.Agent != "" || f.Tool != "" || f.Decision != "" || f.Q != ""
	bySession := map[string][]callRow{}
	for _, r := range rows {
		bySession[r.row.SessionID] = append(bySession[r.row.SessionID], r)
	}
	var ids []string
	for _, s := range v.sessions {
		ids = append(ids, s.SessionID)
	}
	for sid := range bySession {
		if !slices.Contains(ids, sid) {
			ids = append(ids, sid)
		}
	}
	var out []sessionGroup
	for _, sid := range ids {
		cs := bySession[sid]
		if len(cs) == 0 && filtered {
			continue
		}
		g := sessionGroup{ID: sid, Name: cmp.Or(sid, "No session"), Kind: "Unknown", KindClass: clsMuted}
		if si := v.sessionByID[sid]; si != nil {
			g.Name, g.Kind, g.Opened = si.Name, si.Kind, si.Opened
			g.Owner, g.OwnerFrom = short(cmp.Or(si.OwnerID, si.UserID, "unknown"), 14), issuerName(si.OwnerIss)
			g.KindClass = map[string]string{kindInteractive: clsSecondary, kindScheduled: clsInfo, kindSetup: clsMuted}[si.Kind]
		}
		g.Runs = v.runsOf(sid, cs, f, filtered)
		for _, r := range g.Runs {
			g.Calls += r.Calls
		}
		g.Agents = len(v.agentsIn(sid, cs, filtered))
		g.Open = g.Calls > 0 || slices.ContainsFunc(cs, func(c callRow) bool { return c.Selected })
		out = append(out, g)
	}
	return out
}

// agentsIn is the agents of session sid: those registered in it, unless a
// filter is set, and those that made calls in cs.
func (v *view) agentsIn(sid string, cs []callRow, filtered bool) []string {
	var out []string
	if !filtered {
		for _, r := range v.rows {
			if r.Type == ib.TypeInstanceRegistered && r.SessionID == sid && r.AgentSPIFFEID != "" && !slices.Contains(out, r.AgentSPIFFEID) {
				out = append(out, r.AgentSPIFFEID)
			}
		}
	}
	for _, c := range cs {
		if !slices.Contains(out, c.row.AgentSPIFFEID) {
			out = append(out, c.row.AgentSPIFFEID)
		}
	}
	return out
}

func (v *view) runsOf(sid string, cs []callRow, f filters, filtered bool) []runGroup {
	type key struct{ agent, run string }
	byRun := map[key][]callRow{}
	var keys []key
	for _, c := range slices.Backward(cs) { // oldest first
		k := key{c.row.AgentSPIFFEID, c.row.Run}
		if _, ok := byRun[k]; !ok {
			keys = append(keys, k)
		}
		byRun[k] = append(byRun[k], c)
	}
	for _, a := range v.agentsIn(sid, cs, filtered) {
		if !slices.ContainsFunc(keys, func(k key) bool { return k.agent == a }) {
			keys = append(keys, key{agent: a})
		}
	}
	// Main agents before helpers; otherwise by first call.
	slices.SortStableFunc(keys, func(a, b key) int {
		return cmp.Compare(boolInt(v.parentByAgent[a.agent] != ""), boolInt(v.parentByAgent[b.agent] != ""))
	})
	out := make([]runGroup, 0, len(keys))
	for _, k := range keys {
		rg := runGroup{Agent: cmp.Or(v.defByAgent[k.agent], short(k.agent, 14), "agent"), Run: k.run}
		if p := v.parentByAgent[k.agent]; p != "" {
			rg.Parent = cmp.Or(v.defByAgent[p], short(p, 14))
		}
		rg.RunShort = rg.Run[max(0, len(rg.Run)-8):]
		var calls []callRow
		var listed []string
		for _, c := range byRun[k] {
			if !f.Listings && c.row.rec.Target["method"] == methodToolsList {
				listed = append(listed, c.Tool+" at "+c.At)
				continue
			}
			calls = append(calls, c)
		}
		rg.Listings = strings.Join(listed, ", ")
		rg.Calls = len(calls)
		rg.Steps = stepsOf(calls)
		out = append(out, rg)
	}
	return out
}

// stepsOf joins calls, oldest first, decided within atOnce of the previous
// one, and notes whether calls to the same tool had different arguments.
func stepsOf(calls []callRow) [][]groupedCall {
	args := map[string]map[string]bool{}
	for _, c := range calls {
		if args[c.Tool] == nil {
			args[c.Tool] = map[string]bool{}
		}
		args[c.Tool][c.row.rec.d.ArgumentsSHA256] = true
	}
	count := map[string]int{}
	for _, c := range calls {
		count[c.Tool]++
	}
	var steps [][]groupedCall
	var last time.Time
	for _, c := range calls {
		gc := groupedCall{callRow: c}
		if a := c.row.rec.d.ArgumentsSHA256; a != "" {
			gc.Args = a[:min(8, len(a))]
		}
		if count[c.Tool] > 1 {
			gc.ArgsNote, gc.ArgsClass = "different arguments", clsInfo
			if len(args[c.Tool]) == 1 {
				gc.ArgsNote, gc.ArgsClass = "same arguments", clsWarning
			}
		}
		at := c.row.rec.LoggedAt
		if n := len(steps); n > 0 && at.Sub(last) <= atOnce {
			steps[n-1] = append(steps[n-1], gc)
		} else {
			steps = append(steps, []groupedCall{gc})
		}
		last = at
	}
	return steps
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
