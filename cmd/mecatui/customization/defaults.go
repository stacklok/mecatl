package customization

// modeSegmentTemplate is the header's permission-mode segment, plain warning
// text for every mode. The auto/yolo alarm is renderer-owned chrome beside the
// template, so a template that drops this segment cannot hide it and the
// default header does not show it twice.
const modeSegmentTemplate = `{{if .Session.Mode}}<warning> · mode </warning><warning>{{.Session.Mode}}</warning>{{end}}`

// profileBadgeTemplate emits a compact profile badge for non-default profiles
// and renders nothing for the default profile (or when Profile.Mode is empty).
// Long profile names are elided to 20 cells so narrow headers stay bounded.
const profileBadgeTemplate = `{{if and (eq .Profile.Mode "named") .Profile.Name}} [{{elide 20 .Profile.Name}}]{{else if eq .Profile.Mode "custom"}} [custom]{{end}}`

// profileBadgeCompactTemplate is profileBadgeTemplate with the name elided to
// 12 cells, for the shipped post-Minimal header fallback.
const profileBadgeCompactTemplate = `{{if and (eq .Profile.Mode "named") .Profile.Name}} [{{elide 12 .Profile.Name}}]{{else if eq .Profile.Mode "custom"}} [custom]{{end}}`

// defaultMinimalProfileFallbackTemplate is the last shipped header tier, used
// only for non-default profiles when Minimal (with its 20-cell badge) does not
// fit. It tops out at 22 cells, the same ceiling as the default-profile Minimal
// header, and keeps both the product identity and the profile badge.
const defaultMinimalProfileFallbackTemplate = "<header><primary>mecatui" + profileBadgeCompactTemplate + "</primary></header>"

// defaultNarrowHeaderTemplates are intermediate shipped header fallbacks
// between Compact and Minimal: the first sheds the permission-mode text (while
// renderer-owned auto/yolo safety badges remain intact), and the second sheds
// the session title before collapsing to Minimal so narrow or badge-crowded
// terminals keep the provider/model/effort tuple visible.
var defaultNarrowHeaderTemplates = []string{
	`<header><primary>mecatui` + profileBadgeTemplate + `{{if .Session.Title}} · {{elide 16 .Session.Title}}{{end}}{{if .Model.ProviderLabel}} · {{elide 20 .Model.ProviderLabel}} ({{effortLabel .Session}}){{end}}</primary></header>`,
	`<header><primary>mecatui` + profileBadgeTemplate + `{{if .Model.ProviderLabel}} · {{elide 20 .Model.ProviderLabel}} ({{effortLabel .Session}}){{end}}</primary></header>`,
}

// defaultTemplateSet contains the status and terminal-title templates shipped
// with mecatui. Keep these defaults together so every presentation surface has
// one canonical source.
func defaultTemplateSet() TemplateSet {
	return TemplateSet{
		Header: SurfaceTemplates{
			Full:    `<header><primary>mecatui` + profileBadgeTemplate + `{{if .Session.Title}} · {{elide 32 .Session.Title}}{{end}}{{if .Model.ProviderLabel}} · {{.Model.ProviderLabel}}{{if .Model.Route}}/{{.Model.Route}}{{end}} ({{effortLabel .Session}}){{end}}</primary>` + modeSegmentTemplate + `{{if and (eq .Server.ConnectionMode "connect") .Server.DisplayTarget}}<text> · {{.Server.DisplayTarget}}</text>{{end}}</header>`,
			Compact: `<header><primary>mecatui` + profileBadgeTemplate + `{{if .Session.Title}} · {{elide 24 .Session.Title}}{{end}}{{if .Model.ProviderLabel}} · {{elide 28 .Model.ProviderLabel}} ({{effortLabel .Session}}){{end}}</primary>` + modeSegmentTemplate + `</header>`,
			Minimal: `<header><primary>mecatui` + profileBadgeTemplate + `{{if .Session.Title}} · {{elide 12 .Session.Title}}{{end}}</primary></header>`,
		},
		Footer: SurfaceTemplates{
			Full:    `<footer>{{if or .Delegation.Parallel.Running .Delegation.Parallel.Finished}}<accent>⑂ parallel {{.Delegation.Parallel.Running}}◐ {{.Delegation.Parallel.Finished}}✓</accent>  {{end}}{{if or .Delegation.Subagents.Running .Delegation.Subagents.Finished}}<accent>⛭ subagents {{.Delegation.Subagents.Running}}◐ {{.Delegation.Subagents.Finished}}✓</accent>  {{end}}{{if .Delegation.Team.Total}}<accent>⟳ team-{{.Delegation.Team.ID}} · {{.Delegation.Team.Working}}/{{.Delegation.Team.Total}} working</accent>  {{end}}{{contextMeter .Context}}<text> · ↑{{.Usage.Input.Human}} ↓{{.Usage.Output.Human}}{{if .Usage.CacheWrite.Raw}} ⊕{{.Usage.CacheWrite.Human}}{{end}} cache {{.Usage.CacheReadPercent}}%</text></footer>`,
			Compact: `<footer>{{if or .Delegation.Parallel.Running .Delegation.Parallel.Finished}}<accent>⑂ {{.Delegation.Parallel.Running}}◐ {{.Delegation.Parallel.Finished}}✓</accent>  {{end}}{{if or .Delegation.Subagents.Running .Delegation.Subagents.Finished}}<accent>⛭ {{.Delegation.Subagents.Running}}◐ {{.Delegation.Subagents.Finished}}✓</accent>  {{end}}{{if .Delegation.Team.Total}}<accent>⟳ {{.Delegation.Team.Working}}/{{.Delegation.Team.Total}}</accent>  {{end}}{{contextMeterCompact .Context}}</footer>`,
			Minimal: `<footer>{{contextMeterMinimal .Context}}</footer>`,
		},
	}
}

// DefaultTitleTemplate returns the terminal-title template shipped with mecatui.
func DefaultTitleTemplate() string {
	return `{{$state := lookup .MainAgent.State "idle" "○ Ready" "connecting" "◌ Connecting" "thinking" "✦ Thinking" "running_tool" "⚙ Working" "awaiting_approval" "⚠ Approval needed" "completed" "✓ Complete" "failed" "✗ Failed" "cancelled" "■ Cancelled"}}{{if .Session.Title}}{{if $state}}{{$state}} · {{end}}{{elide 40 .Session.Title}} · mecatui{{else if and .Session.Handle $state}}{{$state}} · mecatui{{else}}mecatui{{end}}` + profileBadgeTemplate
}
