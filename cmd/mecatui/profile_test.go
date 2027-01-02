package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/cmd/mecatui/customization"
	"github.com/stacklok/mecatl/internal/adapter/xdgconfig"
)

// profileTestEnv is a fully fake environment: the resolver must not read the
// real process environment or home directory.
func profileTestEnv(vars map[string]string) xdgconfig.ResolveEnv {
	return xdgconfig.ResolveEnv{
		Getenv:      func(key string) string { return vars[key] },
		UserHomeDir: func() (string, error) { return "/home/tester", nil },
	}
}

var profileXDGVars = map[string]string{
	"XDG_CONFIG_HOME": "/xdg/config",
	"XDG_STATE_HOME":  "/xdg/state",
	"XDG_DATA_HOME":   "/xdg/data",
}

func profileEnvWith(extra map[string]string) xdgconfig.ResolveEnv {
	vars := map[string]string{}
	for k, v := range profileXDGVars {
		vars[k] = v
	}
	for k, v := range extra {
		vars[k] = v
	}
	return profileTestEnv(vars)
}

const (
	testAdrgConfig = "/adrg/config"
	testAdrgData   = "/adrg/data"
)

func resolveForTest(sel profileSelection, extraEnv map[string]string) (profilePaths, error) {
	return resolveProfilePaths(sel, profileEnvWith(extraEnv), testAdrgConfig, testAdrgData)
}

func selOf(t *testing.T, pairs ...string) profileSelection {
	t.Helper()
	var sel profileSelection
	for i := 0; i < len(pairs); i += 2 {
		if err := sel.set(pairs[i], pairs[i+1]); err != nil {
			t.Fatal(err)
		}
	}
	return sel
}

func TestProfileDefaultPaths(t *testing.T) {
	p, err := resolveForTest(profileSelection{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.Mode != profileModeDefault || p.Name != "" || p.StateDir != "" || p.DataDir != "" {
		t.Fatalf("default paths = %+v", p)
	}
	for name, tc := range map[string][2]string{
		"ConfigDir":       {p.ConfigDir, "/xdg/config/mecatl"},
		"SettingsPath":    {p.SettingsPath(), "/xdg/config/mecatl/settings.yaml"},
		"AuthPath":        {p.AuthPath(), "/xdg/config/mecatl/auth.yaml"},
		"ModelsStatePath": {p.ModelsStatePath(), "/xdg/state/mecatui/models.yaml"},
		"SessionsRoot":    {p.SessionsRootDir(), "/xdg/state/mecatui/sessions"},
		"ProviderOIDC":    {p.ProviderOIDCDir(), "/xdg/state/mecatl/provider-oidc"},
		"DiagLog":         {p.DiagLogPath(), "/xdg/state/mecatl/mecatui.log"},
		"MemoryRoot":      {p.MemoryRootDir(), "/adrg/data/mecatui/memory"},
		"ClientAuth":      {p.ClientAuthDir(), "/adrg/config/mecatl"},
	} {
		if tc[0] != filepath.FromSlash(tc[1]) {
			t.Errorf("%s = %q, want %q", name, tc[0], tc[1])
		}
	}
	if p.AppConfigDir() != "" || p.SelectorHint() != "" {
		t.Errorf("default AppConfigDir/SelectorHint = %q/%q, want empty", p.AppConfigDir(), p.SelectorHint())
	}
	if p.ResolveEnv().ConfigDir != "" {
		t.Errorf("default ResolveEnv must not override ConfigDir")
	}
	wantProfile := customization.Profile{
		Mode:      "default",
		ConfigDir: filepath.FromSlash("/xdg/config/mecatl"),
	}
	if got := p.customizationProfile(); got != wantProfile {
		t.Errorf("default customizationProfile = %#v, want %#v", got, wantProfile)
	}
}

func TestProfileDefaultDegradedWithoutHome(t *testing.T) {
	env := xdgconfig.ResolveEnv{
		Getenv:      func(string) string { return "" },
		UserHomeDir: func() (string, error) { return "", errors.New("no home") },
	}
	p, err := resolveProfilePaths(profileSelection{}, env, "", "")
	if err != nil {
		t.Fatalf("default mode must not fail without a home: %v", err)
	}
	for _, got := range []string{p.ConfigDir, p.SettingsPath(), p.ModelsStatePath(), p.SessionsRootDir(), p.ProviderOIDCDir(), p.DiagLogPath(), p.MemoryRootDir(), p.ClientAuthDir()} {
		if got != "" {
			t.Errorf("unresolvable default path = %q, want empty", got)
		}
	}
}

func TestProfileNamedPaths(t *testing.T) {
	p, err := resolveForTest(selOf(t, "profile", "work"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.Mode != profileModeNamed || p.Name != "work" {
		t.Fatalf("named = %+v", p)
	}
	for name, tc := range map[string][2]string{
		"ConfigDir":       {p.ConfigDir, "/xdg/config/mecatl/profiles/work"},
		"StateDir":        {p.StateDir, "/xdg/state/mecatl/profiles/work"},
		"DataDir":         {p.DataDir, "/xdg/data/mecatl/profiles/work"},
		"AppConfigDir":    {p.AppConfigDir(), "/xdg/config/mecatl/profiles/work"},
		"SettingsPath":    {p.SettingsPath(), "/xdg/config/mecatl/profiles/work/settings.yaml"},
		"AuthPath":        {p.AuthPath(), "/xdg/config/mecatl/profiles/work/auth.yaml"},
		"ClientAuthDir":   {p.ClientAuthDir(), "/xdg/config/mecatl/profiles/work"},
		"ModelsStatePath": {p.ModelsStatePath(), "/xdg/state/mecatl/profiles/work/models.yaml"},
		"SessionsRoot":    {p.SessionsRootDir(), "/xdg/state/mecatl/profiles/work/sessions"},
		"ProviderOIDC":    {p.ProviderOIDCDir(), "/xdg/state/mecatl/profiles/work/provider-oidc"},
		"DiagLog":         {p.DiagLogPath(), "/xdg/state/mecatl/profiles/work/mecatui.log"},
		"MemoryRoot":      {p.MemoryRootDir(), "/xdg/data/mecatl/profiles/work/memory"},
		"ResolveEnv":      {p.ResolveEnv().ConfigDir, "/xdg/config/mecatl/profiles/work"},
	} {
		if tc[0] != filepath.FromSlash(tc[1]) {
			t.Errorf("%s = %q, want %q", name, tc[0], tc[1])
		}
	}
	if p.SelectorHint() != "--profile work" {
		t.Errorf("SelectorHint = %q", p.SelectorHint())
	}
	if got := xdgconfig.AppConfigDir(p.ResolveEnv()); got != filepath.FromSlash("/xdg/config/mecatl/profiles/work") {
		t.Errorf("AppConfigDir(ResolveEnv) = %q", got)
	}
	wantProfile := customization.Profile{
		Mode:      "named",
		Name:      "work",
		ConfigDir: filepath.FromSlash("/xdg/config/mecatl/profiles/work"),
		StateDir:  filepath.FromSlash("/xdg/state/mecatl/profiles/work"),
		DataDir:   filepath.FromSlash("/xdg/data/mecatl/profiles/work"),
	}
	if got := p.customizationProfile(); got != wantProfile {
		t.Errorf("named customizationProfile = %#v, want %#v", got, wantProfile)
	}
}

func TestProfileNamedFallsBackToHome(t *testing.T) {
	p, err := resolveProfilePaths(selOf(t, "profile", "work"), profileTestEnv(nil), "", "")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		p.ConfigDir: "/home/tester/.config/mecatl/profiles/work",
		p.StateDir:  "/home/tester/.local/state/mecatl/profiles/work",
		p.DataDir:   "/home/tester/.local/share/mecatl/profiles/work",
	}
	for got, w := range want {
		if got != filepath.FromSlash(w) {
			t.Errorf("got %q, want %q", got, w)
		}
	}
}

func TestProfileNamedFailsFastWhenBasesUnresolvable(t *testing.T) {
	env := xdgconfig.ResolveEnv{
		Getenv:      func(string) string { return "" },
		UserHomeDir: func() (string, error) { return "", errors.New("no home") },
	}
	_, err := resolveProfilePaths(selOf(t, "profile", "work"), env, "", "")
	if err == nil || !strings.Contains(err.Error(), "work") {
		t.Fatalf("err = %v, want unresolvable-directory error naming the profile", err)
	}
	// Each base failing alone is also fatal.
	for _, missing := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME"} {
		vars := map[string]string{"XDG_CONFIG_HOME": "/c", "XDG_STATE_HOME": "/s", "XDG_DATA_HOME": "/d"}
		delete(vars, missing)
		env := xdgconfig.ResolveEnv{
			Getenv:      func(k string) string { return vars[k] },
			UserHomeDir: func() (string, error) { return "", errors.New("no home") },
		}
		if _, err := resolveProfilePaths(selOf(t, "profile", "work"), env, "", ""); err == nil || !strings.Contains(err.Error(), missing) {
			t.Errorf("missing %s: err = %v", missing, err)
		}
	}
}

func TestProfileNamedRejectsRelativeXDGBases(t *testing.T) {
	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME"} {
		t.Run(name, func(t *testing.T) {
			p, err := resolveForTest(selOf(t, "profile", "work"), map[string]string{name: "relative/base"})
			if err == nil || !strings.Contains(err.Error(), "not absolute") || !strings.Contains(err.Error(), name) {
				t.Fatalf("p=%+v err=%v, want a not-absolute error naming %s", p, err, name)
			}
		})
	}
}

func TestProfileNameValidation(t *testing.T) {
	longest := strings.Repeat("a", 63)
	for _, tc := range []struct {
		name  string
		input string
		valid bool
	}{
		{"simple", "work", true},
		{"one char", "a", true},
		{"digit first", "9lives", true},
		{"dash and underscore", "my-team_2", true},
		{"63 chars", longest, true},
		{"64 chars", longest + "a", false},
		{"traversal", "../escape", false},
		{"dot", ".", false},
		{"dotdot", "..", false},
		{"separator", "a/b", false},
		{"backslash", `a\b`, false},
		{"uppercase", "UPPER", false},
		{"empty", "", false},
		{"leading dash", "-dash", false},
		{"leading underscore", "_under", false},
		{"space", "space name", false},
		{"trailing newline", "work\n", false},
		{"control char", "wo\x00rk", false},
		{"unicode", "wörk", false},
		{"capital default", "Default", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := resolveForTest(selOf(t, "profile", tc.input), nil)
			if tc.valid {
				if err != nil || p.Mode != profileModeNamed || p.Name != tc.input {
					t.Fatalf("p=%+v err=%v, want valid named profile", p, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("name %q accepted: %+v", tc.input, p)
			}
			if !strings.Contains(err.Error(), "invalid profile name") {
				t.Fatalf("err = %v, want invalid profile name", err)
			}
		})
	}
	t.Run("invalid env name names the variable", func(t *testing.T) {
		_, err := resolveForTest(profileSelection{}, map[string]string{"MECATL_PROFILE": "Bad"})
		if err == nil || !strings.Contains(err.Error(), "MECATL_PROFILE") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestProfileDefaultAliasNeverCreatesProfilesDefault(t *testing.T) {
	for _, tc := range []struct {
		name string
		sel  profileSelection
		env  map[string]string
	}{
		{"flag", selOf(t, "profile", "default"), nil},
		{"env", profileSelection{}, map[string]string{"MECATL_PROFILE": "default"}},
		{"flag overrides env profile", selOf(t, "profile", "default"), map[string]string{"MECATL_PROFILE": "a"}},
		{"flag overrides env dirs", selOf(t, "profile", "default"), map[string]string{"MECATL_CONFIG_DIR": "/a", "MECATL_STATE_DIR": "/b", "MECATL_DATA_DIR": "/c"}},
		{"flag overrides blank env dir", selOf(t, "profile", "default"), map[string]string{"MECATL_CONFIG_DIR": "  "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := resolveForTest(tc.sel, tc.env)
			if err != nil {
				t.Fatal(err)
			}
			if p.Mode != profileModeDefault || p.Name != "" || p.AppConfigDir() != "" || strings.Contains(p.ConfigDir, "profiles") {
				t.Fatalf("paths = %+v, want default", p)
			}
		})
	}
}

func TestProfileDirTripleAndPrecedence(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfgDir, stateDir, dataDir := filepath.Join(root, "c"), filepath.Join(root, "s"), filepath.Join(root, "d")
	envDirs := map[string]string{"MECATL_CONFIG_DIR": cfgDir, "MECATL_STATE_DIR": stateDir, "MECATL_DATA_DIR": dataDir}
	cliDirs := selOf(t, "config-dir", cfgDir, "state-dir", stateDir, "data-dir", dataDir)

	for _, tc := range []struct {
		name     string
		sel      profileSelection
		env      map[string]string
		mode     profileMode
		profile  string
		config   string
		wantErrs []string
	}{
		{name: "no selector", mode: profileModeDefault},
		{name: "cli triple", sel: cliDirs, mode: profileModeCustom, config: cfgDir},
		{name: "env triple", env: envDirs, mode: profileModeCustom, config: cfgDir},
		{
			name: "mixed cli and env", mode: profileModeCustom, config: cfgDir,
			sel: selOf(t, "config-dir", cfgDir),
			env: map[string]string{"MECATL_STATE_DIR": stateDir, "MECATL_DATA_DIR": dataDir},
		},
		{
			name: "cli dir wins over env dir", mode: profileModeCustom, config: cfgDir,
			sel: selOf(t, "config-dir", cfgDir, "state-dir", stateDir, "data-dir", dataDir),
			env: map[string]string{"MECATL_CONFIG_DIR": "/ignored", "MECATL_STATE_DIR": "/ignored", "MECATL_DATA_DIR": "/ignored"},
		},
		{name: "env profile", env: map[string]string{"MECATL_PROFILE": "work"}, mode: profileModeNamed, profile: "work"},
		{
			name: "cli profile wins over env profile", sel: selOf(t, "profile", "b"),
			env: map[string]string{"MECATL_PROFILE": "a"}, mode: profileModeNamed, profile: "b",
		},
		{
			name: "cli profile wins over env dirs", sel: selOf(t, "profile", "b"),
			env: envDirs, mode: profileModeNamed, profile: "b",
		},
		{
			name: "cli dirs win over env profile", sel: cliDirs,
			env: map[string]string{"MECATL_PROFILE": "a"}, mode: profileModeCustom, config: cfgDir,
		},
		{
			name: "cli dirs win over even a blank env profile", sel: cliDirs,
			env: map[string]string{"MECATL_PROFILE": "  "}, mode: profileModeCustom, config: cfgDir,
		},
		{
			name: "cli profile and dir conflict", sel: profileSelection{Profile: "a", ProfileSet: true, ConfigDir: cfgDir, ConfigDirSet: true},
			wantErrs: []string{"--profile", "--config-dir"},
		},
		{
			name: "env profile and env dir conflict",
			env:  map[string]string{"MECATL_PROFILE": "a", "MECATL_STATE_DIR": stateDir}, wantErrs: []string{"MECATL_PROFILE", "MECATL_STATE_DIR"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := resolveForTest(tc.sel, tc.env)
			if len(tc.wantErrs) > 0 {
				if err == nil {
					t.Fatalf("accepted: %+v", p)
				}
				for _, want := range tc.wantErrs {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("err %q missing %q", err, want)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if p.Mode != tc.mode || p.Name != tc.profile {
				t.Fatalf("mode/name = %q/%q, want %q/%q", p.Mode, p.Name, tc.mode, tc.profile)
			}
			if tc.mode == profileModeCustom {
				if p.ConfigDir != cfgDir || p.StateDir != stateDir || p.DataDir != dataDir {
					t.Fatalf("dirs = %q %q %q", p.ConfigDir, p.StateDir, p.DataDir)
				}
				if p.Name != "" {
					t.Errorf("custom Name = %q, want empty", p.Name)
				}
			}
		})
	}
}

func TestProfileCustomLayout(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c, s, d := filepath.Join(root, "c"), filepath.Join(root, "s"), filepath.Join(root, "d")
	p, err := resolveForTest(selOf(t, "config-dir", c, "state-dir", s, "data-dir", d), nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string][2]string{
		"Settings":      {p.SettingsPath(), filepath.Join(c, "settings.yaml")},
		"Auth":          {p.AuthPath(), filepath.Join(c, "auth.yaml")},
		"AppConfigDir":  {p.AppConfigDir(), c},
		"ClientAuthDir": {p.ClientAuthDir(), c},
		"Models":        {p.ModelsStatePath(), filepath.Join(s, "models.yaml")},
		"Sessions":      {p.SessionsRootDir(), filepath.Join(s, "sessions")},
		"ProviderOIDC":  {p.ProviderOIDCDir(), filepath.Join(s, "provider-oidc")},
		"DiagLog":       {p.DiagLogPath(), filepath.Join(s, "mecatui.log")},
		"Memory":        {p.MemoryRootDir(), filepath.Join(d, "memory")},
		"ResolveEnv":    {xdgconfig.AppConfigDir(p.ResolveEnv()), c},
	} {
		if tc[0] != tc[1] {
			t.Errorf("%s = %q, want %q", name, tc[0], tc[1])
		}
	}
	if got, want := p.SelectorHint(), "--config-dir "+c+" --state-dir "+s+" --data-dir "+d; got != want {
		t.Errorf("SelectorHint = %q, want %q", got, want)
	}
	wantProfile := customization.Profile{
		Mode:      "custom",
		ConfigDir: c,
		StateDir:  s,
		DataDir:   d,
	}
	if got := p.customizationProfile(); got != wantProfile {
		t.Errorf("custom customizationProfile = %#v, want %#v", got, wantProfile)
	}
}

func TestProfileSelectorHintQuotesUnsafePaths(t *testing.T) {
	p := profilePaths{Mode: profileModeCustom, ConfigDir: "/a b", StateDir: "/it's", DataDir: "/ok"}
	want := `--config-dir '/a b' --state-dir '/it'\''s' --data-dir /ok`
	if got := p.SelectorHint(); got != want {
		t.Fatalf("SelectorHint = %q, want %q", got, want)
	}
}

func TestProfileDirSubsetsFailFast(t *testing.T) {
	names := []string{"config-dir", "state-dir", "data-dir"}
	envNames := map[string]string{"config-dir": "MECATL_CONFIG_DIR", "state-dir": "MECATL_STATE_DIR", "data-dir": "MECATL_DATA_DIR"}
	for mask := 1; mask < 7; mask++ { // every strict, non-empty subset
		var given, missing []string
		for i, n := range names {
			if mask&(1<<i) != 0 {
				given = append(given, n)
			} else {
				missing = append(missing, n)
			}
		}
		for _, via := range []string{"cli", "env"} {
			t.Run(via+"/"+strings.Join(given, "+"), func(t *testing.T) {
				var sel profileSelection
				env := map[string]string{}
				for _, n := range given {
					if via == "cli" {
						_ = sel.set(n, t.TempDir())
					} else {
						env[envNames[n]] = t.TempDir()
					}
				}
				_, err := resolveForTest(sel, env)
				if err == nil {
					t.Fatal("subset accepted")
				}
				for _, n := range missing {
					if !strings.Contains(err.Error(), "--"+n) || !strings.Contains(err.Error(), envNames[n]) {
						t.Errorf("err %q does not name missing --%s / %s", err, n, envNames[n])
					}
				}
				missingPart, _, _ := strings.Cut(err.Error(), ";")
				for _, n := range given {
					if strings.Contains(missingPart, "--"+n) {
						t.Errorf("err %q lists provided --%s as missing", err, n)
					}
				}
				if !strings.Contains(err.Error(), "--profile") {
					t.Errorf("err %q does not suggest --profile", err)
				}
			})
		}
	}
}

func TestProfileBlankValuesRejected(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name string
		sel  profileSelection
		env  map[string]string
		want string
	}{
		{"cli empty config", selOf(t, "config-dir", "", "state-dir", dir, "data-dir", dir), nil, "--config-dir"},
		{"cli whitespace state", selOf(t, "config-dir", dir, "state-dir", " \t", "data-dir", dir), nil, "--state-dir"},
		{"cli empty data", selOf(t, "config-dir", dir, "state-dir", dir, "data-dir", ""), nil, "--data-dir"},
		{"cli empty profile", selOf(t, "profile", ""), nil, "invalid profile name"},
		{"env whitespace config", profileSelection{}, map[string]string{"MECATL_CONFIG_DIR": "  ", "MECATL_STATE_DIR": dir, "MECATL_DATA_DIR": dir}, "MECATL_CONFIG_DIR"},
		{"env whitespace profile", profileSelection{}, map[string]string{"MECATL_PROFILE": " "}, "MECATL_PROFILE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := resolveForTest(tc.sel, tc.env)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
	t.Run("empty env var is unset", func(t *testing.T) {
		p, err := resolveForTest(profileSelection{}, map[string]string{"MECATL_PROFILE": "", "MECATL_CONFIG_DIR": ""})
		if err != nil || p.Mode != profileModeDefault {
			t.Fatalf("p=%+v err=%v", p, err)
		}
	})
}

func TestProfileSymlinkCanonicalization(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	realDir := filepath.Join(root, "real")
	if err := os.MkdirAll(filepath.Join(realDir, "cfg"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	resolve := func(c, s, d string) profilePaths {
		t.Helper()
		p, err := resolveForTest(selOf(t, "config-dir", c, "state-dir", s, "data-dir", d), nil)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	viaReal := resolve(filepath.Join(realDir, "cfg"), filepath.Join(realDir, "state", "x"), filepath.Join(realDir, "data"))
	viaLink := resolve(filepath.Join(link, "cfg"), filepath.Join(link, "state", "x"), filepath.Join(link, "data"))
	if viaReal.ConfigDir != viaLink.ConfigDir || viaReal.StateDir != viaLink.StateDir || viaReal.DataDir != viaLink.DataDir {
		t.Fatalf("symlinked spelling changed identity:\n real=%+v\n link=%+v", viaReal, viaLink)
	}
	if viaLink.ProviderOIDCDir() != viaReal.ProviderOIDCDir() {
		t.Errorf("provider-oidc dir differs: %q vs %q", viaLink.ProviderOIDCDir(), viaReal.ProviderOIDCDir())
	}
	if want := filepath.Join(realDir, "state", "x"); viaLink.StateDir != want {
		t.Errorf("StateDir = %q, want non-existent tail re-appended under resolved ancestor %q", viaLink.StateDir, want)
	}

	t.Run("symlink dir itself", func(t *testing.T) {
		p := resolve(link, filepath.Join(link, "s"), filepath.Join(link, "d"))
		if p.ConfigDir != realDir {
			t.Fatalf("ConfigDir = %q, want %q", p.ConfigDir, realDir)
		}
	})
	t.Run("unclean tail is cleaned", func(t *testing.T) {
		p := resolve(filepath.Join(link, "a", "..", "b", ".", "c"), filepath.Join(link, "s"), filepath.Join(link, "d"))
		if want := filepath.Join(realDir, "b", "c"); p.ConfigDir != want {
			t.Fatalf("ConfigDir = %q, want %q", p.ConfigDir, want)
		}
	})
	t.Run("relative path becomes absolute", func(t *testing.T) {
		p := resolve("rel-cfg", "rel-state", "rel-data")
		if !filepath.IsAbs(p.ConfigDir) || !filepath.IsAbs(p.StateDir) || !filepath.IsAbs(p.DataDir) {
			t.Fatalf("paths not absolute: %+v", p)
		}
	})
	t.Run("dangling symlink rejected", func(t *testing.T) {
		dangling := filepath.Join(root, "dangling")
		if err := os.Symlink(filepath.Join(root, "nowhere"), dangling); err != nil {
			t.Skip(err)
		}
		_, err := resolveForTest(selOf(t, "config-dir", dangling, "state-dir", root, "data-dir", root), nil)
		if err == nil || !strings.Contains(err.Error(), "dangling") {
			t.Fatalf("err = %v, want dangling symlink error", err)
		}
	})
	t.Run("explicit dirs inside a checkout are allowed", func(t *testing.T) {
		wd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := resolveForTest(selOf(t, "config-dir", filepath.Join(wd, ".cfg"), "state-dir", filepath.Join(wd, ".state"), "data-dir", filepath.Join(wd, ".data")), nil); err != nil {
			t.Fatalf("workspace-local dirs rejected: %v", err)
		}
	})
}

func TestProfileSelectionSetRejectsRepeat(t *testing.T) {
	var sel profileSelection
	if err := sel.set("profile", "a"); err != nil {
		t.Fatal(err)
	}
	if err := sel.set("profile", "b"); err == nil || !strings.Contains(err.Error(), "--profile") {
		t.Fatalf("repeat err = %v", err)
	}
}

func TestProfileMergeSelection(t *testing.T) {
	for _, tc := range []struct {
		name              string
		leading, trailing profileSelection
		want              string // error substring; "" = ok
	}{
		{"neither", profileSelection{}, profileSelection{}, ""},
		{"leading only", selOf(t, "profile", "a"), profileSelection{}, ""},
		{"trailing only", profileSelection{}, selOf(t, "profile", "a"), ""},
		{"same flag both sides", selOf(t, "profile", "a"), selOf(t, "profile", "b"), "--profile"},
		{"same dir both sides", selOf(t, "config-dir", "/a"), selOf(t, "config-dir", "/b"), "--config-dir"},
		{"profile leading, dir trailing", selOf(t, "profile", "a"), selOf(t, "state-dir", "/x"), "--profile"},
		{"dir leading, profile trailing", selOf(t, "data-dir", "/x"), selOf(t, "profile", "a"), "--profile"},
		{"dirs split across sides", selOf(t, "config-dir", "/a"), selOf(t, "state-dir", "/b", "data-dir", "/c"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			merged, err := mergeProfileSelection(tc.leading, tc.trailing)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				if merged.ProfileSet != (tc.leading.ProfileSet || tc.trailing.ProfileSet) {
					t.Errorf("merged = %+v", merged)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestProfileShellQuote(t *testing.T) {
	for in, want := range map[string]string{"": "''", "/a/b-c_d.e": "/a/b-c_d.e", "a b": "'a b'", "it's": `'it'\''s'`, "$HOME": "'$HOME'"} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}
