// Profile selection for the mecatui binary: a PURE resolver from the CLI
// selector flags (--profile, --config-dir, --state-dir, --data-dir) and their
// MECATL_* environment twins to one set of on-disk locations.
//
// Three modes exist:
//
//   - default: no selector. Every path is exactly where mecatui has always put
//     it, so existing installs are untouched.
//   - named (--profile NAME): a fully isolated tree under
//     <xdg-config|state|data>/mecatl/profiles/NAME. "--profile default" is an
//     explicit alias for default mode; it never creates profiles/default.
//   - custom (--config-dir + --state-dir + --data-dir, all three together): the
//     named layout rooted at operator-chosen, symlink-canonicalized directories.
//     Explicit directories inside a workspace checkout are deliberately allowed.
//
// Named and custom profiles share one leaf layout:
//
//	ConfigDir  settings.yaml auth.yaml chatgpt/ soul.md trust.yaml usermodel/
//	           skills/ agents/ rules/ agents-memory/ clientauth-*.json
//	StateDir   models.yaml sessions/ provider-oidc/ mecatui.log
//	DataDir    memory/
//
// The default layout is the legacy one and is NOT a single tree: models.yaml and
// sessions live under <xdg-state>/mecatui, while provider-oidc and mecatui.log
// live under <xdg-state>/mecatl. For that reason profilePaths.StateDir and
// DataDir are empty in default mode and callers must go through the methods.
//
// Default-profile clientauth and project memory deliberately keep resolving
// through adrg/xdg (the roots passed as adrgConfigHome/adrgDataHome), which is
// ~/Library/Application Support on macOS when XDG_* is unset. Switching them to
// xdgconfig would silently orphan existing macOS users' saved remote logins and
// project memory. Named and custom profiles are new, so they use xdgconfig
// (~/.config, ~/.local/state, ~/.local/share) for every location, consistently.
//
// Intentionally shared across profiles (host-global, not profile-scoped):
// <xdg-config>/mecatui/settings.yaml and themes, <xdg-state>/mecatl/{telemetry-id,
// first-value-recorded}, the ToolHive connection, and the microVM manager.
//
// The resolver does no I/O except path canonicalization of explicit directories;
// it never creates directories.

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/stacklok/mecatl/cmd/mecatui/customization"
	"github.com/stacklok/mecatl/internal/adapter/authfile"
	"github.com/stacklok/mecatl/internal/adapter/permconfig"
	"github.com/stacklok/mecatl/internal/adapter/xdgconfig"
	"github.com/stacklok/mecatl/internal/cliconfig"
)

// profileMode is the layout selected by the profile flags.
type profileMode string

const (
	profileModeDefault profileMode = "default"
	profileModeNamed   profileMode = "named"
	profileModeCustom  profileMode = "custom"

	// profileDefaultName is the explicit alias for default mode.
	profileDefaultName = "default"

	envProfile   = "MECATL_PROFILE"
	envConfigDir = "MECATL_CONFIG_DIR"
	envStateDir  = "MECATL_STATE_DIR"
	envDataDir   = "MECATL_DATA_DIR"

	flagProfile   = "profile"
	flagConfigDir = "config-dir"
	flagStateDir  = "state-dir"
	flagDataDir   = "data-dir"
)

// profileFlagNames are the selector flag names, in the order used for messages.
var profileFlagNames = []string{flagProfile, flagConfigDir, flagStateDir, flagDataDir}

var profileFlagEnv = map[string]string{
	flagProfile:   envProfile,
	flagConfigDir: envConfigDir,
	flagStateDir:  envStateDir,
	flagDataDir:   envDataDir,
}

var profileNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// profileSelection is the raw, unvalidated selector flags from one command line
// plus presence bits (an explicit empty value is "set" and later rejected).
type profileSelection struct {
	Profile   string
	ConfigDir string
	StateDir  string
	DataDir   string

	ProfileSet   bool
	ConfigDirSet bool
	StateDirSet  bool
	DataDirSet   bool
}

func (s *profileSelection) field(name string) (*string, *bool) {
	switch name {
	case flagProfile:
		return &s.Profile, &s.ProfileSet
	case flagConfigDir:
		return &s.ConfigDir, &s.ConfigDirSet
	case flagStateDir:
		return &s.StateDir, &s.StateDirSet
	case flagDataDir:
		return &s.DataDir, &s.DataDirSet
	}
	return nil, nil
}

// set records one selector flag and rejects a repeat of the same flag.
func (s *profileSelection) set(name, value string) error {
	v, isSet := s.field(name)
	if v == nil {
		return fmt.Errorf("unknown profile selector --%s", name)
	}
	if *isSet {
		return fmt.Errorf("--%s was specified more than once", name)
	}
	*v, *isSet = value, true
	return nil
}

func (s profileSelection) dirsSet() bool {
	return s.ConfigDirSet || s.StateDirSet || s.DataDirSet
}

// any reports whether any selector flag was given.
func (s profileSelection) any() bool { return s.ProfileSet || s.dirsSet() }

// args renders the given selector flags back into leading command-line form.
func (s profileSelection) args() []string {
	var out []string
	for _, name := range profileFlagNames {
		if v, isSet := s.field(name); *isSet {
			out = append(out, "--"+name+"="+*v)
		}
	}
	return out
}

// validate rejects flag combinations that are wrong regardless of environment.
func (s profileSelection) validate() error {
	if s.ProfileSet && s.dirsSet() {
		return errors.New("--profile cannot be combined with --config-dir, --state-dir, or --data-dir")
	}
	return nil
}

// mergeProfileSelection combines selectors given before the command word with
// those parsed from the trailing flags. A selector may appear only once overall.
func mergeProfileSelection(leading, trailing profileSelection) (profileSelection, error) {
	merged := leading
	for _, name := range profileFlagNames {
		mv, mSet := merged.field(name)
		tv, tSet := trailing.field(name)
		if !*tSet {
			continue
		}
		if *mSet {
			return profileSelection{}, fmt.Errorf("--%s was specified more than once (before and after the command)", name)
		}
		*mv, *mSet = *tv, true
	}
	if err := merged.validate(); err != nil {
		return profileSelection{}, err
	}
	return merged, nil
}

// profilePaths is the resolved location set for one invocation. Consumers use
// the methods rather than joining paths themselves.
//
// Mode is "default", "named", or "custom". Name is set only for "named". For
// named/custom, ConfigDir/StateDir/DataDir are the three roots. For default,
// ConfigDir is the conventional mecatl config dir (possibly "" when no home
// resolves) while StateDir and DataDir are always "" (see the file comment).
type profilePaths struct {
	Mode      profileMode
	Name      string
	ConfigDir string
	StateDir  string
	DataDir   string

	env xdgconfig.ResolveEnv
	// Default-mode roots; unused otherwise.
	defaultStateBase string // xdgconfig.UserStateDir
	defaultAuthDir   string // <adrg config home>/mecatl
	defaultMemoryDir string // <adrg data home>/mecatui/memory
}

func (p profilePaths) isDefault() bool { return p.Mode == profileModeDefault }

func (p profilePaths) customizationProfile() customization.Profile {
	mode := string(p.Mode)
	if mode == "" {
		mode = string(profileModeDefault)
	}
	return customization.Profile{
		Mode:      mode,
		Name:      p.Name,
		ConfigDir: p.ConfigDir,
		StateDir:  p.StateDir,
		DataDir:   p.DataDir,
	}
}

func joinIfSet(base string, elem ...string) string {
	if base == "" {
		return ""
	}
	return filepath.Join(append([]string{base}, elem...)...)
}

// ResolveEnv returns the base environment with the profile's config directory
// override applied, for every adapter resolver that takes an xdgconfig.ResolveEnv.
func (p profilePaths) ResolveEnv() xdgconfig.ResolveEnv {
	env := p.env
	if !p.isDefault() {
		env.ConfigDir = p.ConfigDir
	}
	return env
}

// AppConfigDir is the value for app.Config.ConfigDir: "" in default mode so the
// app keeps its exact default resolution.
func (p profilePaths) AppConfigDir() string {
	if p.isDefault() {
		return ""
	}
	return p.ConfigDir
}

func (p profilePaths) SettingsPath() string {
	return joinIfSet(p.ConfigDir, permconfig.SettingsFileName)
}
func (p profilePaths) AuthPath() string { return joinIfSet(p.ConfigDir, authfile.AuthFileName) }

func (p profilePaths) ModelsStatePath() string {
	if p.isDefault() {
		return joinIfSet(p.defaultStateBase, stateSubpath)
	}
	return joinIfSet(p.StateDir, "models.yaml")
}

// SessionsRootDir is the root under which per-workspace session stores live.
func (p profilePaths) SessionsRootDir() string {
	if p.isDefault() {
		return joinIfSet(p.defaultStateBase, "mecatui", "sessions")
	}
	return joinIfSet(p.StateDir, "sessions")
}

func (p profilePaths) ProviderOIDCDir() string {
	if p.isDefault() {
		return joinIfSet(p.defaultStateBase, "mecatl", "provider-oidc")
	}
	return joinIfSet(p.StateDir, "provider-oidc")
}

// ChatGPTRoot is the Sign in with ChatGPT store root, the same location
// provider inspection and embedded composition use.
func (p profilePaths) ChatGPTRoot() string {
	return cliconfig.DefaultChatGPTRoot(p.ResolveEnv())
}

func (p profilePaths) DiagLogPath() string {
	if p.isDefault() {
		return resolveDiagLogPath(p.env)
	}
	return joinIfSet(p.StateDir, "mecatui.log")
}

// MemoryRootDir is the root under which per-project memory stores live.
func (p profilePaths) MemoryRootDir() string {
	if p.isDefault() {
		return p.defaultMemoryDir
	}
	return joinIfSet(p.DataDir, "memory")
}

// ClientAuthDir is the directory holding clientauth-*.json remote enrolments.
func (p profilePaths) ClientAuthDir() string {
	if p.isDefault() {
		return p.defaultAuthDir
	}
	return p.ConfigDir
}

// SelectorHint is the flag text that re-selects this profile, for setup hints:
// "" for default, "--profile NAME" for named, the dir triple for custom.
func (p profilePaths) SelectorHint() string {
	switch p.Mode {
	case profileModeNamed:
		return "--profile " + p.Name
	case profileModeCustom:
		return "--config-dir " + shellQuote(p.ConfigDir) + " --state-dir " + shellQuote(p.StateDir) + " --data-dir " + shellQuote(p.DataDir)
	}
	return ""
}

// ProvidersCommand formats a `mecatui [...] providers [...]` hint targeting
// this profile, or bare `mecatui providers [...]` for default.
func (p profilePaths) ProvidersCommand(subcommand string) string {
	cmd := "mecatui"
	if hint := p.SelectorHint(); hint != "" {
		cmd += " " + hint
	}
	cmd += " providers"
	if subcommand != "" {
		cmd += " " + subcommand
	}
	return cmd
}

// LoginCommand formats a `mecatui [...] login [...]` hint targeting this
// profile, or bare `mecatui login [...]` for default.
func (p profilePaths) LoginCommand(target string) string {
	cmd := "mecatui"
	if hint := p.SelectorHint(); hint != "" {
		cmd += " " + hint
	}
	cmd += " login"
	if target != "" {
		cmd += " " + target
	}
	return cmd
}

// shellQuote single-quotes s for POSIX sh unless it is already safe bare.
func shellQuote(s string) string {
	safe := s != ""
	for _, r := range s {
		if !isShellSafeRune(r) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func isShellSafeRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune("/._-+:=@%,", r)
}

// resolveProfilePaths maps the CLI selection plus MECATL_* environment onto
// profilePaths. env supplies both the MECATL_* variables and the XDG bases;
// adrgConfigHome/adrgDataHome are the legacy adrg/xdg roots kept for the default
// profile's clientauth and memory. Production passes xdgconfig.OSEnv, xdg.ConfigHome
// and xdg.DataHome.
//
// Precedence: a CLI selector outranks the environment, and CLI --profile (or
// default) discards MECATL_*_DIR while any CLI dir flag discards MECATL_PROFILE.
// With no CLI selector, MECATL_PROFILE together with any MECATL_*_DIR is an error.
func resolveProfilePaths(sel profileSelection, env xdgconfig.ResolveEnv, adrgConfigHome, adrgDataHome string) (profilePaths, error) {
	if err := sel.validate(); err != nil {
		return profilePaths{}, err
	}
	switch {
	case sel.ProfileSet:
		return resolveNamedProfile(sel.Profile, "--profile", env, adrgConfigHome, adrgDataHome)
	case sel.dirsSet():
		// MECATL_PROFILE is outranked by the CLI dir flags and not even read.
		envDirs, err := profileEnvSelection(env, profileFlagNames[1:]...)
		if err != nil {
			return profilePaths{}, err
		}
		return resolveCustomProfile(sel, envDirs, env)
	}
	envSel, err := profileEnvSelection(env, profileFlagNames...)
	if err != nil {
		return profilePaths{}, err
	}
	switch {
	case envSel.ProfileSet && envSel.dirsSet():
		return profilePaths{}, fmt.Errorf("%s cannot be combined with %s, %s, or %s", envProfile, envConfigDir, envStateDir, envDataDir)
	case envSel.ProfileSet:
		return resolveNamedProfile(envSel.Profile, envProfile, env, adrgConfigHome, adrgDataHome)
	case envSel.dirsSet():
		return resolveCustomProfile(profileSelection{}, envSel, env)
	}
	return defaultProfilePaths(env, adrgConfigHome, adrgDataHome), nil
}

// profileEnvSelection reads the MECATL_* twins of the named selector flags. An
// empty variable is unset; a whitespace-only one is a configuration error.
func profileEnvSelection(env xdgconfig.ResolveEnv, names ...string) (profileSelection, error) {
	var sel profileSelection
	for _, name := range names {
		envName := profileFlagEnv[name]
		value := env.Getenv(envName)
		if value == "" {
			continue
		}
		if strings.TrimSpace(value) == "" {
			return profileSelection{}, fmt.Errorf("%s is set but blank", envName)
		}
		if err := sel.set(name, value); err != nil {
			return profileSelection{}, err
		}
	}
	return sel, nil
}

func defaultProfilePaths(env xdgconfig.ResolveEnv, adrgConfigHome, adrgDataHome string) profilePaths {
	return profilePaths{
		Mode:             profileModeDefault,
		ConfigDir:        xdgconfig.AppConfigDir(env),
		env:              env,
		defaultStateBase: xdgconfig.UserStateDir(env),
		defaultAuthDir:   joinIfSet(adrgConfigHome, "mecatl"),
		defaultMemoryDir: joinIfSet(adrgDataHome, "mecatui", "memory"),
	}
}

func resolveNamedProfile(name, source string, env xdgconfig.ResolveEnv, adrgConfigHome, adrgDataHome string) (profilePaths, error) {
	if name == profileDefaultName {
		return defaultProfilePaths(env, adrgConfigHome, adrgDataHome), nil
	}
	if !profileNamePattern.MatchString(name) {
		return profilePaths{}, fmt.Errorf("invalid profile name %q from %s: use %q or 1-63 characters of lowercase letters, digits, '_' and '-', starting with a letter or digit", name, source, profileDefaultName)
	}
	roots := []struct {
		what, base string
	}{
		{"config", xdgconfig.UserConfigDir(env)},
		{"state", xdgconfig.UserStateDir(env)},
		{"data", xdgconfig.UserDataDir(env)},
	}
	for _, r := range roots {
		if r.base == "" {
			return profilePaths{}, fmt.Errorf("cannot resolve the user %s directory for profile %q: set $XDG_%s_HOME or HOME", r.what, name, strings.ToUpper(r.what))
		}
		// A relative base would anchor the profile tree (and its 0700 mkdirs) at
		// the launch directory, which may be an untrusted checkout (CWE-426).
		if !filepath.IsAbs(r.base) {
			return profilePaths{}, fmt.Errorf("the user %s directory %q for profile %q is not absolute: set $XDG_%s_HOME and HOME to absolute paths", r.what, r.base, name, strings.ToUpper(r.what))
		}
	}
	leaf := func(base string) string { return filepath.Join(base, "mecatl", "profiles", name) }
	return profilePaths{
		Mode:      profileModeNamed,
		Name:      name,
		ConfigDir: leaf(roots[0].base),
		StateDir:  leaf(roots[1].base),
		DataDir:   leaf(roots[2].base),
		env:       env,
	}, nil
}

// resolveCustomProfile combines CLI dir flags with MECATL_*_DIR (CLI wins per
// directory) and requires all three.
func resolveCustomProfile(cli, envSel profileSelection, env xdgconfig.ResolveEnv) (profilePaths, error) {
	var resolved [3]string
	var missing []string
	for i, name := range profileFlagNames[1:] {
		value, source, ok := pickProfileDir(name, cli, envSel)
		if !ok {
			missing = append(missing, fmt.Sprintf("--%s (or %s)", name, profileFlagEnv[name]))
			continue
		}
		if strings.TrimSpace(value) == "" {
			return profilePaths{}, fmt.Errorf("%s must not be empty", source)
		}
		canonical, err := canonicalizeProfileDir(value)
		if err != nil {
			return profilePaths{}, fmt.Errorf("%s: %w", source, err)
		}
		resolved[i] = canonical
	}
	if len(missing) > 0 {
		return profilePaths{}, fmt.Errorf("explicit profile directories must be given together: missing %s; set all of --config-dir, --state-dir, and --data-dir, or use --profile NAME", strings.Join(missing, ", "))
	}
	return profilePaths{
		Mode:      profileModeCustom,
		ConfigDir: resolved[0],
		StateDir:  resolved[1],
		DataDir:   resolved[2],
		env:       env,
	}, nil
}

func pickProfileDir(name string, cli, envSel profileSelection) (value, source string, ok bool) {
	if v, set := cli.field(name); *set {
		return *v, "--" + name, true
	}
	if v, set := envSel.field(name); *set {
		return *v, profileFlagEnv[name], true
	}
	return "", "", false
}

// canonicalizeProfileDir returns an absolute, symlink-resolved path. The path
// need not exist: the deepest existing ancestor is resolved and the remaining
// segments are re-appended, so differently-spelled paths to the same place yield
// one identity (and one provider-oidc keyring hash). A dangling symlink is an
// error rather than a literal segment, since its identity would change once the
// target appears.
func canonicalizeProfileDir(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	existing := abs
	var tail []string
	for {
		resolved, err := filepath.EvalSymlinks(existing)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if _, lerr := os.Lstat(existing); lerr == nil {
			return "", fmt.Errorf("%s is a dangling symlink", existing)
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return "", err
		}
		tail = append(tail, filepath.Base(existing))
		existing = parent
	}
}
