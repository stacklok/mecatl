package customization

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
)

func TestDefaultTitleTemplateStateLabels(t *testing.T) {
	renderer, err := NewTitleRenderer(DefaultTitleTemplate())
	if err != nil {
		t.Fatalf("NewTitleRenderer() error = %v", err)
	}

	for _, tc := range []struct {
		state string
		want  string
	}{
		{"idle", "○ Ready"},
		{"connecting", "◌ Connecting"},
		{"thinking", "✦ Thinking"},
		{"running_tool", "⚙ Working"},
		{"awaiting_approval", "⚠ Approval needed"},
		{"completed", "✓ Complete"},
		{"failed", "✗ Failed"},
		{"cancelled", "■ Cancelled"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			got, err := renderer.Render(Input{
				Session:   Session{Title: "Session title"},
				MainAgent: MainAgent{State: tc.state},
			})
			if err != nil {
				t.Fatalf("Render() error = %v", err)
			}
			if want := tc.want + " · Session title · mecatui"; got != want {
				t.Fatalf("Render() = %q, want %q", got, want)
			}
		})
	}
}

func TestDefaultTitleTemplateOmitsUnknownStateSeparators(t *testing.T) {
	renderer, err := NewTitleRenderer(DefaultTitleTemplate())
	if err != nil {
		t.Fatalf("NewTitleRenderer() error = %v", err)
	}

	for _, state := range []string{"", "unknown"} {
		t.Run(state, func(t *testing.T) {
			got, err := renderer.Render(Input{
				Session:   Session{Title: "Session title", Handle: "sess-123"},
				MainAgent: MainAgent{State: state},
			})
			if err != nil {
				t.Fatalf("Render() error = %v", err)
			}
			if want := "Session title · mecatui"; got != want {
				t.Fatalf("Render() = %q, want %q", got, want)
			}
		})
	}
}

func TestDefaultTitleTemplateUntitledActiveSession(t *testing.T) {
	renderer, err := NewTitleRenderer(DefaultTitleTemplate())
	if err != nil {
		t.Fatalf("NewTitleRenderer() error = %v", err)
	}

	got, err := renderer.Render(Input{
		Session:   Session{Handle: "sess-123"},
		MainAgent: MainAgent{State: "thinking"},
	})
	if err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	if want := "✦ Thinking · mecatui"; got != want {
		t.Fatalf("Render() = %q, want %q", got, want)
	}

	got, err = renderer.Render(Input{})
	if err != nil {
		t.Fatalf("Render() without a session error = %v", err)
	}
	if want := "mecatui"; got != want {
		t.Fatalf("Render() without a session = %q, want %q", got, want)
	}
}

func TestDefaultTitleTemplateElidesWideSessionTitle(t *testing.T) {
	renderer, err := NewTitleRenderer(DefaultTitleTemplate())
	if err != nil {
		t.Fatalf("NewTitleRenderer() error = %v", err)
	}

	got, err := renderer.Render(Input{
		Session:   Session{Title: strings.Repeat("界", 30)},
		MainAgent: MainAgent{State: "thinking"},
	})
	if err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	const prefix = "✦ Thinking · "
	const suffix = " · mecatui"
	if !strings.HasPrefix(got, prefix) || !strings.HasSuffix(got, suffix) {
		t.Fatalf("Render() = %q, want title wrapped by %q and %q", got, prefix, suffix)
	}
	title := strings.TrimSuffix(strings.TrimPrefix(got, prefix), suffix)
	if width := ansi.StringWidth(title); width > 40 {
		t.Fatalf("visible title width = %d, want at most 40: %q", width, title)
	}
	if !strings.HasSuffix(title, "…") {
		t.Fatalf("elided title = %q, want ellipsis", title)
	}
}

func TestCanonicalStatus_Scenario3_UnknownContextDoesNotClaimZeroPressure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		footerCols int
		want       string
		delegation Delegation
		wantTeam   bool
	}{
		{name: "full", footerCols: 120, want: "ctx ?/200K"},
		{name: "compact", footerCols: 20, want: "ctx ?", delegation: Delegation{Team: LiveTeam{Working: 1, Total: 1}}, wantTeam: true},
		{name: "minimal", footerCols: 11, want: "ctx ?", delegation: Delegation{Team: LiveTeam{Working: 1, Total: 1}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			footer := stockFooter(t, Input{
				Context:    Context{Used: ContextAtom{Human: "?"}, Window: ContextAtom{Raw: 200_000, Human: "200K"}},
				Delegation: tc.delegation,
				Terminal:   Terminal{FooterAvailCols: tc.footerCols},
			})
			got := statusSurfaceText(footer)
			if !strings.Contains(got, tc.want) {
				t.Fatalf("footer = %q, want unknown context containing %q", got, tc.want)
			}
			if tc.wantTeam {
				if !strings.Contains(got, "⟳ 1/1") || strings.Contains(got, "working") {
					t.Fatalf("footer = %q, want compact team cue without the full team ratio", got)
				}
			} else if strings.Contains(got, "⟳") {
				t.Fatalf("footer = %q, retained compact delegation content instead of selecting minimal", got)
			}
			if strings.Contains(got, "ctx 0%") {
				t.Fatalf("footer = %q, fabricated zero pressure for unknown context", statusSurfaceText(footer))
			}
			for _, span := range footer.Spans {
				if span.Token == TokenSuccess || span.Token == TokenWarning {
					t.Fatalf("footer = %#v, assigns a pressure token to unknown context", footer)
				}
			}
		})
	}
}

func TestCanonicalStatus_Scenario3_EstimatedContextMarkedAtEveryWidth(t *testing.T) {
	for _, tc := range []struct {
		name       string
		footerCols int
	}{
		{name: "full", footerCols: 120},
		{name: "compact", footerCols: 20},
		{name: "minimal", footerCols: 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			estimated := stockFooter(t, Input{
				Context:  Context{Used: ContextAtom{Raw: 75_000, Human: "~75K"}, Window: ContextAtom{Raw: 100_000, Human: "100K"}, Percent: 75, Known: true, Estimated: true},
				Terminal: Terminal{FooterAvailCols: tc.footerCols},
			})
			if text := statusSurfaceText(estimated); !strings.Contains(text, "~75%") {
				t.Fatalf("estimated footer = %q, want visibly estimated percentage", text)
			}

			known := stockFooter(t, Input{
				Context:  Context{Used: ContextAtom{Raw: 90_000, Human: "90K"}, Window: ContextAtom{Raw: 100_000, Human: "100K"}, Percent: 90, Known: true},
				Terminal: Terminal{FooterAvailCols: tc.footerCols},
			})
			if text := statusSurfaceText(known); strings.Contains(text, "~90%") || !strings.Contains(text, "90%") {
				t.Fatalf("known footer = %q, want ordinary percentage", text)
			}
			if tc.name != "minimal" {
				for _, span := range known.Spans {
					if span.Token == TokenWarning {
						return
					}
				}
				t.Fatalf("known footer = %#v, want warning pressure token", known)
			}
		})
	}
}

func stockFooter(t *testing.T, input Input) Surface {
	t.Helper()
	source := NewDefaultSource(0)
	t.Cleanup(func() { _ = source.Close(context.Background()) })
	source.Submit(input)
	select {
	case <-source.Changed():
	case <-time.After(time.Second):
		t.Fatal("stock source did not publish")
	}
	return source.Latest().Footer
}

func TestDefaultStatusHeadersElideSessionTitleByVariant(t *testing.T) {
	const title = "界界界界界界界界界界界界界界界界界界界界"
	for _, tc := range []struct {
		name, suffix      string
		width, titleWidth int
	}{
		{name: "full", width: 80, titleWidth: 32, suffix: " · openai/gpt-5 (auto)"},
		{name: "compact", width: 55, titleWidth: 24, suffix: " · openai/gpt-5 (auto)"},
		{name: "minimal", width: 24, titleWidth: 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := NewDefaultSource(0)
			t.Cleanup(func() { _ = source.Close(context.Background()) })
			source.Submit(Input{
				Session:  Session{Title: title},
				Model:    Model{ProviderID: "openai", ProviderLabel: "openai/gpt-5", FriendlyName: "GPT-5"},
				Terminal: Terminal{HeaderAvailCols: tc.width},
			})
			select {
			case <-source.Changed():
			case <-time.After(time.Second):
				t.Fatal("source did not publish")
			}
			header := statusSurfaceText(source.Latest().Header)
			if !strings.HasPrefix(header, "mecatui · ") || !strings.HasSuffix(header, tc.suffix) {
				t.Fatalf("header = %q, want title between mecatui and %q", header, tc.suffix)
			}
			title := strings.TrimSuffix(strings.TrimPrefix(header, "mecatui · "), tc.suffix)
			if width := ansi.StringWidth(title); width > tc.titleWidth {
				t.Fatalf("title width = %d, want at most %d: %q", width, tc.titleWidth, title)
			}
			if !strings.HasSuffix(title, "…") {
				t.Fatalf("title = %q, want ellipsis", title)
			}
			if width := ansi.StringWidth(header); width > tc.width {
				t.Fatalf("header width = %d, want at most %d: %q", width, tc.width, header)
			}
		})
	}
}

func TestDefaultStatusHeaderEffortStatesAndNarrowTruncation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		session   Session
		model     Model
		availCols int
		want      string
	}{
		{
			name:      "active effort",
			session:   Session{Mode: "plan", ReasoningEffort: "high"},
			model:     Model{ProviderID: "anthropic", ID: "claude-opus-4", ProviderLabel: "anthropic/claude-opus-4"},
			availCols: 100,
			want:      "mecatui · anthropic/claude-opus-4 (high) · mode plan",
		},
		{
			name:      "auto effort",
			session:   Session{Mode: "default"},
			model:     Model{ProviderID: "openai", ID: "gpt-5", ProviderLabel: "openai/gpt-5"},
			availCols: 100,
			want:      "mecatui · openai/gpt-5 (auto) · mode default",
		},
		{
			name:      "stepped down to lower tier",
			session:   Session{Mode: "default", ReasoningEffort: "high", RequestedReasoningEffort: "xhigh"},
			model:     Model{ProviderID: "openai", ID: "gpt-5", ProviderLabel: "openai/gpt-5"},
			availCols: 100,
			want:      "mecatui · openai/gpt-5 (xhigh→high) · mode default",
		},
		{
			name:      "stepped down to auto",
			session:   Session{Mode: "default", ReasoningEffort: "", RequestedReasoningEffort: "xhigh"},
			model:     Model{ProviderID: "openai", ID: "gpt-5", ProviderLabel: "openai/gpt-5"},
			availCols: 100,
			want:      "mecatui · openai/gpt-5 (xhigh→auto) · mode default",
		},
		{
			name:      "compact elides long model while preserving effort",
			session:   Session{Title: "Auth work", Mode: "plan", ReasoningEffort: "high", RequestedReasoningEffort: "xhigh"},
			model:     Model{ProviderID: "openrouter", ID: "anthropic/claude-sonnet-4.5-20260101", ProviderLabel: "openrouter/anthropic/claude-sonnet-4.5-20260101"},
			availCols: 80,
			want:      "mecatui · Auth work · openrouter/anthropic/claude… (xhigh→high) · mode plan",
		},
		{
			name:      "narrow tier sheds mode while keeping title and tuple",
			session:   Session{Title: "Long session title here", Mode: "plan", ReasoningEffort: "high"},
			model:     Model{ProviderID: "openrouter", ID: "anthropic/claude-sonnet-4.5-20260101", ProviderLabel: "openrouter/anthropic/claude-sonnet-4.5-20260101"},
			availCols: 58,
			want:      "mecatui · Long session ti… · openrouter/anthropi… (high)",
		},
		{
			name:      "model-only narrow tier sheds title before dropping tuple",
			session:   Session{Title: "Auth work", Mode: "plan", ReasoningEffort: "high", RequestedReasoningEffort: "xhigh"},
			model:     Model{ProviderID: "openrouter", ID: "anthropic/claude-sonnet-4.5-20260101", ProviderLabel: "openrouter/anthropic/claude-sonnet-4.5-20260101"},
			availCols: 45,
			want:      "mecatui · openrouter/anthropi… (xhigh→high)",
		},
		{
			name:      "no-model titled header skips model-only narrow tier to keep minimal title",
			session:   Session{Title: "Very long session title without a resolved model"},
			model:     Model{},
			availCols: 24,
			want:      "mecatui · Very long s…",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := NewDefaultSource(0)
			t.Cleanup(func() { _ = source.Close(context.Background()) })
			source.Submit(Input{
				Session:  tc.session,
				Model:    tc.model,
				Terminal: Terminal{HeaderAvailCols: tc.availCols},
			})
			select {
			case <-source.Changed():
			case <-time.After(time.Second):
				t.Fatal("source did not publish")
			}
			got := statusSurfaceText(source.Latest().Header)
			if got != tc.want {
				t.Fatalf("header = %q, want %q", got, tc.want)
			}
			if w := ansi.StringWidth(got); w > tc.availCols {
				t.Fatalf("header width = %d, want <= %d: %q", w, tc.availCols, got)
			}
		})
	}
}

func TestCustomHeaderSuppressesShippedNarrowFallbacks(t *testing.T) {
	source := NewTemplateSource(TemplateSet{
		Header: SurfaceTemplates{
			Full:    `<header><text>very-long-custom-full-header-exceeding-narrow-budget</text></header>`,
			Compact: `<header><text>custom-compact-still-too-wide-for-45-cols-budget</text></header>`,
			Minimal: `<header><text>custom-min</text></header>`,
		},
	}, 0)
	t.Cleanup(func() { _ = source.Close(context.Background()) })
	source.Submit(Input{
		Session:  Session{Title: "Titled", ReasoningEffort: "high"},
		Model:    Model{ProviderLabel: "openai/gpt-5"},
		Terminal: Terminal{HeaderAvailCols: 45},
	})
	select {
	case <-source.Changed():
	case <-time.After(time.Second):
		t.Fatal("source did not publish")
	}
	if got := statusSurfaceText(source.Latest().Header); got != "custom-min" {
		t.Fatalf("custom header = %q, want custom-min (shipped narrow fallback must stay suppressed)", got)
	}
}

func TestCustomFullOnlyRetainsShippedNarrowFallbacks(t *testing.T) {
	source := NewTemplateSource(TemplateSet{
		Header: SurfaceTemplates{
			Full: `<header><text>very-long-custom-full-header-exceeding-narrow-budget-easily</text></header>`,
		},
	}, 0)
	t.Cleanup(func() { _ = source.Close(context.Background()) })
	source.Submit(Input{
		Session:  Session{Title: "Auth work", Mode: "plan", ReasoningEffort: "high", RequestedReasoningEffort: "xhigh"},
		Model:    Model{ProviderID: "openrouter", ID: "anthropic/claude-sonnet-4.5-20260101", ProviderLabel: "openrouter/anthropic/claude-sonnet-4.5-20260101"},
		Terminal: Terminal{HeaderAvailCols: 45},
	})
	select {
	case <-source.Changed():
	case <-time.After(time.Second):
		t.Fatal("source did not publish")
	}
	if got, want := statusSurfaceText(source.Latest().Header), "mecatui · openrouter/anthropi… (xhigh→high)"; got != want {
		t.Fatalf("custom full-only narrow fallback = %q, want %q", got, want)
	}
}

func renderHeaderWith(t *testing.T, given SurfaceTemplates, input Input) Surface {
	t.Helper()
	defaults := defaultTemplateSet()
	header := compileVariants(given, defaults.Header, defaultNarrowHeaderTemplates, defaultMinimalProfileFallbackTemplate)
	footer := compileVariants(SurfaceTemplates{}, defaults.Footer, nil, "")
	return renderTemplates(context.Background(), header, footer, input).Header
}

func TestNonDefaultProfileHeaderFallsBackPastMinimal(t *testing.T) {
	const longName = "very-long-production-profile-name-exceeding-twenty-characters-1"
	session := Session{Title: "Work item", Handle: "sess-1"}
	for _, tc := range []struct {
		name    string
		profile Profile
		session Session
		width   int
		want    string
	}{
		{name: "long name 22", profile: Profile{Mode: "named", Name: longName}, session: session, width: 22, want: "mecatui [very-long-p…]"},
		{name: "long name 30", profile: Profile{Mode: "named", Name: longName}, session: session, width: 30, want: "mecatui [very-long-p…]"},
		{name: "minimal wins over postMinimal when it fits", profile: Profile{Mode: "named", Name: longName}, session: Session{Title: "Long session title exceeding compact limit", Handle: "sess-1"}, width: 45, want: "mecatui [very-long-productio…] · Long sessio…"},
		{name: "custom 22", profile: Profile{Mode: "custom"}, session: session, width: 22, want: "mecatui [custom]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := statusSurfaceText(renderHeaderWith(t, SurfaceTemplates{}, Input{Profile: tc.profile, Session: tc.session, Terminal: Terminal{HeaderAvailCols: tc.width}}))
			if got != tc.want {
				t.Fatalf("header = %q, want %q", got, tc.want)
			}
			if w := ansi.StringWidth(got); w > tc.width {
				t.Fatalf("header width = %d, want <= %d: %q", w, tc.width, got)
			}
		})
	}

	// The real source publishes the fallback too.
	source := NewDefaultSource(0)
	t.Cleanup(func() { _ = source.Close(context.Background()) })
	source.Submit(Input{Profile: Profile{Mode: "named", Name: longName}, Session: session, Terminal: Terminal{HeaderAvailCols: 22}})
	waitStatusChange(t, source)
	if got, want := statusSurfaceText(source.Latest().Header), "mecatui [very-long-p…]"; got != want {
		t.Fatalf("published header = %q, want %q", got, want)
	}

	// Below the fallback's own width nothing is published.
	if s := renderHeaderWith(t, SurfaceTemplates{}, Input{Profile: Profile{Mode: "named", Name: longName}, Session: session, Terminal: Terminal{HeaderAvailCols: 21}}); s.Present {
		t.Fatalf("width 21 header = %q, want none", statusSurfaceText(s))
	}
}

func TestDefaultProfileHeaderUnchangedByProfileFallback(t *testing.T) {
	session := Session{Title: "Work item", Handle: "sess-1"}
	for _, width := range []int{10, 18, 19, 21, 22, 30, 44} {
		zero := renderHeaderWith(t, SurfaceTemplates{}, Input{Session: session, Terminal: Terminal{HeaderAvailCols: width}})
		def := renderHeaderWith(t, SurfaceTemplates{}, Input{Profile: Profile{Mode: "default", ConfigDir: "/cfg"}, Session: session, Terminal: Terminal{HeaderAvailCols: width}})
		if zero.Present != def.Present || statusSurfaceText(zero) != statusSurfaceText(def) {
			t.Fatalf("width %d: default %q (present=%v) != zero %q (present=%v)", width, statusSurfaceText(def), def.Present, statusSurfaceText(zero), zero.Present)
		}
		if strings.Contains(statusSurfaceText(def), "[") {
			t.Fatalf("width %d: default header has badge: %q", width, statusSurfaceText(def))
		}
	}
	// Base Minimal ("mecatui · Work item") needs 19 cells; below that the default header is absent.
	if s := renderHeaderWith(t, SurfaceTemplates{}, Input{Session: session, Terminal: Terminal{HeaderAvailCols: 18}}); s.Present {
		t.Fatalf("width 18 default header = %q, want none", statusSurfaceText(s))
	}
}

func TestCustomMinimalSuppressesShippedProfileFallback(t *testing.T) {
	custom := SurfaceTemplates{Minimal: `<header><text>custom-minimal-wider-than-22-cells</text></header>`}
	for _, profile := range []Profile{{Mode: "named", Name: "work"}, {Mode: "custom"}} {
		s := renderHeaderWith(t, custom, Input{Profile: profile, Session: Session{Title: "Work item"}, Terminal: Terminal{HeaderAvailCols: 22}})
		if s.Present {
			t.Fatalf("profile %q header = %q, want none (custom Minimal must suppress shipped fallback)", profile.Mode, statusSurfaceText(s))
		}
	}
}

func TestEffortLabelAvailableToTitleRenderer(t *testing.T) {
	renderer, err := NewTitleRenderer(`{{.Model.ProviderLabel}} ({{effortLabel .Session}})`)
	if err != nil {
		t.Fatalf("NewTitleRenderer() error = %v", err)
	}
	got, err := renderer.Render(Input{
		Model:   Model{ProviderLabel: "openai/gpt-5"},
		Session: Session{ReasoningEffort: "high", RequestedReasoningEffort: "xhigh"},
	})
	if err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	if want := "openai/gpt-5 (xhigh→high)"; got != want {
		t.Fatalf("title Render() = %q, want %q", got, want)
	}
}

func TestEffortLabelEscapesForgedMarkup(t *testing.T) {
	tmpl := parseStatusTemplate("header", `<header><text>{{effortLabel .Session}}</text></header>`, defaultTemplateSet().Header.Full)
	doc := tmpl.render(context.Background(), newTemplateInput(Input{
		Session: Session{
			ReasoningEffort:          "<error>high</error>\x1b]8;;x\a",
			RequestedReasoningEffort: "<accent>xhigh</accent>\n",
		},
	}))
	if got, want := statusSurfaceText(doc.Header), "<accent>xhigh</accent>→<error>high</error>]8;;x"; got != want {
		t.Fatalf("escaped effortLabel = %q, want %q", got, want)
	}
	for _, span := range doc.Header.Spans {
		if span.Token != TokenText {
			t.Fatalf("effortLabel created forged token: %#v", span)
		}
	}
}

func TestDefaultStatusHeaderAndTitleProfileBadges(t *testing.T) {
	base := Input{
		Session:   Session{Title: "Work item", Handle: "sess-1", Mode: "default", ReasoningEffort: "high"},
		Model:     Model{ProviderID: "openai", ID: "gpt-5", ProviderLabel: "openai/gpt-5"},
		MainAgent: MainAgent{State: "thinking"},
	}

	renderHeader := func(t *testing.T, input Input) string {
		t.Helper()
		source := NewDefaultSource(0)
		t.Cleanup(func() { _ = source.Close(context.Background()) })
		source.Submit(input)
		select {
		case <-source.Changed():
		case <-time.After(time.Second):
			t.Fatal("source did not publish")
		}
		return statusSurfaceText(source.Latest().Header)
	}

	// Default mode (both zero and explicit "default") must render byte-identically
	// across every header variant and terminal title.
	titleRenderer, err := NewTitleRenderer(DefaultTitleTemplate())
	if err != nil {
		t.Fatalf("NewTitleRenderer() error = %v", err)
	}
	for _, width := range []int{120, 62, 50, 40, 22} {
		inZero := base
		inZero.Terminal.HeaderAvailCols = width
		inDefault := inZero
		inDefault.Profile = Profile{Mode: "default", ConfigDir: "/home/u/.config/mecatl"}
		if gotZero, gotDefault := renderHeader(t, inZero), renderHeader(t, inDefault); gotZero != gotDefault {
			t.Fatalf("width %d: default profile header %q != zero profile header %q", width, gotDefault, gotZero)
		} else if strings.Contains(gotDefault, "[") {
			t.Fatalf("width %d: default profile header unexpectedly has badge: %q", width, gotDefault)
		}
	}
	titleZero, err := titleRenderer.Render(base)
	if err != nil {
		t.Fatalf("Render(zero) error = %v", err)
	}
	inDefaultTitle := base
	inDefaultTitle.Profile = Profile{Mode: "default", ConfigDir: "/home/u/.config/mecatl"}
	titleDefault, err := titleRenderer.Render(inDefaultTitle)
	if err != nil {
		t.Fatalf("Render(default) error = %v", err)
	}
	if titleZero != titleDefault || titleDefault != "✦ Thinking · Work item · mecatui" {
		t.Fatalf("default title = %q (zero=%q), want byte-identical default title", titleDefault, titleZero)
	}

	// Named and custom profiles render compact badges in every header tier and title.
	for _, tc := range []struct {
		name    string
		profile Profile
		badge   string
	}{
		{name: "named", profile: Profile{Mode: "named", Name: "work", ConfigDir: "/cfg/profiles/work"}, badge: "[work]"},
		{name: "custom", profile: Profile{Mode: "custom", ConfigDir: "/custom/cfg", StateDir: "/custom/state", DataDir: "/custom/data"}, badge: "[custom]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := base
			in.Profile = tc.profile
			wantPrefix := "mecatui " + tc.badge

			// Full, Compact, Narrow-1 (with title), Narrow-2 (model-only), Minimal.
			for _, tier := range []struct {
				label string
				input Input
			}{
				{label: "full", input: func() Input { x := in; x.Terminal.HeaderAvailCols = 120; return x }()},
				{label: "compact", input: func() Input {
					x := in
					x.Session.Title = "Long session title for compact tier"
					x.Model.ProviderLabel = "openrouter/anthropic/claude-sonnet-4.5-20260101"
					x.Terminal.HeaderAvailCols = 88
					return x
				}()},
				{label: "narrow-titled", input: func() Input {
					x := in
					x.Session.Title = "Long session title here"
					x.Model.ProviderLabel = "openrouter/anthropic/claude-sonnet-4.5-20260101"
					x.Terminal.HeaderAvailCols = 66
					return x
				}()},
				{label: "narrow-model", input: func() Input {
					x := in
					x.Session.Title = "Auth work"
					x.Model.ProviderLabel = "openrouter/anthropic/claude-sonnet-4.5-20260101"
					x.Terminal.HeaderAvailCols = 48
					return x
				}()},
				{label: "minimal", input: func() Input {
					x := in
					x.Model = Model{}
					x.Session.Mode = ""
					x.Terminal.HeaderAvailCols = 30
					return x
				}()},
			} {
				got := renderHeader(t, tier.input)
				if !strings.HasPrefix(got, wantPrefix) {
					t.Errorf("%s header = %q, want prefix %q", tier.label, got, wantPrefix)
				}
			}

			// Title across all three branches (titled, untitled with handle, no session).
			for _, titleCase := range []struct {
				label string
				input Input
				want  string
			}{
				{label: "titled", input: in, want: "✦ Thinking · Work item · mecatui " + tc.badge},
				{label: "untitled", input: Input{Profile: tc.profile, Session: Session{Handle: "sess-1"}, MainAgent: MainAgent{State: "thinking"}}, want: "✦ Thinking · mecatui " + tc.badge},
				{label: "empty", input: Input{Profile: tc.profile}, want: "mecatui " + tc.badge},
			} {
				got, err := titleRenderer.Render(titleCase.input)
				if err != nil {
					t.Fatalf("%s title error = %v", titleCase.label, err)
				}
				if got != titleCase.want {
					t.Errorf("%s title = %q, want %q", titleCase.label, got, titleCase.want)
				}
			}
		})
	}
}

func TestDefaultStatusHeaderAndTitleElidesLongProfileName(t *testing.T) {
	const longName = "very-long-production-profile-name-exceeding-twenty-characters-1"
	const wantBadge = "[very-long-productio…]"

	profile := Profile{Mode: "named", Name: longName, ConfigDir: "/cfg/profiles/long"}
	base := Input{
		Profile:   profile,
		Session:   Session{Title: "Work item", Handle: "sess-1", Mode: "default", ReasoningEffort: "high"},
		Model:     Model{ProviderID: "openai", ID: "gpt-5", ProviderLabel: "openai/gpt-5"},
		MainAgent: MainAgent{State: "thinking"},
	}

	for _, tc := range []struct {
		label string
		input Input
	}{
		{
			label: "standard-80-col-full",
			input: func() Input { x := base; x.Terminal.HeaderAvailCols = 80; return x }(),
		},
		{
			label: "narrow-minimal",
			input: func() Input {
				x := base
				x.Model = Model{}
				x.Session.Mode = ""
				x.Terminal.HeaderAvailCols = 45
				return x
			}(),
		},
	} {
		t.Run(tc.label, func(t *testing.T) {
			source := NewDefaultSource(0)
			t.Cleanup(func() { _ = source.Close(context.Background()) })
			source.Submit(tc.input)
			waitStatusChange(t, source)
			got := statusSurfaceText(source.Latest().Header)
			wantPrefix := "mecatui " + wantBadge
			if !strings.HasPrefix(got, wantPrefix) {
				t.Fatalf("header = %q, want prefix %q", got, wantPrefix)
			}
			if w := ansi.StringWidth(got); w > tc.input.Terminal.HeaderAvailCols {
				t.Fatalf("header width = %d, want <= %d: %q", w, tc.input.Terminal.HeaderAvailCols, got)
			}
		})
	}

	titleRenderer, err := NewTitleRenderer(DefaultTitleTemplate())
	if err != nil {
		t.Fatalf("NewTitleRenderer() error = %v", err)
	}
	gotTitle, err := titleRenderer.Render(base)
	if err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	if want := "✦ Thinking · Work item · mecatui " + wantBadge; gotTitle != want {
		t.Fatalf("title = %q, want %q", gotTitle, want)
	}

	// Verify elide still StatusML-escapes a >20-char profile name containing tags.
	source := NewDefaultSource(0)
	t.Cleanup(func() { _ = source.Close(context.Background()) })
	source.Submit(Input{
		Profile:  Profile{Mode: "named", Name: "<error>very-long-forged-profile-name</error>"},
		Terminal: Terminal{HeaderAvailCols: 80},
	})
	waitStatusChange(t, source)
	for _, span := range source.Latest().Header.Spans {
		if span.Token != TokenPrimary {
			t.Fatalf("long elided profile name forged non-primary token: %#v", span)
		}
	}
}

func TestCustomTemplateProfileFieldsAreStatusMLEscaped(t *testing.T) {
	tmpl := parseStatusTemplate(
		"header",
		`<header><text>{{.Profile.Mode}}|{{.Profile.Name}}|{{.Profile.ConfigDir}}|{{.Profile.StateDir}}|{{.Profile.DataDir}}</text></header>`,
		defaultTemplateSet().Header.Full,
	)
	doc := tmpl.render(context.Background(), newTemplateInput(Input{
		Profile: Profile{
			Mode:      "custom",
			Name:      "<error>bad</error>",
			ConfigDir: "/tmp/<warning>cfg</warning>\x1b]8;;x\a",
			StateDir:  "/tmp/<accent>state</accent>\nnext",
			DataDir:   "/tmp/a&b",
		},
	}))
	got := statusSurfaceText(doc.Header)
	if !strings.Contains(got, "<error>bad</error>") || !strings.Contains(got, "<warning>cfg</warning>") || !strings.Contains(got, "/tmp/a&b") || strings.Contains(got, "\x1b") || strings.Contains(got, "\n") {
		t.Fatalf("escaped profile text = %q", got)
	}
	for _, span := range doc.Header.Spans {
		if span.Token != TokenText {
			t.Fatalf("profile field forged StatusML token: %#v", span)
		}
	}

	// Verify NewTemplateSource with a custom template referencing .Profile.* and
	// edge cases on the shipped badge (named without Name, unknown Mode, forged
	// StatusML in Name).
	customSource := NewTemplateSource(TemplateSet{
		Header: SurfaceTemplates{Full: `<header><text>{{.Profile.Mode}}:{{.Profile.Name}}:{{.Profile.ConfigDir}}</text></header>`},
	}, 0)
	t.Cleanup(func() { _ = customSource.Close(context.Background()) })
	customSource.Submit(Input{
		Profile:  Profile{Mode: "named", Name: "work", ConfigDir: "/cfg/<error>work</error>"},
		Terminal: Terminal{HeaderAvailCols: 80},
	})
	waitStatusChange(t, customSource)
	if got, want := statusSurfaceText(customSource.Latest().Header), "named:work:/cfg/<error>work</error>"; got != want {
		t.Fatalf("custom template header = %q, want %q", got, want)
	}
	for _, span := range customSource.Latest().Header.Spans {
		if span.Token != TokenText {
			t.Fatalf("custom template forged token: %#v", span)
		}
	}

	for _, bad := range []Profile{
		{Mode: "named", Name: ""},
		{Mode: "unknown", Name: "work"},
	} {
		defaultSource := NewDefaultSource(0)
		t.Cleanup(func() { _ = defaultSource.Close(context.Background()) })
		defaultSource.Submit(Input{Profile: bad, Terminal: Terminal{HeaderAvailCols: 80}})
		waitStatusChange(t, defaultSource)
		if got := statusSurfaceText(defaultSource.Latest().Header); got != "mecatui" {
			t.Fatalf("profile %#v header = %q, want bare mecatui", bad, got)
		}
	}
	forgedSource := NewDefaultSource(0)
	t.Cleanup(func() { _ = forgedSource.Close(context.Background()) })
	forgedSource.Submit(Input{
		Profile:  Profile{Mode: "named", Name: "<error>work</error>"},
		Terminal: Terminal{HeaderAvailCols: 100},
	})
	waitStatusChange(t, forgedSource)
	for _, span := range forgedSource.Latest().Header.Spans {
		if span.Token != TokenPrimary {
			t.Fatalf("default badge forged non-primary token: %#v", span)
		}
	}
}
