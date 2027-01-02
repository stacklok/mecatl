package customization

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/cmd/mecatui/internal/terminaltext"
)

func TestOnlyCommandSourcesExposeCommandDiagnostics(t *testing.T) {
	for _, source := range []Source{NewDefaultSource(0), NewTemplateSource(TemplateSet{}, 0)} {
		if _, ok := source.(CommandDiagnosticsSource); ok {
			t.Fatalf("non-command source unexpectedly exposes command diagnostics: %T", source)
		}
		_ = source.Close(context.Background())
	}
}

func TestCommandRequiresDirectAbsoluteExecutable(t *testing.T) {
	t.Parallel()

	for name, command := range map[string]Command{
		"empty":                   {LaunchDir: t.TempDir()},
		"relative":                {Path: "echo", LaunchDir: t.TempDir()},
		"whitespace argument":     {Path: "/bin/echo", Args: []string{" status"}, LaunchDir: t.TempDir()},
		"shell without arguments": {Path: "/bin/sh", LaunchDir: t.TempDir()},
	} {
		t.Run(name, func(t *testing.T) {
			if command.Valid() {
				t.Fatalf("ambiguous command configuration was accepted: %#v", command)
			}
		})
	}
}

func TestStatusLineCommandShellRequiresExplicitArguments(t *testing.T) {
	t.Parallel()

	if !(Command{Path: "/bin/sh", Args: []string{"-c", "printf ok"}}).Valid() {
		t.Fatal("explicit /bin/sh arguments must remain a direct-executable opt-in")
	}
}

func TestStatusLine_Scenario3_DirectExecutableReceivesSharedInput(t *testing.T) {
	dir := t.TempDir()
	source := NewCommandSource(commandTest(dir, "input"))
	t.Cleanup(func() { _ = source.Close(context.Background()) })

	source.Submit(Input{Terminal: Terminal{Cols: 123, FooterAvailCols: 80}})
	waitStatusChange(t, source)
	if got, want := statusSurfaceText(source.Latest().Footer), "123"; got != want {
		t.Fatalf("command footer = %q, want %q", got, want)
	}
}

func TestStatusCustomization_Scenario3_CommandAndTemplateShareSurfaces(t *testing.T) {
	dir := t.TempDir()
	source := NewCommandSource(commandTest(dir, "both"))
	t.Cleanup(func() { _ = source.Close(context.Background()) })
	source.Submit(Input{Terminal: Terminal{HeaderAvailCols: 80, FooterAvailCols: 80}})
	waitStatusChange(t, source)
	line := source.Latest()
	if got, want := statusSurfaceText(line.Header), "command header"; got != want {
		t.Fatalf("header = %q, want %q", got, want)
	}
	if got, want := statusSurfaceText(line.Footer), "command footer"; got != want {
		t.Fatalf("footer = %q, want %q", got, want)
	}
}

func TestStatusCustomization_Scenario3_CommandBoundaryIsLocalAndSecretFree(t *testing.T) {
	dir := t.TempDir()
	physicalHelperParent := physicalPath(t, filepath.Dir("/bin/sh"))
	source := NewCommandSource(commandTest(dir, "boundary", physicalHelperParent))
	t.Cleanup(func() { _ = source.Close(context.Background()) })
	source.Submit(Input{Workspace: Workspace{Location: "remote"}, Terminal: Terminal{HeaderAvailCols: 80, FooterAvailCols: 80}})
	waitStatusChange(t, source)
	if got, want := statusSurfaceText(source.Latest().Header), "command header"; got != want {
		t.Fatalf("remote command result = %q, want %q", got, want)
	}
}

func TestStatusCustomization_Scenario3_BoundsAndSanitizesCommandOutput(t *testing.T) {
	dir := t.TempDir()
	source := NewCommandSource(commandTest(dir, "overflow"))
	t.Cleanup(func() { _ = source.Close(context.Background()) })
	source.Submit(Input{Terminal: Terminal{HeaderAvailCols: 80, FooterAvailCols: 80}})
	waitStatusChange(t, source)
	line := source.Latest()
	if got := statusSurfaceText(line.Header) + statusSurfaceText(line.Footer); got != terminaltext.SanitizeSingleLine(got) || strings.Contains(got, "do-not-render") {
		t.Fatalf("unsafe command output reached status line: %q", got)
	}
}

func commandTest(dir string, args ...string) Command {
	mode := args[0]
	extra := args[1:]
	var script string
	switch mode {
	case "input":
		script = `read input; case "$input" in *'"Cols":123'*) printf '<status><footer><accent>123</accent></footer></status>' ;; *) exit 1 ;; esac`
	case "both":
		script = `read input; printf '%s' '<status><header><accent>command header</accent></header><footer><muted>command footer</muted></footer></status>'`
	case "boundary":
		script = `read input; test "$PWD" = "$1" && test -z "$STATUS_SECRET" && printf '%s' '<status><header><accent>command header</accent></header></status>'`
	case "overflow":
		script = `read input; head -c 4097 /dev/zero | tr '\000' x; printf '\033[31mdo-not-render'`
	case "ready":
		script = `read input; printf '<status><footer><text>ready</text></footer></status>'`
	case "tick":
		script = `read input; printf '<status><footer><text>tick</text></footer></status>'`
	case "latest":
		script = `read input; case "$input" in *latest*) printf '<status><footer><text>latest</text></footer></status>' ;; *) ( exec 3> "$1"; printf x >&3; read ignored < "$2" ) & wait; printf '<status><footer><text>stale</text></footer></status>' ;; esac`
	case "fail":
		script = `read input; if test -f "$1"; then printf 'status-command-secret' >&2; exit 1; fi; : > "$1"; printf '<status><footer><text>good</text></footer></status>'`
	default:
		panic("unknown test command mode")
	}
	return Command{Path: "/bin/sh", Args: append([]string{"-c", script, "--"}, extra...), LaunchDir: dir}
}

func physicalPath(t *testing.T, path string) string {
	t.Helper()
	physical, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", path, err)
	}
	return physical
}

func waitStatusChange(t *testing.T, source Source) {
	t.Helper()
	select {
	case <-source.Changed():
	case <-time.After(time.Second):
		t.Fatal("command source did not publish")
	}
}

func TestStatusLineCommandReceivesNoPartialInitialInput(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	source := NewCommandSource(commandTest(t.TempDir(), "fail", marker))
	t.Cleanup(func() { _ = source.Close(context.Background()) })
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("command ran before a complete Input was submitted: %v", err)
	}
	source.Submit(Input{Terminal: Terminal{Cols: 123, HeaderAvailCols: 80, FooterAvailCols: 80}})
	waitStatusChange(t, source)
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("command did not run after Input submission: %v", err)
	}
}

func TestStatusLineCommandInvalidConfigurationDoesNotLeakArguments(t *testing.T) {
	const secret = "argument-secret-value"
	source := NewCommandSource(Command{Path: "relative-command", Args: []string{secret}})
	t.Cleanup(func() { _ = source.Close(context.Background()) })
	source.Submit(Input{Terminal: Terminal{HeaderAvailCols: 80, FooterAvailCols: 80}})
	waitStatusChange(t, source)
	line := source.Latest()
	if strings.Contains(statusSurfaceText(line.Header)+statusSurfaceText(line.Footer), secret) {
		t.Fatal("command arguments leaked into generated status")
	}
}

func TestStatusLineCommandInvalidStatusMLReportsSafeDiagnostics(t *testing.T) {
	source := NewCommandSource(Command{Path: "/bin/sh", Args: []string{"-c", `read input; printf 'unsafe failure detail'`}, LaunchDir: t.TempDir()})
	t.Cleanup(func() { _ = source.Close(context.Background()) })
	source.Submit(Input{Terminal: Terminal{HeaderAvailCols: 80, FooterAvailCols: 80}})
	waitStatusChange(t, source)

	diagnostics, ok := source.(CommandDiagnosticsSource)
	if !ok {
		t.Fatal("command source does not expose command diagnostics")
	}
	if got, want := diagnostics.CommandDiagnostics(), (CommandDiagnostics{Header: CommandSurfaceDefault, Footer: CommandSurfaceDefault, Error: CommandErrorInvalidStatusML}); got != want {
		t.Fatalf("command diagnostics = %#v, want %#v", got, want)
	}
	if line := source.Latest(); strings.Contains(statusSurfaceText(line.Header)+statusSurfaceText(line.Footer), "unsafe failure detail") {
		t.Fatal("invalid StatusML reached status surfaces")
	}
}

func TestStatusLineCommandEnvironmentIsExactAllowlist(t *testing.T) {
	t.Setenv("HOME", "/home/operator")
	t.Setenv("PATH", "/bin")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("LANG", "C.UTF-8")
	t.Setenv("LC_ALL", "C")
	t.Setenv("STATUS_SECRET", "do-not-leak")
	got := commandEnv(Command{}, Input{Terminal: Terminal{Cols: 120, Rows: 40}})
	want := map[string]bool{
		"HOME=/home/operator": true, "PATH=/bin": true, "TERM=xterm-256color": true,
		"LANG=C.UTF-8": true, "LC_ALL=C": true, "COLUMNS=120": true, "LINES=40": true,
	}
	if len(got) != len(want) {
		t.Fatalf("environment = %q, want exact allowlist", got)
	}
	for _, entry := range got {
		if !want[entry] {
			t.Fatalf("environment leaked non-allowlisted entry %q", entry)
		}
	}
}

func TestStatusLineCommandEnvironmentPassesExplicitVariables(t *testing.T) {
	t.Setenv("HOME", "/home/operator")
	t.Setenv("PATH", "/bin")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("LANG", "C.UTF-8")
	t.Setenv("LC_ALL", "C")
	t.Setenv("TMUX", "socket,123,0")
	t.Setenv("STATUS_EMPTY", "")
	t.Setenv("COLUMNS", "999")
	t.Setenv("STATUS_SECRET", "do-not-leak")
	got := commandEnv(Command{PassthroughEnv: []string{"TMUX", "STATUS_EMPTY", "TMUX", "HOME", "COLUMNS", "MISSING"}}, Input{Terminal: Terminal{Cols: 120, Rows: 40}})
	want := []string{
		"HOME=/home/operator", "PATH=/bin", "TERM=xterm-256color", "LANG=C.UTF-8", "LC_ALL=C",
		"COLUMNS=120", "LINES=40", "TMUX=socket,123,0", "STATUS_EMPTY=",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("environment = %q, want exact environment %q", got, want)
	}
}

func TestStatusLineCommandTrimsASCIIOutputBoundary(t *testing.T) {
	dir := t.TempDir()
	source := NewCommandSource(Command{Path: "/bin/sh", Args: []string{"-c", `read input; printf ' \t\n<status><footer><text>inside  text</text></footer></status>\r\n\v\f'`}, LaunchDir: dir})
	t.Cleanup(func() { _ = source.Close(context.Background()) })
	source.Submit(Input{Terminal: Terminal{FooterAvailCols: 80}})
	waitStatusChange(t, source)
	if got, want := statusSurfaceText(source.Latest().Footer), "inside  text"; got != want {
		t.Fatalf("trimmed command footer = %q, want %q", got, want)
	}
}

func TestStatusLineCommandDoesNotTrimNonASCIIOutputBoundary(t *testing.T) {
	dir := t.TempDir()
	source := NewCommandSource(Command{Path: "/bin/sh", Args: []string{"-c", `read input; printf '\302\240<status><footer><text>must not render</text></footer></status>'`}, LaunchDir: dir})
	t.Cleanup(func() { _ = source.Close(context.Background()) })
	source.Submit(Input{Terminal: Terminal{FooterAvailCols: 80}})
	waitStatusChange(t, source)
	if got := statusSurfaceText(source.Latest().Footer); strings.Contains(got, "must not render") {
		t.Fatalf("non-ASCII boundary whitespace was trimmed: %q", got)
	}
}

func TestStatusInputProtocolV8ProfileWorkspacePathNameAndContext(t *testing.T) {
	input := Input{
		Version: ProtocolVersion,
		Profile: Profile{
			Mode:      "named",
			Name:      "work",
			ConfigDir: "/cfg/profiles/work",
			StateDir:  "/state/profiles/work",
			DataDir:   "/data/profiles/work",
		},
		Session: Session{
			ReasoningEffort:          "high",
			RequestedReasoningEffort: "xhigh",
		},
		Context: Context{
			Used:      ContextAtom{Raw: 75, Human: "75"},
			Window:    ContextAtom{Raw: 100, Human: "100"},
			Percent:   75,
			Known:     true,
			Estimated: true,
		},
		Model:     Model{ProviderID: "openai", ID: "gpt-5", ProviderLabel: "openai/gpt-5", FriendlyName: "GPT-5"},
		Workspace: Workspace{Location: "local", Name: "provider label", Path: "/eligible/root"},
		Terminal:  Terminal{FooterAvailCols: 80, Emoji: true},
	}
	wire, err := json.Marshal(input)
	if err != nil {
		t.Fatalf("marshal status input: %v", err)
	}
	if ProtocolVersion != 8 || !strings.Contains(string(wire), `"Profile":{"Mode":"named","Name":"work","ConfigDir":"/cfg/profiles/work","StateDir":"/state/profiles/work","DataDir":"/data/profiles/work"}`) || !strings.Contains(string(wire), `"ReasoningEffort":"high","RequestedReasoningEffort":"xhigh"`) || !strings.Contains(string(wire), `"FooterAvailCols":80,"Emoji":true`) || !strings.Contains(string(wire), `"Model":{"ProviderID":"openai","ID":"gpt-5","ProviderLabel":"openai/gpt-5","FriendlyName":"GPT-5","Route":""`) || strings.Contains(string(wire), "DisplayName") || !strings.Contains(string(wire), `"Name":"provider label"`) || !strings.Contains(string(wire), `"Path":"/eligible/root"`) || !strings.Contains(string(wire), `"Context":{"Used":{"Raw":75,"Human":"75"},"Window":{"Raw":100,"Human":"100"},"Percent":75,"Known":true,"Estimated":true}`) || strings.Contains(string(wire), "Basename") {
		t.Fatalf("status input v8 profile/workspace/context/terminal projection = %s", wire)
	}
	templates := NewTemplateSource(TemplateSet{Footer: SurfaceTemplates{Full: `<footer><text>[{{.Workspace.Path}}]</text></footer>`}}, 0)
	t.Cleanup(func() { _ = templates.Close(context.Background()) })
	templates.Submit(input)
	waitStatusChange(t, templates)
	if got, want := statusSurfaceText(templates.Latest().Footer), "[/eligible/root]"; got != want {
		t.Fatalf("template workspace path = %q, want %q", got, want)
	}
	emptyPath := input
	emptyPath.Workspace.Path = ""
	templates.Submit(emptyPath)
	waitStatusChange(t, templates)
	if got, want := statusSurfaceText(templates.Latest().Footer), "[]"; got != want {
		t.Fatalf("template workspace path without eligible context = %q, want %q", got, want)
	}
}

func TestStatusCommandReceivesProfileInStdinJSON(t *testing.T) {
	for _, tc := range []struct {
		name string
		want Profile
	}{
		{
			name: "default mode carries ConfigDir and empty StateDir/DataDir",
			want: Profile{Mode: "default", ConfigDir: "/xdg/config/mecatl"},
		},
		{
			name: "custom mode carries all three directories",
			want: Profile{Mode: "custom", ConfigDir: "/custom/cfg", StateDir: "/custom/state", DataDir: "/custom/data"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			launch := t.TempDir()
			observed := filepath.Join(launch, "observed-input.json")
			command := Command{
				Path:      "/bin/sh",
				Args:      []string{"-c", `cat > "$1" && printf '%s' '<status><header><text>ok</text></header></status>'`, "--", observed},
				LaunchDir: launch,
			}
			source := NewCommandSource(command)
			t.Cleanup(func() { _ = source.Close(context.Background()) })
			source.Submit(Input{
				Version:  ProtocolVersion,
				Profile:  tc.want,
				Terminal: Terminal{HeaderAvailCols: 80, FooterAvailCols: 80},
			})
			waitStatusChange(t, source)
			raw, err := os.ReadFile(observed)
			if err != nil {
				t.Fatalf("read observed input: %v", err)
			}
			var got Input
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("unmarshal observed input %q: %v", raw, err)
			}
			if got.Version != ProtocolVersion || got.Profile != tc.want {
				t.Fatalf("command stdin Version/Profile = v%d / %#v, want v%d / %#v", got.Version, got.Profile, ProtocolVersion, tc.want)
			}
		})
	}
}

func TestStatusCommandReceivesRootInInputAndCWD(t *testing.T) {
	launch, workspace := t.TempDir(), t.TempDir()
	physicalWorkspace := physicalPath(t, workspace)
	expected := filepath.Join(launch, "expected-cwd")
	observedCWD := filepath.Join(launch, "observed-cwd")
	observedInput := filepath.Join(launch, "observed-input")
	observedEnv := filepath.Join(launch, "observed-env")
	if err := os.WriteFile(expected, []byte(physicalWorkspace), 0o600); err != nil {
		t.Fatal(err)
	}
	command := Command{
		Path:      "/bin/sh",
		Args:      []string{"-c", `read input; pwd -P > "$2"; printf %s "$input" > "$3"; env > "$4"; test "$(pwd -P)" = "$(cat "$1")" && printf '%s' '<status><header><accent>command header</accent></header></status>'`, "--", expected, observedCWD, observedInput, observedEnv},
		LaunchDir: launch,
	}
	source := NewCommandSource(command)
	t.Cleanup(func() { _ = source.Close(context.Background()) })
	SetCommandCWD(source, physicalWorkspace)
	source.Submit(Input{Workspace: Workspace{Location: "local", Name: "safe-label", Path: physicalWorkspace}, Terminal: Terminal{HeaderAvailCols: 80, FooterAvailCols: 80}})
	waitStatusChange(t, source)
	if got, want := statusSurfaceText(source.Latest().Header), "command header"; got != want {
		t.Fatalf("status command CWD/projection boundary failed: got %q, want %q", got, want)
	}
	for name, path := range map[string]string{"CWD": observedCWD, "Input": observedInput} {
		value, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read observed %s: %v", name, err)
		}
		if name == "CWD" && strings.TrimSpace(string(value)) != physicalWorkspace {
			t.Fatalf("command CWD = %q, want %q", value, physicalWorkspace)
		}
		if name == "Input" && !strings.Contains(string(value), `"Path":"`+physicalWorkspace+`"`) {
			t.Fatalf("session root absent from command input: %q", value)
		}
	}
}

func TestStatusCommandUsesHelperParentWhenContextUnavailable(t *testing.T) {
	command := Command{Path: "/opt/helpers/../bin/mecatui-status", LaunchDir: "/launch/fallback"}
	if got, want := commandCWD(command, Input{}), "/opt/bin"; got != want {
		t.Fatalf("command CWD = %q, want helper parent %q", got, want)
	}
}

func TestStatusLineCommandCWDUsesLaunchDirectoryWhenHelperParentUnavailable(t *testing.T) {
	launch := t.TempDir()
	if got := commandCWD(Command{LaunchDir: launch}, Input{}); filepath.Clean(got) != filepath.Clean(launch) {
		t.Fatalf("command CWD = %q, want launch directory %q", got, launch)
	}
}
