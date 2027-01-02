// Command resolution for the mecatui binary: a PURE, argv-accepting seam that
// classifies the leading CLI word into a complete invocation: bare/flags (local),
// named commands, top-level help, or a usage error. It does not touch os.Args or
// any package-level state. main() calls it once, threads the result into the
// existing parse/run path explicitly, and owns the side-effecting run preparation.
//
// Final grammar: bare `mecatui [flags]` is the canonical default — it
// ALWAYS hosts an embedded server and NEVER probes loopback. `mecatui connect
// ADDRESS` ALWAYS dials ADDRESS and NEVER probes/embeds. `sessions` opens the
// embedded session browser. Local provider enrollment is under `mecatui providers`;
// the top-level `login ADDRESS` is reserved for remote login. There is no
// compatibility path: `mecatui local` is an unknown command (fail-closed, the
// error names `connect`) and `--server` is an unknown flag.
//
// The pure shape (resolveInvocation + writeTopLevelHelp) is what the tests
// exercise; main wires the io/os.Exit side effects around it. This mirrors the
// repaired cmd/mecated/command.go seam.

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/stacklok/mecatl/internal/adapter/credentialbackend"
)

// transportMode is the canonical transport mode resolved from the leading CLI
// word: "local" is the bare/embedded invocation (the canonical default — always
// embeds, never probes); "connect" always dials an explicit address.
type transportMode string

const (
	modeLocal                transportMode = "local"
	modeConnect              transportMode = "connect"
	providerActionLogin                    = "login"
	providerActionStatus                   = "status"
	providerActionLogout                   = "logout"
	providerActionSetup                    = "setup"
	providerActionAdd                      = "add"
	providerActionSetDefault               = "set-default"
	providerActionRemove                   = "remove"
	helpLongFlag                           = "--help"
	toolHiveEndpointID                     = "toolhive"
	// modeProviderSetup guides a newcomer through an existing provider setup flow.
	modeProviderSetup transportMode = "provider-setup"
	// modeProviderStatus is the passive local provider inventory. It deliberately
	// does not construct an embedded server or a credential-store runtime.
	modeProviderStatus transportMode = "provider-status"
	// modeProviderCredential manages locally stored custom API-key and OIDC credentials.
	modeProviderCredential transportMode = "provider-credential"
	// modeProviderAdd interactively creates one custom provider definition.
	modeProviderAdd transportMode = "provider-add"
	// modeProviderRemove removes one custom provider definition and its locally managed credential.
	modeProviderRemove transportMode = "provider-remove"
	// modeProviderSetDefault updates the embedded server's operator deployment default.
	modeProviderSetDefault transportMode = "provider-set-default"
	// modeRemoteLogout removes one saved remote enrolment without starting a transport.
	modeRemoteLogout transportMode = "remote-logout"
	// modeRemoteLogin is the reserved remote-login route. It stays distinct from
	// provider login so an address can never invoke local provider enrollment.
	modeRemoteLogin transportMode = "remote-login"
)

// topLevelCommand is the single catalog for named entry points. Resolution,
// command discovery, and unknown-command output all derive from this list so a
// newly registered command cannot be accepted but omitted from help.
type topLevelCommand struct {
	name     string
	synopsis string
	purpose  string
	resolve  func([]string) invocationResolution // arguments after the command word
}

var topLevelCommands = []topLevelCommand{
	{
		name:     "sessions",
		synopsis: "sessions",
		purpose:  "browse saved sessions before opening or starting a chat",
		resolve: func(args []string) invocationResolution {
			return invocationResolution{mode: modeLocal, browseSessions: true, remaining: args}
		},
	},
	{
		name:     "debug",
		synopsis: "debug TARGET [flags]",
		purpose:  "diagnose a session by its ID or displayed short handle",
		resolve: func(args []string) invocationResolution {
			return resolveDebugCommand(modeLocal, "", args)
		},
	},
	{
		name:     "connect",
		synopsis: "connect ADDRESS [sessions | debug TARGET] [flags]",
		purpose:  "connect to a running mecated server",
		resolve:  resolveConnectCommand,
	},
	{
		name:     "login",
		synopsis: "login ADDRESS",
		purpose:  "log in to a remote mecated at ADDRESS using OIDC",
		resolve:  resolveRemoteLoginCommand,
	},
	{
		name:     "logout",
		synopsis: "logout ADDRESS",
		purpose:  "remove a saved remote OIDC login and best-effort revoke its tokens",
		resolve:  resolveRemoteLogoutCommand,
	},
	{
		name:     "providers",
		synopsis: "providers [command]",
		purpose:  "manage providers and credentials for the embedded server",
		resolve:  resolveProvidersCommand,
	},
}

// invocationResolution is the pure classification of a complete CLI invocation:
// bare/default mode, a named command, top-level help, or a leading-word usage
// error. mode + remaining drive run()'s transport path when applicable; address
// is the connect or remote-login target ("" for bare/local or login help). run
// preparation handles the help output and error wrapping after this resolver returns.
type invocationResolution struct {
	mode           transportMode
	address        string // connect or remote-login target; empty for local/login help
	browseSessions bool   // launch directly into the shared stored-session inventory
	debugTarget    string // immutable target for a dedicated no-filesystem debug session
	debugHelp      bool   // render dedicated debug help instead of transport flag help
	helpIndex      bool   // render the top-level command index
	remaining      []string
	providerAction string
	providerName   string
	// profile is the selector flags resolved during command classification
	// (leading flags before the command word, middle flags before ADDRESS/TARGET,
	// and any flags on `providers`). Trailing flags on flag.FlagSet commands
	// (bare/sessions/debug/connect/login/logout) are merged when those commands
	// parse their own flags.
	profile profileSelection
	// loginOpts holds the parsed `providers login PROVIDER` flags.
	loginOpts providerLoginOptions
	err       error
}

// resolveInvocation classifies argv (the FULL arg vector, argv[0] included as
// the program name) into an invocationResolution. It is PURE: it does not read
// or mutate os.Args, does not call os.Exit, and does not perform I/O or any
// network probe.
//
//   - bare `mecatui [flags]` / leading flag → modeLocal, embed, never probe (the
//     canonical default).
//   - named commands dispatch to their command-specific resolvers.
//   - `help` and help meta-flags select top-level or command-specific help.
//   - invalid forms return usage errors before run preparation has side effects.
//
// connect and top-level login REQUIRE an ADDRESS immediately after the command
// word: a missing ADDRESS or a flag-first token (--x) is a usage error. Unknown
// leading commands fail closed.
//
// Profile selector flags (--profile, --config-dir, --state-dir, --data-dir) may
// precede any command word; leading flags are peeled first, and per-command
// resolvers or FlagSets accept and merge selectors placed after the command word.
func resolveInvocation(argv []string) invocationResolution {
	if len(argv) < 2 {
		return resolveCommandWord(argv)
	}
	sel, rest, err := peelProfileFlags(argv[1:])
	if err != nil {
		return invocationResolution{err: err}
	}
	var res invocationResolution
	if sel.any() {
		res = resolveCommandWord(append([]string{argv[0]}, rest...))
	} else {
		res = resolveCommandWord(argv)
	}
	if res.err != nil {
		return res
	}
	if sel.any() {
		merged, err := mergeProfileSelection(sel, res.profile)
		if err != nil {
			return invocationResolution{err: err}
		}
		res.profile = merged
	}
	return res
}

// peelProfileFlags consumes leading selector flags in `--flag value`, `--flag=value`
// (and single-dash) form. It stops at `--` or the first other token, so it never
// reaches into a command's own operands. A selector repeated, or --profile mixed
// with a dir flag, is a usage error.
func peelProfileFlags(args []string) (profileSelection, []string, error) {
	var sel profileSelection
	for len(args) > 0 {
		name, value, hasValue, ok := leadingProfileFlag(args[0])
		if !ok {
			break
		}
		args = args[1:]
		if !hasValue {
			if len(args) == 0 {
				return profileSelection{}, nil, helpUsageError(fmt.Sprintf("flag --%s requires a value", name))
			}
			value, args = args[0], args[1:]
		}
		if err := sel.set(name, value); err != nil {
			return profileSelection{}, nil, err
		}
	}
	if err := sel.validate(); err != nil {
		return profileSelection{}, nil, err
	}
	return sel, args, nil
}

// leadingProfileFlag reports whether arg spells a selector flag, returning its
// name and any inline `=value`.
func leadingProfileFlag(arg string) (name, value string, hasValue, ok bool) {
	trimmed := strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")
	if trimmed == arg || trimmed == "" || strings.HasPrefix(trimmed, "-") {
		return "", "", false, false
	}
	name, value, hasValue = strings.Cut(trimmed, "=")
	if !slices.Contains(profileFlagNames, name) {
		return "", "", false, false
	}
	return name, value, hasValue, true
}

// resolveCommandWord classifies argv (selector flags already removed).
func resolveCommandWord(argv []string) invocationResolution {
	args := argv
	if len(args) == 0 {
		// A nil/empty argv is still the bare embedded invocation. Keep this
		// seam total for callers that construct argv rather than using os.Args.
		return invocationResolution{mode: modeLocal, remaining: args}
	}
	if len(args) < 2 {
		// Bare `mecatui` with no args: the canonical embedded invocation.
		return invocationResolution{mode: modeLocal, remaining: args[1:]}
	}
	first := args[1]

	if strings.HasPrefix(first, "-") {
		if first == helpLongFlag || first == "-h" {
			if len(args) != 2 {
				return invocationResolution{err: helpUsageError("help does not accept additional operands")}
			}
			return invocationResolution{helpIndex: true}
		}
		if (first == "--help-all" || first == "--help-flags") && len(args) != 2 {
			return invocationResolution{err: helpUsageError("help does not accept additional operands")}
		}
		for _, arg := range args[2:] {
			if arg == helpLongFlag || arg == "-h" {
				return invocationResolution{helpIndex: true}
			}
		}
		// A leading flag is the bare embedded invocation: `mecatui --workspace …`.
		return invocationResolution{mode: modeLocal, remaining: args[1:]}
	}

	commandArgs := []string(nil)
	if len(args) > 2 {
		commandArgs = args[2:]
	}
	if first == "help" {
		return resolveHelpCommand(commandArgs)
	}
	for _, command := range topLevelCommands {
		if first == command.name {
			if hasUnexpectedHelpOperands(command.name, commandArgs) {
				return invocationResolution{err: helpUsageError("help does not accept additional operands")}
			}
			return command.resolve(commandArgs)
		}
	}

	// Anything else is an unknown command — fail closed.
	return invocationResolution{err: unknownCommandError(first)}
}

// resolveHelpCommand maps the help meta-command to the catalogued command's own
// resolver with the equivalent --help tail. Help itself is not executable, so it
// has the one distinct top-level-index outcome.
func resolveHelpCommand(args []string) invocationResolution {
	if len(args) == 0 {
		return invocationResolution{helpIndex: true}
	}
	if len(args) != 1 {
		return invocationResolution{err: helpUsageError("help accepts at most one command")}
	}
	for _, command := range topLevelCommands {
		if args[0] == command.name {
			return command.resolve([]string{helpLongFlag})
		}
	}
	return invocationResolution{err: helpUsageError(fmt.Sprintf("unknown help target %q", args[0]))}
}

func helpUsageError(problem string) error {
	return fmt.Errorf("%s; run 'mecatui help' for the command index", problem)
}

func hasUnexpectedHelpOperands(command string, args []string) bool {
	if command == "connect" && len(args) > 2 && isHelpMetaFlag(args[1]) {
		return true
	}
	if command == "providers" && len(args) == 2 && args[0] == providerActionLogin && isHelpMetaFlag(args[1]) {
		return false
	}
	return len(args) > 1 && isHelpMetaFlag(args[0])
}

// extractProfileFlags strips profile selector flags from anywhere before `--`
// in args and returns the selection alongside the remaining arguments. Only
// safe for commands whose own flags take no values: `providers` actions other
// than login (whose only flags are the boolean `--no-login` and help).
// `providers login` takes valued flags and parses them with a FlagSet instead.
func extractProfileFlags(args []string) (profileSelection, []string, error) {
	var sel profileSelection
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		name, value, hasValue, ok := leadingProfileFlag(args[i])
		if !ok {
			rest = append(rest, args[i])
			continue
		}
		if !hasValue {
			if i+1 >= len(args) {
				return profileSelection{}, nil, helpUsageError(fmt.Sprintf("flag --%s requires a value", name))
			}
			i++
			value = args[i]
		}
		if err := sel.set(name, value); err != nil {
			return profileSelection{}, nil, err
		}
	}
	if err := sel.validate(); err != nil {
		return profileSelection{}, nil, err
	}
	return sel, rest, nil
}

func resolveRemoteLoginCommand(args []string) invocationResolution {
	sel, args, err := peelProfileFlags(args)
	if err != nil {
		return invocationResolution{err: err}
	}
	if len(args) == 1 && isHelpMetaFlag(args[0]) {
		return invocationResolution{mode: modeRemoteLogin, remaining: args, profile: sel}
	}
	if len(args) == 0 {
		return invocationResolution{err: errors.New("login: missing ADDRESS; usage: mecatui login ADDRESS")}
	}
	if strings.HasPrefix(args[0], "-") {
		return invocationResolution{err: fmt.Errorf("login: ADDRESS must immediately follow 'login' (got flag %q); usage: mecatui login ADDRESS", args[0])}
	}
	return invocationResolution{mode: modeRemoteLogin, address: args[0], remaining: args[1:], profile: sel}
}

func resolveRemoteLogoutCommand(args []string) invocationResolution {
	sel, args, err := peelProfileFlags(args)
	if err != nil {
		return invocationResolution{err: err}
	}
	if len(args) == 1 && isHelpMetaFlag(args[0]) {
		return invocationResolution{mode: modeRemoteLogout, remaining: args, profile: sel}
	}
	if len(args) == 0 {
		return invocationResolution{err: errors.New("logout: missing ADDRESS; usage: mecatui logout ADDRESS")}
	}
	if strings.HasPrefix(args[0], "-") {
		return invocationResolution{err: fmt.Errorf("logout: ADDRESS must immediately follow 'logout' (got flag %q); usage: mecatui logout ADDRESS", args[0])}
	}
	return invocationResolution{mode: modeRemoteLogout, address: args[0], remaining: args[1:], profile: sel}
}

const providerLoginUsage = "login PROVIDER [--no-browser] [--callback-port PORT] [--credential-store auto|keyring|file]"

func resolveProvidersCommand(args []string) invocationResolution {
	const usage = "providers: usage: mecatui providers [status [PROVIDER] | setup [PROVIDER] | add PROVIDER [--no-login] | " + providerLoginUsage + " | logout PROVIDER | set-default PROVIDER [MODEL] | remove PROVIDER]"
	leading, args, err := peelProfileFlags(args)
	if err != nil {
		return invocationResolution{err: err}
	}
	if len(args) > 0 && args[0] == providerActionLogin {
		return resolveProviderLoginCommand(leading, args[1:])
	}
	trailing, args, err := extractProfileFlags(args)
	if err != nil {
		return invocationResolution{err: err}
	}
	sel, err := mergeProfileSelection(leading, trailing)
	if err != nil {
		return invocationResolution{err: err}
	}
	res := resolveProvidersArgs(args, usage)
	if res.err != nil {
		return res
	}
	res.profile = sel
	return res
}

// providerLoginOptions are the parsed `providers login PROVIDER` flags. The
// *Set bits record explicit presence so a provider that does not support a
// flag rejects it even when given its default value.
type providerLoginOptions struct {
	noBrowser          bool
	callbackPort       int
	callbackPortSet    bool
	credentialStore    credentialbackend.Mode
	credentialStoreSet bool
}

// validateProviderLoginOptions checks the loopback-port and credential-store
// flag values and returns the typed credential custody mode.
func validateProviderLoginOptions(port int, rawStore string) (credentialbackend.Mode, error) {
	if port != 0 && (port < 1024 || port > 65535) {
		return "", fmt.Errorf("providers login: --callback-port must be 0 or between 1024 and 65535 (got %d)", port)
	}
	mode, err := credentialbackend.ParseMode(rawStore)
	if err != nil {
		return "", fmt.Errorf("providers login: --%w (got %q)", err, providerDisplay(rawStore))
	}
	return mode, nil
}

// resolveProviderLoginCommand parses `login [SELECTORS] PROVIDER [FLAGS]`.
// Profile selectors may appear before PROVIDER and among the trailing flags;
// every placement merges with leading, and a repeated selector fails.
func resolveProviderLoginCommand(leading profileSelection, args []string) invocationResolution {
	const usage = "usage: mecatui providers " + providerLoginUsage
	mid, rest, err := peelProfileFlags(args)
	if err != nil {
		return invocationResolution{err: err}
	}
	sel, err := mergeProfileSelection(leading, mid)
	if err != nil {
		return invocationResolution{err: err}
	}
	help := invocationResolution{mode: modeProviderCredential, providerAction: providerActionLogin, remaining: []string{helpLongFlag}, profile: sel}
	if len(rest) == 1 && isHelpMetaFlag(rest[0]) {
		return help
	}
	if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
		return invocationResolution{err: errors.New("providers login: missing PROVIDER; " + usage)}
	}
	provider := rest[0]
	var trailing profileSelection
	var opts providerLoginOptions
	var rawStore string
	fs := flag.NewFlagSet("providers login", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerProfileFlags(fs, &trailing)
	fs.BoolVar(&opts.noBrowser, "no-browser", false, "")
	fs.IntVar(&opts.callbackPort, "callback-port", 0, "")
	fs.StringVar(&rawStore, "credential-store", string(credentialbackend.ModeAuto), "")
	if err := fs.Parse(rest[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			help.providerName = provider
			return help
		}
		return invocationResolution{err: fmt.Errorf("providers login: %w; %s", err, usage)}
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "callback-port":
			opts.callbackPortSet = true
		case "credential-store":
			opts.credentialStoreSet = true
		}
	})
	// Validate values before operands: `--credential-store --profile work`
	// consumes "--profile" as the store value and must fail on it.
	mode, err := validateProviderLoginOptions(opts.callbackPort, rawStore)
	if err != nil {
		return invocationResolution{err: err}
	}
	opts.credentialStore = mode
	if fs.NArg() != 0 {
		return invocationResolution{err: fmt.Errorf("providers login: unexpected argument %q; %s", providerDisplay(fs.Arg(0)), usage)}
	}
	sel, err = mergeProfileSelection(sel, trailing)
	if err != nil {
		return invocationResolution{err: err}
	}
	return invocationResolution{mode: modeProviderCredential, providerAction: providerActionLogin, providerName: provider, profile: sel, loginOpts: opts}
}

func resolveProvidersArgs(args []string, usage string) invocationResolution {
	if len(args) == 1 && isHelpMetaFlag(args[0]) {
		return invocationResolution{mode: modeProviderStatus, remaining: args}
	}
	if len(args) == 0 {
		return invocationResolution{mode: modeProviderStatus, providerAction: providerActionStatus}
	}
	if len(args) == 2 && args[0] == providerActionStatus && isHelpMetaFlag(args[1]) {
		return invocationResolution{mode: modeProviderStatus, providerAction: providerActionStatus, remaining: args[1:]}
	}
	if args[0] == providerActionStatus && len(args) <= 2 && (len(args) == 1 || !strings.HasPrefix(args[1], "-")) {
		endpoint := ""
		if len(args) == 2 {
			endpoint = args[1]
		}
		return invocationResolution{mode: modeProviderStatus, providerAction: providerActionStatus, providerName: endpoint}
	}
	if res, ok := resolveProviderSetupCommand(args); ok {
		return res
	}
	if res, ok := resolveProviderAddCommand(args); ok {
		return res
	}
	if res, ok := resolveProviderRemoveCommand(args); ok {
		return res
	}
	if res, ok := resolveProviderSetDefaultCommand(args); ok {
		return res
	}
	if res, ok := resolveProviderCredentialCommand(args); ok {
		return res
	}
	return invocationResolution{err: errors.New(usage)}
}

func resolveProviderSetupCommand(args []string) (invocationResolution, bool) {
	if len(args) == 1 && args[0] == providerActionSetup {
		return invocationResolution{mode: modeProviderSetup, providerAction: providerActionSetup}, true
	}
	if len(args) == 2 && args[0] == providerActionSetup && !strings.HasPrefix(args[1], "-") {
		return invocationResolution{mode: modeProviderSetup, providerAction: providerActionSetup, providerName: args[1]}, true
	}
	if len(args) == 2 && args[0] == providerActionSetup && isHelpMetaFlag(args[1]) {
		return invocationResolution{mode: modeProviderSetup, providerAction: providerActionSetup, remaining: args[1:]}, true
	}
	return invocationResolution{}, false
}

func resolveProviderAddCommand(args []string) (invocationResolution, bool) {
	if len(args) == 2 && args[0] == providerActionAdd && isHelpMetaFlag(args[1]) {
		return invocationResolution{mode: modeProviderAdd, providerAction: providerActionAdd, remaining: args[1:]}, true
	}
	if len(args) < 2 || args[0] != providerActionAdd || strings.HasPrefix(args[1], "-") {
		return invocationResolution{}, false
	}
	if len(args) == 2 || (len(args) == 3 && args[2] == "--no-login") {
		return invocationResolution{mode: modeProviderAdd, providerAction: providerActionAdd, providerName: args[1], remaining: args[2:]}, true
	}
	return invocationResolution{}, false
}

func resolveProviderRemoveCommand(args []string) (invocationResolution, bool) {
	if len(args) == 2 && args[0] == providerActionRemove && isHelpMetaFlag(args[1]) {
		return invocationResolution{mode: modeProviderRemove, providerAction: providerActionRemove, remaining: args[1:]}, true
	}
	if len(args) != 2 || args[0] != providerActionRemove || strings.HasPrefix(args[1], "-") {
		return invocationResolution{}, false
	}
	return invocationResolution{mode: modeProviderRemove, providerAction: providerActionRemove, providerName: args[1]}, true
}

func resolveProviderSetDefaultCommand(args []string) (invocationResolution, bool) {
	if len(args) == 2 && args[0] == providerActionSetDefault && isHelpMetaFlag(args[1]) {
		return invocationResolution{mode: modeProviderSetDefault, providerAction: providerActionSetDefault, remaining: args[1:]}, true
	}
	if len(args) < 2 || len(args) > 3 || args[0] != providerActionSetDefault || strings.HasPrefix(args[1], "-") {
		return invocationResolution{}, false
	}
	if len(args) == 3 && strings.HasPrefix(args[2], "-") {
		return invocationResolution{}, false
	}
	return invocationResolution{mode: modeProviderSetDefault, providerAction: providerActionSetDefault, providerName: args[1], remaining: args[2:]}, true
}

func resolveProviderCredentialCommand(args []string) (invocationResolution, bool) {
	// login is parsed by resolveProviderLoginCommand.
	if len(args) != 2 || args[0] != providerActionLogout {
		return invocationResolution{}, false
	}
	if isHelpMetaFlag(args[1]) {
		return invocationResolution{mode: modeProviderCredential, providerAction: args[0], remaining: args[1:]}, true
	}
	if strings.HasPrefix(args[1], "-") {
		return invocationResolution{}, false
	}
	return invocationResolution{mode: modeProviderCredential, providerAction: args[0], providerName: args[1]}, true
}

// resolveConnectCommand preserves connect's special grammar: ADDRESS must
// immediately follow the command (after any profile selectors), except that
// its help meta-flags may omit it.
func resolveConnectCommand(args []string) invocationResolution {
	sel, args, err := peelProfileFlags(args)
	if err != nil {
		return invocationResolution{err: err}
	}
	if len(args) == 0 {
		return invocationResolution{err: connectUsageError(args)}
	}
	if strings.HasPrefix(args[0], "-") && !isHelpMetaFlag(args[0]) {
		return invocationResolution{err: connectUsageError(args)}
	}
	if isHelpMetaFlag(args[0]) {
		// Help requests need no ADDRESS; parseTransportFlags renders connect help.
		return invocationResolution{mode: modeConnect, remaining: args, profile: sel}
	}
	remaining := args[1:]
	browseSessions := len(remaining) > 0 && remaining[0] == "sessions"
	if browseSessions {
		remaining = remaining[1:]
	}
	if len(remaining) > 0 && remaining[0] == "debug" {
		res := resolveDebugCommand(modeConnect, args[0], remaining[1:])
		if res.err != nil {
			return res
		}
		merged, err := mergeProfileSelection(sel, res.profile)
		if err != nil {
			return invocationResolution{err: err}
		}
		res.profile = merged
		return res
	}
	return invocationResolution{
		mode:           modeConnect,
		address:        args[0],
		browseSessions: browseSessions,
		remaining:      remaining,
		profile:        sel,
	}
}

func resolveDebugCommand(mode transportMode, address string, args []string) invocationResolution {
	sel, args, err := peelProfileFlags(args)
	if err != nil {
		return invocationResolution{err: err}
	}
	if len(args) == 1 && isHelpMetaFlag(args[0]) {
		return invocationResolution{mode: mode, address: address, debugHelp: true, profile: sel}
	}
	if len(args) == 0 || args[0] == "" {
		return invocationResolution{err: helpUsageError("debug requires TARGET")}
	}
	return invocationResolution{mode: mode, address: address, debugTarget: args[0], remaining: args[1:], profile: sel}
}

// isHelpMetaFlag reports whether arg is one of the help meta-flags (--help/-h/
// --help-all) that bypass the connect ADDRESS requirement so `mecatui connect
// --help` renders help instead of failing on the missing ADDRESS.
func isHelpMetaFlag(arg string) bool {
	switch arg {
	case helpLongFlag, "-h", "--help-all":
		return true
	}
	return false
}

// writeCommandSummary renders every named command from the catalog and its
// concrete command-specific help route. Each synopsis is followed by a softly
// wrapped, indented description to keep the command index readable at the usual
// help width.
func writeCommandSummary(out io.Writer) {
	const descriptionIndent = "    "
	const helpWidth = 80

	_, _ = fmt.Fprintln(out, "Commands:")
	for _, command := range topLevelCommands {
		_, _ = fmt.Fprintf(out, "  %s\n", command.synopsis)
		writeSoftWrapped(out, descriptionIndent, command.purpose, helpWidth)
	}
	_, _ = fmt.Fprintln(out, "\nCommand-specific help:")
	for _, command := range topLevelCommands {
		_, _ = fmt.Fprintf(out, "  mecatui %s --help\n", command.name)
	}
}

func writeSoftWrapped(out io.Writer, indent, text string, width int) {
	line := indent
	for _, word := range strings.Fields(text) {
		if len(line) > len(indent) && len(line)+1+len(word) > width {
			_, _ = fmt.Fprintln(out, line)
			line = indent
		}
		if len(line) > len(indent) {
			line += " "
		}
		line += word
	}
	_, _ = fmt.Fprintln(out, line)
}

// writeTopLevelHelp renders the concise command index used by the top-level help
// spellings and after a leading-word usage error.
func writeTopLevelHelp(out io.Writer) {
	_, _ = fmt.Fprintln(out, "Usage: mecatui [flags]")
	_, _ = fmt.Fprintln(out, "       mecatui debug TARGET [flags]")
	_, _ = fmt.Fprintln(out, "       mecatui connect ADDRESS debug TARGET [flags]")
	_, _ = fmt.Fprintln(out, "       mecatui <command> [flags]")
	_, _ = fmt.Fprintln(out)
	_, _ = fmt.Fprintln(out, "Run mecatui with no command to start an embedded server and open the TUI.")
	_, _ = fmt.Fprintln(out, "Select a profile with --profile NAME on any command: mecatui --profile NAME providers.")
	_, _ = fmt.Fprintln(out)
	writeCommandSummary(out)
	_, _ = fmt.Fprintln(out, "\nHelp:")
	_, _ = fmt.Fprintln(out, "  mecatui help COMMAND    show help for a command")
	_, _ = fmt.Fprintln(out, "  mecatui --help-flags    show common embedded-server flags")
	_, _ = fmt.Fprintln(out, "  mecatui --help-all      show all embedded-server flags")
	_, _ = fmt.Fprintln(out, "  mecatui --version       print the version")
}

// writeDebugHelp renders the debug command contract without falling through to
// the generic transport flag reference.
func writeDebugHelp(out io.Writer, connect bool) {
	usage := "mecatui debug TARGET [flags]"
	if connect {
		usage = "mecatui connect ADDRESS debug TARGET [flags]"
	}
	_, _ = fmt.Fprintf(out, "Usage: %s\n\n", usage)
	_, _ = fmt.Fprintln(out, "Diagnose the session identified by TARGET.")
	_, _ = fmt.Fprintln(out, "TARGET may be a full session ID or the short handle shown in mecatui.")
	_, _ = fmt.Fprintln(out, "Full IDs are used as-is; a unique short handle is resolved automatically.")
	_, _ = fmt.Fprintln(out, "If a short handle matches more than one session, use /session to copy the full ID.")
	_, _ = fmt.Fprintln(out, "If no short handle matches, TARGET is treated as a full session ID.")
}

// unknownCommandError builds the concise error message for an unknown leading bare word.
// main appends the command summary once for usageErrorTrailer errors.
func unknownCommandError(arg string) error {
	return fmt.Errorf("unknown command %q", arg)
}

// connectUsageError builds the error message for a bare/flag-first `connect`
// invocation. connect REQUIRES an ADDRESS immediately after the command word.
func connectUsageError(args []string) error {
	if len(args) > 0 && strings.HasPrefix(args[0], "-") {
		return fmt.Errorf("connect: ADDRESS must immediately follow 'connect' (got flag %q); usage: mecatui connect ADDRESS [flags]", args[0])
	}
	return errors.New("connect: missing ADDRESS; usage: mecatui connect ADDRESS [flags]")
}
