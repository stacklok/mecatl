package serverintegration

import (
	"encoding/json"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func readParitySource(t *testing.T, path string) string {
	t.Helper()
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read parity source %s: %v", path, err)
	}
	return string(source)
}

func sourceBetween(t *testing.T, source, begin, end string) string {
	t.Helper()
	start := strings.Index(source, begin)
	if start < 0 {
		t.Fatalf("source does not contain %q", begin)
	}
	finish := strings.Index(source[start:], end)
	if finish < 0 {
		t.Fatalf("source after %q does not contain %q", begin, end)
	}
	return source[start : start+finish]
}

func singleSourceValue(t *testing.T, source string, pattern *regexp.Regexp, label string) string {
	t.Helper()
	matches := pattern.FindAllStringSubmatch(source, -1)
	if len(matches) != 1 {
		t.Fatalf("locate exactly one %s, got %d", label, len(matches))
	}
	return matches[0][1]
}

func assertParitySets(t *testing.T, label string, left, right map[string]struct{}) {
	t.Helper()
	missing := setDifference(left, right)
	extra := setDifference(right, left)
	if len(missing) != 0 || len(extra) != 0 {
		t.Fatalf("%s drift: missing=%v extra=%v", label, missing, extra)
	}
}

func setDifference(left, right map[string]struct{}) []string {
	var difference []string
	for value := range left {
		if _, ok := right[value]; !ok {
			difference = append(difference, value)
		}
	}
	sort.Strings(difference)
	return difference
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

func readSDKScenario11JSON(t *testing.T, file string, target any) {
	t.Helper()
	if err := json.Unmarshal(readSDKScenario11File(t, file), target); err != nil {
		t.Fatalf("parse JSON %s: %v", file, err)
	}
}
