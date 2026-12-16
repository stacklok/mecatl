package server

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
)

func assertParitySets(t *testing.T, label string, left, right map[string]struct{}) {
	t.Helper()
	missing := setDifference(left, right)
	extra := setDifference(right, left)
	if len(missing) != 0 || len(extra) != 0 {
		t.Fatalf("%s drift: missing=%v extra=%v", label, missing, extra)
	}
}

func sourceCaptureSet(t *testing.T, source string, pattern *regexp.Regexp, label string) map[string]struct{} {
	t.Helper()
	matches := pattern.FindAllStringSubmatch(source, -1)
	if len(matches) == 0 {
		t.Fatalf("locate %s", label)
	}
	values := make(map[string]struct{}, len(matches))
	for _, match := range matches {
		if _, duplicate := values[match[1]]; duplicate {
			t.Fatalf("duplicate %s value %q", label, match[1])
		}
		values[match[1]] = struct{}{}
	}
	return values
}

type sdkScenario11Workflow struct {
	On struct {
		Push struct {
			Branches []string `yaml:"branches"`
			Paths    []string `yaml:"paths"`
			Tags     []string `yaml:"tags"`
		} `yaml:"push"`
	} `yaml:"on"`
	Permissions map[string]string           `yaml:"permissions"`
	Concurrency sdkScenario11Concurrency    `yaml:"concurrency"`
	Jobs        map[string]sdkScenario11Job `yaml:"jobs"`
}

type sdkScenario11Concurrency struct {
	Group            string `yaml:"group"`
	CancelInProgress *bool  `yaml:"cancel-in-progress"`
}

type sdkScenario11Job struct {
	Env            map[string]string   `yaml:"env"`
	Environment    string              `yaml:"environment"`
	If             string              `yaml:"if"`
	Needs          sdkScenario11Needs  `yaml:"needs"`
	Outputs        map[string]string   `yaml:"outputs"`
	Permissions    map[string]string   `yaml:"permissions"`
	RunsOn         string              `yaml:"runs-on"`
	Steps          []sdkScenario11Step `yaml:"steps"`
	TimeoutMinutes int                 `yaml:"timeout-minutes"`
}

// sdkScenario11Needs models a job's `needs:`, which GitHub accepts as either a single job id
// or a sequence of them. Typing it as a bare string parses the SDK release workflow but fails
// outright on release.yml's `needs: [guard, publish-mecak8s]`.
type sdkScenario11Needs []string

func (n *sdkScenario11Needs) UnmarshalYAML(b []byte) error {
	var one string
	if err := yaml.Unmarshal(b, &one); err == nil {
		*n = sdkScenario11Needs{one}
		return nil
	}
	var many []string
	if err := yaml.Unmarshal(b, &many); err != nil {
		return err
	}
	*n = many
	return nil
}

type sdkScenario11Step struct {
	Env  map[string]string `yaml:"env"`
	ID   string            `yaml:"id"`
	Name string            `yaml:"name"`
	Run  string            `yaml:"run"`
	Uses string            `yaml:"uses"`
	With map[string]string `yaml:"with"`
}

func readSDKScenario11Workflow(t *testing.T, file string) (sdkScenario11Workflow, string) {
	t.Helper()
	source := string(readSDKScenario11File(t, file))
	var workflow sdkScenario11Workflow
	if err := yaml.Unmarshal([]byte(source), &workflow); err != nil {
		t.Fatalf("parse workflow %s: %v", file, err)
	}
	return workflow, source
}

func readSDKScenario11JSON(t *testing.T, file string, target any) {
	t.Helper()
	if err := json.Unmarshal(readSDKScenario11File(t, file), target); err != nil {
		t.Fatalf("parse JSON %s: %v", file, err)
	}
}

func readSDKScenario11File(t *testing.T, file string) []byte {
	t.Helper()
	contents, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	return contents
}

func sdkScenario11StepNamed(job sdkScenario11Job, name string) int {
	for i, step := range job.Steps {
		if step.Name == name {
			return i
		}
	}
	return -1
}

func sdkScenario11ActionIndex(job sdkScenario11Job, prefix string) int {
	for i, step := range job.Steps {
		if strings.HasPrefix(step.Uses, prefix) {
			return i
		}
	}
	return -1
}
