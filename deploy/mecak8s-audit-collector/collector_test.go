package mecak8s_audit_collector

import (
	"bytes"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/auditsink"
)

// manifest is the fields of collector.yaml's objects these tests read.
type manifest struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name      string            `json:"name"`
		Namespace string            `json:"namespace"`
		Labels    map[string]string `json:"labels"`
	} `json:"metadata"`
	Data                         map[string]string `json:"data"`
	AutomountServiceAccountToken *bool             `json:"automountServiceAccountToken"`
	Spec                         struct {
		Template struct {
			Spec struct {
				AutomountServiceAccountToken *bool `json:"automountServiceAccountToken"`
				HostNetwork                  bool  `json:"hostNetwork"`
				HostPID                      bool  `json:"hostPID"`
				Containers                   []struct {
					Image           string `json:"image"`
					SecurityContext struct {
						AllowPrivilegeEscalation *bool `json:"allowPrivilegeEscalation"`
						ReadOnlyRootFilesystem   *bool `json:"readOnlyRootFilesystem"`
						Privileged               bool  `json:"privileged"`
						Capabilities             struct {
							Add  []string `json:"add"`
							Drop []string `json:"drop"`
						} `json:"capabilities"`
					} `json:"securityContext"`
					VolumeMounts []struct {
						Name      string `json:"name"`
						MountPath string `json:"mountPath"`
						ReadOnly  bool   `json:"readOnly"`
					} `json:"volumeMounts"`
				} `json:"containers"`
				Volumes []struct {
					Name     string `json:"name"`
					HostPath *struct {
						Path string `json:"path"`
					} `json:"hostPath"`
				} `json:"volumes"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
}

func readManifests(t *testing.T) map[string]manifest {
	t.Helper()
	raw, err := os.ReadFile("collector.yaml")
	if err != nil {
		t.Fatal(err)
	}
	objects := map[string]manifest{}
	for _, doc := range bytes.Split(raw, []byte("\n---\n")) {
		var m manifest
		if err := yaml.Unmarshal(doc, &m); err != nil {
			t.Fatalf("collector.yaml: %v", err)
		}
		if m.Kind == "" {
			continue
		}
		if m.Kind != "Namespace" && m.Metadata.Namespace != "mecatl-audit" {
			t.Errorf("%s %s is in namespace %q, not mecatl-audit", m.Kind, m.Metadata.Name, m.Metadata.Namespace)
		}
		objects[m.Kind] = m
	}
	for _, kind := range []string{"Namespace", "ServiceAccount", "ConfigMap", "DaemonSet"} {
		if _, ok := objects[kind]; !ok {
			t.Fatalf("collector.yaml has no %s", kind)
		}
	}
	return objects
}

// TestSessionClassRoutesTheBrokersSessionLivedRecords pins the longer
// retention class's route to the broker's component and to its record types
// that every per-call record of a session references for the session's life
// (audit.md, "Retention"), so a renamed or new type cannot silently fall into
// the shorter class, and another component's record cannot fall into the
// longer one by sharing a type name.
func TestSessionClassRoutesTheBrokersSessionLivedRecords(t *testing.T) {
	conf := readManifests(t)["ConfigMap"].Data["fluent-bit.conf"]
	component := regexp.MustCompile(`(?m)^\s*Rule\s+\$component\s+\^([^$]*)\$\s+broker\.mecak8s\s+false\s*$`).FindStringSubmatch(conf)
	if component == nil {
		t.Fatal("fluent-bit.conf has no $component rule tagging broker.mecak8s")
	}
	if component[1] != auditsink.Component {
		t.Errorf("the broker's records are routed by component %q, want %q", component[1], auditsink.Component)
	}
	section := regexp.MustCompile(`(?ms)^\s*Match\s+broker\.\*\s*\n\s*Rule\s+\$type\s+\^\(([^)]*)\)\$\s+audit\.session\s+false\s*$`).FindStringSubmatch(conf)
	if section == nil {
		t.Fatal("fluent-bit.conf has no $type rule on broker.* tagging audit.session")
	}
	got := strings.Split(section[1], "|")
	want := []string{identitybroker.TypeSessionOpen, identitybroker.TypeInstanceRegistered, identitybroker.TypeDelegation}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("the session class routes %v, want %v", got, want)
	}
}

// TestOutputsKeepEveryRecord checks the settings that keep the collector
// from dropping or rewriting a record: each output writes the original line,
// sends Content-MD5 (which an object-lock bucket requires), and retries a
// failed upload rather than giving up, since the S3 output turns no_limits
// into five retries and then quarantines the records.
func TestOutputsKeepEveryRecord(t *testing.T) {
	conf := readManifests(t)["ConfigMap"].Data["fluent-bit.conf"]
	sections := strings.Split(conf, "[OUTPUT]")[1:]
	if len(sections) != 3 {
		t.Fatalf("fluent-bit.conf has %d outputs, want 3 (session, standard, unparsed)", len(sections))
	}
	for _, section := range sections {
		settings := map[string]string{}
		for line := range strings.Lines(section) {
			if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
				if strings.HasPrefix(line, "[") {
					break
				}
				continue
			}
			key, value, _ := strings.Cut(line, " ")
			settings[strings.ToLower(key)] = strings.TrimSpace(value)
		}
		match := settings["match"]
		for key, want := range map[string]string{"name": "s3", "use_put_object": "On", "send_content_md5": "On", "log_key": "log"} {
			if settings[key] != want {
				t.Errorf("output %s: %s = %q, want %q", match, key, settings[key], want)
			}
		}
		if limit := settings["retry_limit"]; !regexp.MustCompile(`^[0-9]{4,}$`).MatchString(limit) {
			t.Errorf("output %s: Retry_Limit = %q, want a large number", match, limit)
		}
	}
	for _, want := range []string{"multiline.parser cri", "Regex   stream ^stdout$", "Preserve_Key On", "audit.unparsed"} {
		if !strings.Contains(conf, want) {
			t.Errorf("fluent-bit.conf lacks %q", want)
		}
	}
}

// TestCollectorHasNoAPIAccessAndReadsLogsReadOnly checks the DaemonSet's
// exposure: no Kubernetes API token, no host network or PIDs, no
// capabilities, an image pinned by digest, and the node's logs mounted
// read-only.
func TestCollectorHasNoAPIAccessAndReadsLogsReadOnly(t *testing.T) {
	objects := readManifests(t)
	if sa := objects["ServiceAccount"]; sa.AutomountServiceAccountToken == nil || *sa.AutomountServiceAccountToken {
		t.Error("the ServiceAccount mounts an API token")
	}
	pod := objects["DaemonSet"].Spec.Template.Spec
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Error("the DaemonSet's pods mount an API token")
	}
	if pod.HostNetwork || pod.HostPID {
		t.Error("the DaemonSet's pods share the host's network or PIDs")
	}
	if len(pod.Containers) != 1 {
		t.Fatalf("the DaemonSet runs %d containers, want 1", len(pod.Containers))
	}
	c := pod.Containers[0]
	if !regexp.MustCompile(`@sha256:[0-9a-f]{64}$`).MatchString(c.Image) {
		t.Errorf("image %q is not pinned by digest", c.Image)
	}
	sc := c.SecurityContext
	if sc.Privileged || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation ||
		sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem ||
		len(sc.Capabilities.Add) != 0 || !slices.Equal(sc.Capabilities.Drop, []string{"ALL"}) {
		t.Errorf("container securityContext = %+v", sc)
	}
	// The only host paths are the node's container logs, read-only, and
	// the collector's own state directory.
	hostPaths := map[string]string{}
	for _, v := range pod.Volumes {
		if v.HostPath != nil {
			hostPaths[v.Name] = v.HostPath.Path
		}
	}
	readOnly := map[string]bool{}
	for _, m := range c.VolumeMounts {
		readOnly[m.Name] = m.ReadOnly
	}
	got := slices.Sorted(maps.Values(hostPaths))
	want := []string{"/var/lib/mecatl-audit-collector", "/var/log/containers", "/var/log/pods"}
	if !slices.Equal(got, want) {
		t.Errorf("hostPath volumes = %v, want %v", got, want)
	}
	for name, path := range hostPaths {
		if strings.HasPrefix(path, "/var/log/") && !readOnly[name] {
			t.Errorf("the node's %s is mounted writable", path)
		}
	}
	if objects["NetworkPolicy"].Kind == "" {
		t.Error("collector.yaml ships no NetworkPolicy")
	}
}
