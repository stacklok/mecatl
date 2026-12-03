package mecak8s_audit_collector

import (
	"bytes"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/auditsink"
)

// manifest is the fields of the collector's objects these tests read.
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
					Projected *struct {
						Sources []struct {
							ConfigMap *struct {
								Name     string `json:"name"`
								Optional *bool  `json:"optional"`
							} `json:"configMap"`
						} `json:"sources"`
					} `json:"projected"`
				} `json:"volumes"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
}

// readManifests reads file's objects by kind and checks that each is in the
// collector's namespace and that every kind in want is there.
func readManifests(t *testing.T, file string, want ...string) map[string]manifest {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	objects := map[string]manifest{}
	for _, doc := range bytes.Split(raw, []byte("\n---\n")) {
		var m manifest
		if err := yaml.Unmarshal(doc, &m); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if m.Kind == "" {
			continue
		}
		if m.Kind != "Namespace" && m.Metadata.Namespace != "mecatl-audit" {
			t.Errorf("%s: %s %s is in namespace %q, not mecatl-audit", file, m.Kind, m.Metadata.Name, m.Metadata.Namespace)
		}
		objects[m.Kind] = m
	}
	for _, kind := range want {
		if _, ok := objects[kind]; !ok {
			t.Fatalf("%s has no %s", file, kind)
		}
	}
	return objects
}

func collector(t *testing.T) map[string]manifest {
	t.Helper()
	return readManifests(t, "collector.yaml", "Namespace", "ResourceQuota", "ServiceAccount", "ConfigMap", "DaemonSet", "NetworkPolicy")
}

// brokerRouting is the identity broker's routing, the one key of
// broker-routing.yaml's ConfigMap.
func brokerRouting(t *testing.T) (name, file, conf string) {
	t.Helper()
	cm := readManifests(t, "broker-routing.yaml", "ConfigMap")["ConfigMap"]
	if len(cm.Data) != 1 {
		t.Fatalf("broker-routing.yaml's ConfigMap has %d keys, want 1", len(cm.Data))
	}
	for file, conf := range cm.Data {
		return cm.Metadata.Name, file, conf
	}
	panic("unreachable")
}

// section is one [SECTION] of a classic-mode Fluent Bit config, or an
// @INCLUDE line (name "@INCLUDE", the path in settings["path"]).
type section struct {
	name     string
	settings map[string]string
	rules    []string
}

// parseConf reads a classic-mode Fluent Bit config into its sections, in
// order, expanding each @INCLUDE of /fluent-bit/etc/<file> from includes; an
// include it has no file for is kept as an @INCLUDE section.
func parseConf(conf string, includes map[string]string) []section {
	var out []section
	for line := range strings.Lines(conf) {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
		case strings.HasPrefix(line, "@INCLUDE "):
			file := strings.TrimSpace(strings.TrimPrefix(line, "@INCLUDE "))
			if included, ok := includes[path.Base(file)]; ok {
				out = append(out, parseConf(included, includes)...)
			} else {
				out = append(out, section{name: "@INCLUDE", settings: map[string]string{"path": file}})
			}
		case strings.HasPrefix(line, "["):
			out = append(out, section{name: strings.Trim(line, "[]"), settings: map[string]string{}})
		case len(out) > 0:
			key, value, _ := strings.Cut(line, " ")
			key, value = strings.ToLower(key), strings.TrimSpace(value)
			if key == "rule" {
				out[len(out)-1].rules = append(out[len(out)-1].rules, value)
			} else {
				out[len(out)-1].settings[key] = value
			}
		}
	}
	return out
}

// record is a standard-output line after the parser filter: the event's
// fields, the original line in log (Preserve_Key), and stream as the
// container runtime records it.
type record map[string]string

// line makes the record the parser leaves for an event with fields.
func line(fields record) record {
	rec := maps.Clone(fields)
	rec["log"] = "the original line"
	return rec
}

// route walks rec, tagged tag, through the filters of sections in order as
// Fluent Bit does: grep keeps or drops it, and a matching rewrite_tag rule
// with keep false re-emits it under a new tag, through the filters again from
// the first. It returns the output the record reaches, or nil if dropped.
func route(t *testing.T, sections []section, tag string, rec record) map[string]string {
	t.Helper()
	for hop := 0; hop < 10; hop++ {
		retagged := false
	filters:
		for _, s := range sections {
			if s.name != "FILTER" || !tagMatches(s.settings, tag) {
				continue
			}
			switch s.settings["name"] {
			case "grep":
				key, re, _ := strings.Cut(s.settings["regex"], " ")
				if !regexp.MustCompile(strings.TrimSpace(re)).MatchString(rec[key]) {
					return nil
				}
			case "rewrite_tag":
				for _, rule := range s.rules {
					f := strings.Fields(rule)
					if len(f) != 4 || f[3] != "false" {
						t.Fatalf("rule %q: want `$key regex tag false`", rule)
					}
					value, ok := rec[strings.TrimPrefix(f[0], "$")]
					if ok && regexp.MustCompile(f[1]).MatchString(value) {
						tag, retagged = f[2], true
						break filters
					}
				}
			}
		}
		if retagged {
			continue
		}
		for _, s := range sections {
			if s.name == "OUTPUT" && tagMatches(s.settings, tag) {
				return s.settings
			}
		}
		t.Fatalf("record %v ends tagged %q, which no output matches", rec, tag)
	}
	t.Fatalf("record %v is re-tagged in a loop", rec)
	return nil
}

func tagMatches(settings map[string]string, tag string) bool {
	if re, ok := settings["match_regex"]; ok {
		return regexp.MustCompile(re).MatchString(tag)
	}
	ok, _ := path.Match(settings["match"], tag)
	return ok
}

// destination names where an output writes: its bucket setting and the
// first segment of its object keys.
func destination(output map[string]string) string {
	if output == nil {
		return "dropped"
	}
	prefix, _, _ := strings.Cut(strings.TrimPrefix(output["s3_key_format"], "/"), "/")
	return output["bucket"] + " " + prefix
}

const (
	sessionClass  = "${AUDIT_SESSION_BUCKET} records"
	scheduleClass = "${AUDIT_SCHEDULE_BUCKET} records"
	standard      = "${AUDIT_STANDARD_BUCKET} records"
	unparsed      = "${AUDIT_STANDARD_BUCKET} unparsed"
)

// routingCases are standard-output lines, as the parser leaves them, and the
// class each reaches with the broker's routing and without it.
var routingCases = []struct {
	name                 string
	rec                  record
	withBroker, noBroker string
}{
	{"broker session open", line(record{"stream": "stdout", "component": auditsink.Component, "type": identitybroker.TypeSessionOpen, "audit_id": "1"}), sessionClass, standard},
	{"broker instance registration", line(record{"stream": "stdout", "component": auditsink.Component, "type": identitybroker.TypeInstanceRegistered, "audit_id": "2"}), sessionClass, standard},
	{"broker delegation", line(record{"stream": "stdout", "component": auditsink.Component, "type": identitybroker.TypeDelegation, "audit_id": "3"}), sessionClass, standard},
	{"broker per-call record", line(record{"stream": "stdout", "component": auditsink.Component, "type": identitybroker.TypeToolDispatch, "audit_id": "4"}), standard, standard},
	{"broker session close", line(record{"stream": "stdout", "component": auditsink.Component, "type": identitybroker.TypeSessionClose, "audit_id": "5"}), standard, standard},
	{"broker schedule setup or renewal", line(record{"stream": "stdout", "component": auditsink.Component, "type": identitybroker.TypeScheduleSetup, "audit_id": "9"}), scheduleClass, standard},
	{"broker schedule revocation", line(record{"stream": "stdout", "component": auditsink.Component, "type": identitybroker.TypeScheduleRevoked, "audit_id": "10"}), standard, standard},
	{"broker schedule expiry", line(record{"stream": "stdout", "component": auditsink.Component, "type": identitybroker.TypeScheduleExpired, "audit_id": "11"}), standard, standard},
	{"another component's schedule-setup type", line(record{"stream": "stdout", "component": "mecak8s", "type": identitybroker.TypeScheduleSetup, "audit_id": "12"}), standard, standard},
	{"another component's session-open type", line(record{"stream": "stdout", "component": "mecak8s", "type": identitybroker.TypeSessionOpen, "audit_id": "6"}), standard, standard},
	{"gateway record", line(record{"stream": "stdout", "component": "vmcp-server", "type": "mcp_request", "audit_id": "7"}), standard, standard},
	{"line that is not an audit event", line(record{"stream": "stdout"}), unparsed, unparsed},
	{"standard error", line(record{"stream": "stderr", "component": "mecak8s", "audit_id": "8"}), "dropped", "dropped"},
}

// TestRecordsReachTheirRetentionClass routes each kind of line through the
// collector's filters with the broker's routing included: the broker's
// session-lived records reach the session bucket and its schedule grant
// records the schedule bucket, matched by component and type, and every
// other audit event the standard bucket.
func TestRecordsReachTheirRetentionClass(t *testing.T) {
	_, file, broker := brokerRouting(t)
	sections := parseConf(collector(t)["ConfigMap"].Data["fluent-bit.conf"], map[string]string{file: broker})
	for _, s := range sections {
		if s.name == "@INCLUDE" {
			t.Fatalf("fluent-bit.conf includes %s, which no manifest provides", s.settings["path"])
		}
	}
	for _, tc := range routingCases {
		if got := destination(route(t, sections, "kube.mecak8s", tc.rec)); got != tc.withBroker {
			t.Errorf("%s reaches %q, want %q", tc.name, got, tc.withBroker)
		}
	}
}

// TestCollectorWithoutBrokerRoutingIsComplete removes broker-routing.yaml
// and its @INCLUDE line, as a deployment without the identity broker would:
// what is left is a whole collector that sends every audit event to the
// standard bucket and names nothing of the broker's.
func TestCollectorWithoutBrokerRoutingIsComplete(t *testing.T) {
	objects := collector(t)
	brokerConfigMap, file, _ := brokerRouting(t)
	var kept []string
	includes := 0
	for line := range strings.Lines(objects["ConfigMap"].Data["fluent-bit.conf"]) {
		if strings.TrimSpace(line) == "@INCLUDE /fluent-bit/etc/"+file {
			includes++
			continue
		}
		kept = append(kept, line)
	}
	if includes != 1 {
		t.Fatalf("fluent-bit.conf has %d @INCLUDE lines for %s, want 1", includes, file)
	}
	conf := strings.Join(kept, "")
	if strings.Contains(strings.ToLower(conf), "broker") || strings.Contains(conf, "AUDIT_SESSION_BUCKET") || strings.Contains(conf, "AUDIT_SCHEDULE_BUCKET") {
		t.Error("fluent-bit.conf names the broker's routing outside its @INCLUDE line")
	}
	sections := parseConf(conf, nil)
	for _, s := range sections {
		if s.name == "@INCLUDE" {
			t.Errorf("without the broker's routing, fluent-bit.conf still includes %s", s.settings["path"])
		}
	}
	for _, tc := range routingCases {
		if got := destination(route(t, sections, "kube.mecak8s", tc.rec)); got != tc.noBroker {
			t.Errorf("%s reaches %q, want %q", tc.name, got, tc.noBroker)
		}
	}
	// The broker's ConfigMap is an optional source of the config volume, so
	// deleting it leaves the DaemonSet's pods able to start.
	found := false
	for _, v := range objects["DaemonSet"].Spec.Template.Spec.Volumes {
		if v.Projected == nil {
			continue
		}
		for _, src := range v.Projected.Sources {
			if src.ConfigMap != nil && src.ConfigMap.Name == brokerConfigMap {
				found = true
				if src.ConfigMap.Optional == nil || !*src.ConfigMap.Optional {
					t.Errorf("the config volume requires ConfigMap %s; removing broker-routing.yaml would keep the collector from starting", brokerConfigMap)
				}
			}
		}
	}
	if !found {
		t.Errorf("no config volume mounts ConfigMap %s", brokerConfigMap)
	}
}

// TestLongerClassesRouteTheBrokersReferencedRecords pins the longer retention
// classes' routes to the broker's component and to exactly the record types
// later records reference (audit.md, "Retention"): the session class to
// those every per-call record of a session references for the session's
// life, and the schedule class to a schedule's grant records, which its runs
// reference until the grant's horizon. A new referenced type cannot silently
// fall into the shorter class.
func TestLongerClassesRouteTheBrokersReferencedRecords(t *testing.T) {
	_, _, conf := brokerRouting(t)
	component := regexp.MustCompile(`(?m)^\s*Rule\s+\$component\s+\^([^$]*)\$\s+kube\.broker\s+false\s*$`).FindStringSubmatch(conf)
	if component == nil {
		t.Fatal("broker-routing.conf has no $component rule tagging kube.broker")
	}
	if component[1] != auditsink.Component {
		t.Errorf("the broker's records are routed by component %q, want %q", component[1], auditsink.Component)
	}
	section := regexp.MustCompile(`(?ms)^\s*Match\s+kube\.broker\s*\n((?:\s*Rule\s+[^\n]*\n)+)`).FindStringSubmatch(conf)
	if section == nil {
		t.Fatal("broker-routing.conf has no rewrite_tag rules on kube.broker")
	}
	got := map[string][]string{}
	for _, rule := range regexp.MustCompile(`Rule\s+\$type\s+\^\(([^)]*)\)\$\s+(audit\.\w+)\s+false`).FindAllStringSubmatch(section[1], -1) {
		got[rule[2]] = append(got[rule[2]], strings.Split(rule[1], "|")...)
	}
	for _, types := range got {
		slices.Sort(types)
	}
	want := map[string][]string{
		"audit.session":  {identitybroker.TypeDelegation, identitybroker.TypeInstanceRegistered, identitybroker.TypeSessionOpen},
		"audit.schedule": {identitybroker.TypeScheduleSetup},
	}
	if !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("the longer classes route %v, want %v", got, want)
	}
}

// TestOutputsKeepEveryRecord checks the settings that keep the collector
// from dropping or rewriting a record: each output, the broker's included,
// writes the original line, sends Content-MD5 (which an object-lock bucket
// requires), and retries a failed upload rather than giving up, since the S3
// output turns no_limits into five retries and then quarantines the records.
func TestOutputsKeepEveryRecord(t *testing.T) {
	conf := collector(t)["ConfigMap"].Data["fluent-bit.conf"]
	_, file, broker := brokerRouting(t)
	var outputs []map[string]string
	for _, s := range parseConf(conf, map[string]string{file: broker}) {
		if s.name == "OUTPUT" {
			outputs = append(outputs, s.settings)
		}
	}
	if len(outputs) != 4 {
		t.Fatalf("the collector has %d outputs, want 4 (session, schedule, standard, unparsed)", len(outputs))
	}
	for _, settings := range outputs {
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
	objects := collector(t)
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
	for name, hostPath := range hostPaths {
		if strings.HasPrefix(hostPath, "/var/log/") && !readOnly[name] {
			t.Errorf("the node's %s is mounted writable", hostPath)
		}
	}
}
