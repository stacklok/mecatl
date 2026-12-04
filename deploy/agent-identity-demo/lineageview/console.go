package main

import (
	"cmp"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	ib "github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/lineage"
)

// sessionInfo is what the console pages say about one broker session.
type sessionInfo struct {
	ID, HostSessionID, Name, Kind, Opened string
	OwnerID, OwnerIss, UserID             string
	NoGrant                               bool
}

// Session kinds, as the pages name them.
const (
	kindInteractive = "Interactive"
	kindScheduled   = "Scheduled run"
	kindSetup       = "Schedule setup"
)

// scheduledHost matches the host session of a scheduled run:
// sched--<schedule name>-<date>-<time>-<suffix>.
var scheduledHost = regexp.MustCompile(`^sched--(.+)-\d{8}-\d{6}-[0-9a-f]+$`)

// sessionInfoOf describes each broker session the successful opens in recs
// name. recs are newest first; a later open fills what an earlier one did not
// know.
func sessionInfoOf(recs []*record) map[string]*sessionInfo {
	out := map[string]*sessionInfo{}
	for _, r := range slices.Backward(recs) {
		if r.Type != ib.TypeSessionOpen || r.Outcome != string(ib.OutcomeSuccess) || r.d.SessionID == "" {
			continue
		}
		si, ok := out[r.d.SessionID]
		if !ok {
			si = &sessionInfo{ID: r.d.SessionID, Opened: r.LoggedAt.UTC().Format("15:04:05")}
			out[r.d.SessionID] = si
			host := r.d.HostSessionID
			si.HostSessionID = host
			switch {
			case strings.HasPrefix(host, "setup_"):
				si.Kind, si.Name = kindSetup, "Schedule setup"
			case r.d.Schedule != nil || strings.HasPrefix(r.d.Kind, "schedule"):
				si.Kind, si.Name = kindScheduled, host
				if m := scheduledHost.FindStringSubmatch(host); m != nil {
					si.Name = m[1]
				}
				si.NoGrant = r.d.Kind == string(ib.OpenScheduleNoGrant)
			default:
				si.Kind, si.Name = kindInteractive, cmp.Or(r.Subjects[ib.SubjectUserClientID], short(host, 16), "Interactive")
			}
		}
		si.OwnerID = cmp.Or(si.OwnerID, r.Subjects[ib.SubjectOwnerID])
		si.OwnerIss = cmp.Or(si.OwnerIss, r.Subjects[ib.SubjectOwnerIssuer])
		si.UserID = cmp.Or(si.UserID, r.Subjects[ib.SubjectUserID])
	}
	return out
}

// short shortens an opaque identifier for a table cell.
func short(id string, n int) string {
	if i := strings.LastIndex(id, "/"); i >= 0 {
		id = id[i+1:]
	}
	if len(id) <= n {
		return id
	}
	return id[:n] + "…"
}

// issuerName is the first label of an issuer's host, such as "dex".
func issuerName(iss string) string {
	u, err := url.Parse(iss)
	if err != nil || u.Hostname() == "" {
		return iss
	}
	h := u.Hostname()
	if i := strings.IndexByte(h, '.'); i > 0 {
		h = h[:i]
	}
	return h
}

// filters are the calls list's query parameters.
type filters struct {
	Session, Agent, Tool, Decision, Q, Call string
	// View is viewFlat for the flat list, "" for calls grouped by session
	// and agent run. Listings shows tool listings as calls in the grouped
	// view.
	View     string
	Listings bool
}

// viewFlat is the View of the flat calls list.
const viewFlat = "flat"

func filtersOf(q url.Values) filters {
	f := filters{
		Session: q.Get("session"), Agent: q.Get("agent"), Tool: q.Get("tool"),
		Decision: q.Get("decision"), Q: strings.TrimSpace(q.Get("q")), Call: q.Get("call"),
		Listings: q.Get("listings") == "1",
	}
	if q.Get("view") == viewFlat {
		f.View = viewFlat
	}
	return f
}

// url is the calls list with f's filters.
func (f filters) url() string {
	q := url.Values{}
	listings := ""
	if f.Listings {
		listings = "1"
	}
	for k, v := range map[string]string{"session": f.Session, "agent": f.Agent, "tool": f.Tool, "decision": f.Decision, "q": f.Q, "call": f.Call, "view": f.View, "listings": listings} {
		if v != "" {
			q.Set(k, v)
		}
	}
	if len(q) == 0 {
		return "/"
	}
	return "/?" + q.Encode()
}

// with returns f changed by set, with no call selected.
func (f filters) with(set func(*filters)) filters {
	f.Call = ""
	set(&f)
	return f
}

type chip struct{ Name, Value, ClearURL string }

type menuItem struct {
	Label, URL string
	On         bool
}

type hidden struct{ Name, Value string }

// callRow is one call in the calls list: an operation, by its latest
// decision.
type callRow struct {
	Op, Tool, Agent, AgentNote, User, UserFrom, At string
	Decision, DecisionClass, Outcome, OutcomeClass string
	URL, ToolURL, AgentURL                         string
	Selected                                       bool

	// row is the call's latest decision.
	row *row
}

type callsPage struct {
	header
	Rows          []callRow
	Total         int
	Chips         []chip
	Decision      string
	DecisionItems []menuItem
	Q             string
	Hidden        []hidden
	Sheet         *trailPage
	SheetErr      string
	CloseURL      string
	// Grouped shows Groups rather than Rows.
	Grouped                       bool
	Groups                        []sessionGroup
	Listings                      bool
	GroupedURL, FlatURL, ListsURL string
}

// decisionLabel is the badge label and class of a decision's outcome.
func decisionLabel(o string) (string, string) {
	switch o {
	case string(ib.OutcomeSuccess):
		return "Allowed", clsSuccess
	case string(ib.OutcomeDenied):
		return "Denied", clsDestructive
	case "":
		return "None", clsMuted
	}
	return titleCase(o), clsWarning
}

// outcomeLabel is the badge label and class of a call's result.
func outcomeLabel(o string) (string, string) {
	switch o {
	case "":
		return "—", ""
	case string(ib.OutcomeSuccess):
		return "Success", clsSuccess
	}
	return titleCase(o), clsDestructive
}

func titleCase(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + strings.ReplaceAll(s[1:], "_", " ")
}

// methodToolsList is the MCP method that lists a server's tools.
const methodToolsList = "tools/list"

// toolLabel names the call of decision r.
func toolLabel(r *row) string {
	if r.Tool != "" {
		return r.Tool
	}
	if r.rec.Target["method"] == methodToolsList && r.Server != "" {
		return "Listed " + r.Server + " tools"
	}
	if m := r.rec.Target["method"]; m != "" && r.Server != "" {
		return r.Server + " · " + m
	}
	return cmp.Or(r.Server, r.OperationID)
}

// agentNote says where an agent sits: the helper of its parent, or the kind
// of session it is the main agent of.
func (v *view) agentNote(agent, session string) string {
	if p := v.parentByAgent[agent]; p != "" {
		return "helper of " + cmp.Or(v.defByAgent[p], short(p, 12))
	}
	if si := v.sessionByID[session]; si != nil {
		return strings.ToLower(si.Kind)
	}
	return ""
}

// resultOf is the result of operation op: its latest outcome report, or
// else the gateway's record of it.
func (v *view) resultOf(op string) string {
	var gw string
	for _, r := range slices.Backward(v.byOp[op]) {
		switch r.Type {
		case ib.TypeToolOutcome:
			return r.Outcome
		case typeGatewayToolCall:
			gw = cmp.Or(gw, r.Outcome)
		}
	}
	return gw
}

// callRows lists each operation by its latest decision, newest first.
func (v *view) callRows(f filters) (rows []callRow, total int) {
	seen := map[string]bool{}
	for i := range v.rows {
		r := &v.rows[i]
		if r.Type != typeDecision || r.OperationID == "" || seen[r.OperationID] {
			continue
		}
		seen[r.OperationID] = true
		total++
		cr := v.callRow(r, f)
		switch {
		case f.Session != "" && r.SessionID != f.Session,
			f.Agent != "" && r.AgentSPIFFEID != f.Agent,
			f.Tool != "" && cr.Tool != f.Tool,
			f.Decision != "" && r.Outcome != f.Decision,
			f.Q != "" && !strings.Contains(strings.ToLower(strings.Join([]string{cr.Tool, cr.Agent, cr.User, r.UserID, r.OwnerID, r.OperationID, r.AgentSPIFFEID, r.SessionID}, " ")), strings.ToLower(f.Q)):
			continue
		}
		rows = append(rows, cr)
	}
	return rows, total
}

func (v *view) callRow(r *row, f filters) callRow {
	cr := callRow{row: r, Op: r.OperationID, Tool: toolLabel(r), Agent: who(r), AgentNote: v.agentNote(r.AgentSPIFFEID, r.SessionID), At: clock(r)}
	cr.User = short(cmp.Or(r.OwnerID, r.UserID, "unknown"), 14)
	cr.UserFrom = issuerName(r.rec.Subjects[ib.SubjectOwnerIssuer])
	cr.Decision, cr.DecisionClass = decisionLabel(r.Outcome)
	cr.Outcome, cr.OutcomeClass = outcomeLabel(v.resultOf(r.OperationID))
	sel := f
	sel.Call = r.OperationID
	cr.URL, cr.Selected = sel.url(), f.Call == r.OperationID
	cr.ToolURL = f.with(func(g *filters) { g.Tool = cr.Tool }).url()
	cr.AgentURL = f.with(func(g *filters) { g.Agent = r.AgentSPIFFEID }).url()
	return cr
}

func (s *server) calls(w http.ResponseWriter, r *http.Request) {
	f := filtersOf(r.URL.Query())
	s.st.mu.Lock()
	defer s.st.mu.Unlock()
	v := s.st.current()
	p := callsPage{header: s.headerOf(r, ""), Q: f.Q, Decision: f.Decision}
	p.Tab, p.PageTitle = "calls", "Calls"
	p.Rows, p.Total = v.callRows(f)
	if f.Session != "" {
		name := f.Session
		if si := v.sessionByID[f.Session]; si != nil {
			name = si.Name
		}
		p.Chips = append(p.Chips, chip{"Session", name, f.with(func(g *filters) { g.Session = "" }).url()})
	}
	if f.Agent != "" {
		p.Chips = append(p.Chips, chip{"Agent", cmp.Or(v.defByAgent[f.Agent], short(f.Agent, 14)), f.with(func(g *filters) { g.Agent = "" }).url()})
	}
	if f.Tool != "" {
		p.Chips = append(p.Chips, chip{"Tool", f.Tool, f.with(func(g *filters) { g.Tool = "" }).url()})
	}
	for _, d := range []struct{ label, value string }{{"Any", ""}, {"Allowed", string(ib.OutcomeSuccess)}, {"Denied", string(ib.OutcomeDenied)}} {
		p.DecisionItems = append(p.DecisionItems, menuItem{d.label, f.with(func(g *filters) { g.Decision = d.value }).url(), f.Decision == d.value})
	}
	if f.Decision != "" {
		p.Decision, _ = decisionLabel(f.Decision)
	}
	listings := ""
	if f.Listings {
		listings = "1"
	}
	for k, val := range map[string]string{"session": f.Session, "agent": f.Agent, "tool": f.Tool, "decision": f.Decision, "view": f.View, "listings": listings} {
		if val != "" {
			p.Hidden = append(p.Hidden, hidden{k, val})
		}
	}
	slices.SortFunc(p.Hidden, func(a, b hidden) int { return strings.Compare(a.Name, b.Name) })
	p.Grouped, p.Listings = f.View != viewFlat, f.Listings
	p.GroupedURL = f.with(func(g *filters) { g.View = "" }).url()
	p.FlatURL = f.with(func(g *filters) { g.View = viewFlat }).url()
	p.ListsURL = f.with(func(g *filters) { g.Listings = !g.Listings }).url()
	if p.Grouped {
		p.Groups = v.groups(p.Rows, f)
	}
	if f.Call != "" {
		p.CloseURL = f.with(func(*filters) {}).url()
		sheet, err := s.st.trailPage(lineage.Start{OperationID: f.Call})
		if err != nil {
			p.SheetErr = err.Error()
		} else {
			p.Sheet = sheet
		}
	}
	render(w, http.StatusOK, "calls.html", p)
}

type sessionListRow struct {
	sessionInfo
	Owner, OwnerFrom string
	Agents, Calls    int
	URL              string
}

type sessionsPage struct {
	header
	Rows []sessionListRow
}

func (s *server) sessionsList(w http.ResponseWriter, r *http.Request) {
	s.st.mu.Lock()
	defer s.st.mu.Unlock()
	v := s.st.current()
	agents, calls := map[string]map[string]bool{}, map[string]map[string]bool{}
	for _, r := range v.rows {
		add := func(m map[string]map[string]bool, k string) {
			if m[r.SessionID] == nil {
				m[r.SessionID] = map[string]bool{}
			}
			m[r.SessionID][k] = true
		}
		if r.Type == ib.TypeInstanceRegistered && r.AgentSPIFFEID != "" {
			add(agents, r.AgentSPIFFEID)
		}
		if r.Type == typeDecision && r.OperationID != "" {
			add(calls, r.OperationID)
		}
	}
	p := sessionsPage{header: s.headerOf(r, "")}
	p.Tab, p.PageTitle = "sessions", "Sessions"
	for _, sr := range v.sessions {
		si := v.sessionByID[sr.SessionID]
		if si == nil {
			si = &sessionInfo{ID: sr.SessionID, Name: sr.SessionID}
		}
		p.Rows = append(p.Rows, sessionListRow{
			sessionInfo: *si, Owner: short(cmp.Or(si.OwnerID, si.UserID, "unknown"), 14), OwnerFrom: issuerName(si.OwnerIss),
			Agents: len(agents[sr.SessionID]), Calls: len(calls[sr.SessionID]),
			URL: filters{Session: sr.SessionID}.url(),
		})
	}
	render(w, http.StatusOK, "sessions.html", p)
}

type agentListRow struct {
	Name, ID, Parent, Session, SessionKind, Registered, URL string
	Calls                                                   int
}

type agentsPage struct {
	header
	Rows []agentListRow
}

func (s *server) agentsList(w http.ResponseWriter, r *http.Request) {
	s.st.mu.Lock()
	defer s.st.mu.Unlock()
	v := s.st.current()
	calls := map[string]map[string]bool{}
	for _, r := range v.rows {
		if r.Type == typeDecision && r.OperationID != "" && r.AgentSPIFFEID != "" {
			if calls[r.AgentSPIFFEID] == nil {
				calls[r.AgentSPIFFEID] = map[string]bool{}
			}
			calls[r.AgentSPIFFEID][r.OperationID] = true
		}
	}
	p := agentsPage{header: s.headerOf(r, "")}
	p.Tab, p.PageTitle = "agents", "Agents"
	seen := map[string]bool{}
	for _, r := range v.rows {
		if r.Type != ib.TypeInstanceRegistered || r.Outcome != string(ib.OutcomeSuccess) || r.AgentSPIFFEID == "" || seen[r.AgentSPIFFEID] {
			continue
		}
		seen[r.AgentSPIFFEID] = true
		a := agentListRow{
			Name: cmp.Or(r.Definition, "agent"), ID: short(r.AgentSPIFFEID, 40), Registered: clock(&r),
			Calls: len(calls[r.AgentSPIFFEID]), URL: filters{Agent: r.AgentSPIFFEID}.url(),
		}
		if pa := v.parentByAgent[r.AgentSPIFFEID]; pa != "" {
			a.Parent = cmp.Or(v.defByAgent[pa], short(pa, 14))
		}
		a.Session = r.SessionID
		if si := v.sessionByID[r.SessionID]; si != nil {
			a.Session, a.SessionKind = si.Name, si.Kind
		}
		p.Rows = append(p.Rows, a)
	}
	render(w, http.StatusOK, "agents.html", p)
}
