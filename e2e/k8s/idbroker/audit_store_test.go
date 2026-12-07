//go:build kind_e2e

package idbroker_e2e_test

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // S3 requires Content-MD5 on object-lock writes; it is not a security hash here.
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/auditsink"
)

// The reference audit collector (deploy/mecak8s-audit-collector) delivers the
// hosted AS-1 release's audit records to an S3-compatible store with
// compliance-mode object lock. The store here is SeaweedFS, run with three
// identities: an admin that creates the buckets, the collector, which may
// only write, and an investigator, which may only read and list.
const (
	auditCollectorNamespace = "mecatl-audit"
	auditStoreNamespace     = "mecatl-audit-store"
	auditStoreName          = "audit-store"
	auditStorePort          = 8333
	auditStoreRegion        = "us-east-1"
	auditSessionBucket      = "mecatl-audit-session"
	auditScheduleBucket     = "mecatl-audit-schedule"
	auditStandardBucket     = "mecatl-audit-standard"
	// The test's retention period is one day. The session class adds a
	// stand-in for AS-1's maximum hard expiry, one more day, and the
	// schedule class one for AS-1's horizon cap, two more.
	auditStandardDays = 1
	auditSessionDays  = 2
	auditScheduleDays = 3
	// auditStoreImage is SeaweedFS 4.52, Apache-2.0.
	auditStoreImage = "chrislusf/seaweedfs:4.52@sha256:57877e32bb90073b37dc109b438ba66e84fd5ed9ced5f5c04f56444ef243ce59"
)

// auditSessionClass is the broker's record types of the longer retention
// class: the records every per-call record of a session references for the
// session's life (audit.md, "Retention").
var auditSessionClass = []string{identitybroker.TypeSessionOpen, identitybroker.TypeInstanceRegistered, identitybroker.TypeDelegation}

// auditScheduleClass is the broker's record types of the schedule class: a
// schedule's grant records, which its runs reference until the grant's
// horizon.
var auditScheduleClass = []string{identitybroker.TypeScheduleSetup}

// s3Credential is a store identity's access key pair.
type s3Credential struct {
	AccessKey string
	SecretKey string
}

func newS3Credential() s3Credential {
	return s3Credential{AccessKey: "AK" + rand.Text(), SecretKey: rand.Text() + rand.Text()}
}

// auditStoreFixture is the running store, forwarded to the test process, and
// its identities.
type auditStoreFixture struct {
	addr                           string
	admin, collector, investigator s3Credential
}

// deployAuditStore runs the store, creates one locked bucket per retention
// class, and applies the reference collector with settings pointing at it.
// It returns the store and a function that stops its port-forward.
func deployAuditStore(ctx context.Context) (*auditStoreFixture, func()) {
	ginkgo.GinkgoHelper()
	store := &auditStoreFixture{admin: newS3Credential(), collector: newS3Credential(), investigator: newS3Credential()}

	ginkgo.By("running the audit store (SeaweedFS with object lock) in " + auditStoreNamespace)
	nsYAML := runCmd(ctx, "kubectl", "create", "namespace", auditStoreNamespace, "--dry-run=client", "-o", "yaml")
	kubectlApplyStdin(ctx, []byte(nsYAML))
	runCmd(ctx, "kubectl", "label", "namespace", auditStoreNamespace,
		"pod-security.kubernetes.io/enforce=restricted", "pod-security.kubernetes.io/warn=restricted", "--overwrite")
	identities, err := json.Marshal(map[string]any{"identities": []map[string]any{
		auditStoreIdentity("admin", store.admin, "Admin", "Read", "List", "Write"),
		auditStoreIdentity("collector", store.collector, "Write"),
		auditStoreIdentity("investigator", store.investigator, "Read", "List"),
	}})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	applySecretIn(ctx, auditStoreNamespace, auditStoreName, map[string][]byte{"s3.json": identities})
	kubectlApplyStdin(ctx, []byte(auditStoreManifests))
	runCmd(ctx, "kubectl", "rollout", "status", "deployment/"+auditStoreName, "-n", auditStoreNamespace, "--timeout=180s")
	addr, stop := portForwardResourceIn(auditStoreNamespace, "deployment/"+auditStoreName, auditStorePort)
	store.addr = addr

	ginkgo.By("creating one bucket per retention class, locked in compliance mode")
	for bucket, days := range map[string]int{auditSessionBucket: auditSessionDays, auditScheduleBucket: auditScheduleDays, auditStandardBucket: auditStandardDays} {
		gomega.Eventually(func(g gomega.Gomega) {
			status, _, body := store.do(ctx, &store.admin, http.MethodPut, "/"+bucket, nil, nil, map[string]string{"x-amz-bucket-object-lock-enabled": "true"})
			g.Expect(status).To(gomega.Or(gomega.Equal(http.StatusOK), gomega.Equal(http.StatusConflict)), "create bucket %s: %s", bucket, body)
		}, time.Minute, 2*time.Second).Should(gomega.Succeed())
		lock := fmt.Sprintf(`<ObjectLockConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><ObjectLockEnabled>Enabled</ObjectLockEnabled><Rule><DefaultRetention><Mode>COMPLIANCE</Mode><Days>%d</Days></DefaultRetention></Rule></ObjectLockConfiguration>`, days)
		status, _, body := store.do(ctx, &store.admin, http.MethodPut, "/"+bucket, url.Values{"object-lock": {""}}, []byte(lock), nil)
		gomega.Expect(status).To(gomega.Equal(http.StatusOK), "lock bucket %s: %s", bucket, body)
	}

	ginkgo.By("applying the reference audit collector (deploy/mecak8s-audit-collector) pointed at the store")
	for _, file := range []string{"collector.yaml", "broker-routing.yaml"} {
		manifest, err := os.ReadFile(filepath.Join(repoRoot(), "deploy", "mecak8s-audit-collector", file))
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		kubectlApplyStdin(ctx, manifest)
	}
	settings, err := json.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]string{"name": "mecatl-audit-collector-settings", "namespace": auditCollectorNamespace},
		"data": map[string]string{
			"MECAK8S_FULLNAME":      as1Release, // the release sets fullnameOverride to its name
			"MECAK8S_NAMESPACE":     as1Namespace,
			"AUDIT_SESSION_BUCKET":  auditSessionBucket,
			"AUDIT_SCHEDULE_BUCKET": auditScheduleBucket,
			"AUDIT_STANDARD_BUCKET": auditStandardBucket,
			"AUDIT_STORE_REGION":    auditStoreRegion,
			"AUDIT_STORE_ENDPOINT":  fmt.Sprintf("http://%s.%s.svc.cluster.local:%d", auditStoreName, auditStoreNamespace, auditStorePort),
			"AUDIT_STORE_TLS":       "off",
			"AUDIT_UPLOAD_TIMEOUT":  "5s",
		},
	})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	kubectlApplyStdin(ctx, settings)
	applySecretIn(ctx, auditCollectorNamespace, "mecatl-audit-collector-store", map[string][]byte{
		"AWS_ACCESS_KEY_ID": []byte(store.collector.AccessKey), "AWS_SECRET_ACCESS_KEY": []byte(store.collector.SecretKey),
	})
	// The reference policy allows the collector HTTPS to any store; the
	// test's store is in-cluster plain HTTP on auditStorePort.
	kubectlApplyStdin(ctx, []byte(auditCollectorStoreEgress))
	runCmd(ctx, "kubectl", "rollout", "status", "daemonset/mecatl-audit-collector", "-n", auditCollectorNamespace, "--timeout=180s")
	return store, stop
}

// removeAuditStore deletes the collector's and the store's namespaces.
func removeAuditStore() {
	if ginkgo.CurrentSpecReport().Failed() {
		ginkgo.GinkgoWriter.Printf("--- audit collector logs ---\n%s\n--- audit store logs ---\n%s\n",
			runCmdQuiet("kubectl", "logs", "-n", auditCollectorNamespace, "daemonset/mecatl-audit-collector", "--tail=100"),
			runCmdQuiet("kubectl", "logs", "-n", auditStoreNamespace, "deployment/"+auditStoreName, "--tail=100"))
	}
	ginkgo.By("removing the audit collector and store namespaces")
	runCmdQuiet("kubectl", "delete", "namespace", auditCollectorNamespace, auditStoreNamespace, "--ignore-not-found", "--wait", "--timeout=3m")
}

func auditStoreIdentity(name string, cred s3Credential, actions ...string) map[string]any {
	return map[string]any{
		"name":        name,
		"credentials": []map[string]string{{"accessKey": cred.AccessKey, "secretKey": cred.SecretKey}},
		"actions":     actions,
	}
}

// auditStoreSpecs checks the records the hosted AS-1 release wrote so far,
// the broker's, mecak8s's, and the embedded gateway's, against the store.
// Called inside the hosted AS-1 container after the gateway journey's call
// and the setup of the schedule whose digest scheduleDigest returns.
func auditStoreSpecs(fixture func() *auditStoreFixture, scheduleDigest func() string) {
	ginkgo.It("audit store: delivers the broker's, mecak8s's, and the gateway's records byte for byte, each line one whole event, in its retention class's bucket", func() {
		store := fixture()
		ctx, cancel := shortCtx(3 * time.Minute)
		defer cancel()
		gomega.Eventually(func(g gomega.Gomega) {
			written := as1AuditLines(g)
			writtenComponents := map[string]bool{}
			for _, line := range written {
				var ev as1AuditEvent
				g.Expect(json.Unmarshal([]byte(line), &ev)).To(gomega.Succeed())
				writtenComponents[ev.Component] = true
			}
			g.Expect(writtenComponents).To(gomega.HaveKey(auditsink.Component), "mecak8s's standard output holds no broker record")
			g.Expect(writtenComponents).To(gomega.HaveKey("mecak8s"), "mecak8s's standard output holds no mecak8s record")
			g.Expect(writtenComponents).To(gomega.HaveKey("vmcp-server"), "mecak8s's standard output holds no gateway record")
			delivered := map[string]string{}
			components := map[string]bool{}
			for _, bucket := range []string{auditSessionBucket, auditScheduleBucket, auditStandardBucket} {
				for _, obj := range store.versions(ctx, g, bucket) {
					g.Expect(obj.Key).To(gomega.HavePrefix("records/"), "a line on mecak8s's standard output was not an audit event: %s/%s", bucket, obj.Key)
					for line := range strings.Lines(string(store.get(ctx, g, bucket, obj))) {
						line = strings.TrimSuffix(line, "\n")
						var ev as1AuditEvent
						g.Expect(json.Unmarshal([]byte(line), &ev)).To(gomega.Succeed(), "%s/%s holds a line that is not one whole event: %q", bucket, obj.Key, line)
						g.Expect(ev.AuditID).NotTo(gomega.BeEmpty(), "%s/%s: %q", bucket, obj.Key, line)
						wantBucket := auditStandardBucket
						switch {
						case ev.Component != auditsink.Component:
						case slices.Contains(auditSessionClass, ev.Type):
							wantBucket = auditSessionBucket
						case slices.Contains(auditScheduleClass, ev.Type):
							wantBucket = auditScheduleBucket
						}
						g.Expect(bucket).To(gomega.Equal(wantBucket), "%s record %s", ev.Type, ev.AuditID)
						delivered[ev.AuditID] = line
						components[ev.Component] = true
					}
				}
			}
			for id, line := range written {
				g.Expect(delivered).To(gomega.HaveKey(id), "record %s on standard output was not delivered", id)
				g.Expect(delivered[id]).To(gomega.Equal(line), "record %s was delivered changed", id)
			}
			g.Expect(components).To(gomega.HaveKey(auditsink.Component))
			g.Expect(components).To(gomega.HaveKey("mecak8s"))
			g.Expect(components).To(gomega.HaveKey("vmcp-server"))
		}, 2*time.Minute, 5*time.Second).Should(gomega.Succeed())
	})

	ginkgo.It("audit store: delivers the broker's record of the schedule's setup to the schedule bucket, not the standard one", func() {
		store := fixture()
		digest := scheduleDigest()
		gomega.Expect(digest).NotTo(gomega.BeEmpty(), "no schedule was set up")
		ctx, cancel := shortCtx(3 * time.Minute)
		defer cancel()
		gomega.Eventually(func(g gomega.Gomega) {
			found := map[string]int{}
			for _, bucket := range []string{auditScheduleBucket, auditStandardBucket} {
				for _, obj := range store.versions(ctx, g, bucket) {
					for line := range strings.Lines(string(store.get(ctx, g, bucket, obj))) {
						var ev struct {
							Type      string `json:"type"`
							Outcome   string `json:"outcome"`
							Component string `json:"component"`
							Data      struct {
								Digest struct {
									Version string `json:"version"`
									Value   string `json:"value"`
								} `json:"digest"`
							} `json:"data"`
						}
						if json.Unmarshal([]byte(line), &ev) == nil && ev.Type == identitybroker.TypeScheduleSetup &&
							ev.Component == auditsink.Component && ev.Outcome == "success" && ev.Data.Digest.Version+":"+ev.Data.Digest.Value == digest {
							found[bucket]++
						}
					}
				}
			}
			g.Expect(found[auditScheduleBucket]).To(gomega.BeNumerically(">=", 1), "no %s record of the setup in %s", identitybroker.TypeScheduleSetup, auditScheduleBucket)
			g.Expect(found[auditStandardBucket]).To(gomega.BeZero(), "the %s record of the setup reached %s", identitybroker.TypeScheduleSetup, auditStandardBucket)
		}, 2*time.Minute, 5*time.Second).Should(gomega.Succeed())
	})

	ginkgo.It("audit store: locks each delivered record in compliance mode for its class's retention", func() {
		store := fixture()
		ctx, cancel := shortCtx(time.Minute)
		defer cancel()
		g := gomega.Default
		for bucket, days := range map[string]int{auditSessionBucket: auditSessionDays, auditScheduleBucket: auditScheduleDays, auditStandardBucket: auditStandardDays} {
			objs := store.versions(ctx, g, bucket)
			gomega.Expect(objs).NotTo(gomega.BeEmpty(), "no records in %s", bucket)
			for _, obj := range objs {
				status, header, _ := store.do(ctx, &store.investigator, http.MethodHead, "/"+bucket+"/"+obj.Key, url.Values{"versionId": {obj.VersionID}}, nil, nil)
				gomega.Expect(status).To(gomega.Equal(http.StatusOK), "head %s/%s", bucket, obj.Key)
				gomega.Expect(header.Get("x-amz-object-lock-mode")).To(gomega.Equal("COMPLIANCE"), "%s/%s", bucket, obj.Key)
				until, err := time.Parse(time.RFC3339, header.Get("x-amz-object-lock-retain-until-date"))
				gomega.Expect(err).NotTo(gomega.HaveOccurred(), "retain-until of %s/%s", bucket, obj.Key)
				gomega.Expect(until.Sub(obj.LastModified)).To(gomega.BeNumerically("~", time.Duration(days)*24*time.Hour, 5*time.Minute),
					"%s/%s is kept until %s, written %s", bucket, obj.Key, until, obj.LastModified)
			}
		}
	})

	ginkgo.It("audit store: keeps delivered records out of mecak8s's reach, and the investigator can read but not change them", func() {
		store := fixture()
		ctx, cancel := shortCtx(time.Minute)
		defer cancel()

		// mecak8s holds no store credential, and its service account can
		// neither read the collector's Secret nor run a pod that mounts it.
		pod := runCmd(ctx, "kubectl", "get", "pod", "-n", as1Namespace, as1AgentPod(), "-o", "json")
		gomega.Expect(pod).NotTo(gomega.ContainSubstring("mecatl-audit-collector-store"))
		gomega.Expect(pod).NotTo(gomega.ContainSubstring(store.collector.AccessKey))
		serviceAccount := runCmd(ctx, "kubectl", "get", "pod", "-n", as1Namespace, as1AgentPod(), "-o", "jsonpath={.spec.serviceAccountName}")
		as := "--as=system:serviceaccount:" + as1Namespace + ":" + serviceAccount
		for _, check := range [][]string{
			{"get", "secrets", "-n", auditCollectorNamespace},
			{"create", "pods", "-n", auditCollectorNamespace},
			{"create", "pods/exec", "-n", auditCollectorNamespace},
			{"patch", "daemonsets", "-n", auditCollectorNamespace},
			{"update", "configmaps", "-n", auditCollectorNamespace},
			{"get", "secrets", "-n", auditStoreNamespace},
			{"create", "pods", "-n", as1Namespace},
		} {
			out, _ := boundedCommandOutput(ctx, 1<<10, "kubectl", append(append([]string{"auth", "can-i"}, check...), as)...)
			gomega.Expect(strings.TrimSpace(string(out))).To(gomega.Equal("no"), "mecak8s's service account can %v", check)
		}

		objs := store.versions(ctx, gomega.Default, auditStandardBucket)
		gomega.Expect(objs).NotTo(gomega.BeEmpty())
		target := objs[0]
		path := "/" + auditStandardBucket + "/" + target.Key
		version := url.Values{"versionId": {target.VersionID}}
		original := store.get(ctx, gomega.Default, auditStandardBucket, target)

		// Without a credential, as mecak8s is, the store refuses any change.
		status, _, body := store.do(ctx, nil, http.MethodDelete, path, version, nil, nil)
		expectRefused(status, body, "anonymous delete")
		status, _, body = store.do(ctx, nil, http.MethodPut, path, nil, []byte("forged\n"), nil)
		expectRefused(status, body, "anonymous overwrite")

		// The investigator reads, but cannot write or delete.
		status, _, body = store.do(ctx, &store.investigator, http.MethodDelete, path, version, nil, nil)
		expectRefused(status, body, "investigator delete")
		status, _, body = store.do(ctx, &store.investigator, http.MethodPut, path, nil, []byte("forged\n"), nil)
		expectRefused(status, body, "investigator overwrite")

		// The lock holds even for the store's only write credential and its
		// admin: neither can delete the delivered version or shorten its
		// retention, and an overwrite adds a version, leaving the delivered
		// one as it was.
		// Each retention request changes one thing, the mode or the date, so
		// a store that refuses one but allows the other fails the spec.
		_, lockHeader, _ := store.do(ctx, &store.investigator, http.MethodHead, path, version, nil, nil)
		current := lockHeader.Get("x-amz-object-lock-retain-until-date")
		gomega.Expect(current).NotTo(gomega.BeEmpty(), "the delivered version has no retain-until date")
		earlier := time.Now().Add(time.Minute).UTC().Format(time.RFC3339)
		for name, cred := range map[string]*s3Credential{"collector": &store.collector, "admin": &store.admin} {
			status, _, body = store.do(ctx, cred, http.MethodDelete, path, version, nil, nil)
			expectRefused(status, body, name+" deleting a locked version")
			for change, request := range map[string][2]string{
				"changing a locked version's mode":   {"GOVERNANCE", current},
				"shortening a locked version's date": {"COMPLIANCE", earlier},
			} {
				retention := fmt.Sprintf(`<Retention xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Mode>%s</Mode><RetainUntilDate>%s</RetainUntilDate></Retention>`, request[0], request[1])
				status, _, body = store.do(ctx, cred, http.MethodPut, path, url.Values{"retention": {""}, "versionId": {target.VersionID}}, []byte(retention), nil)
				expectRefused(status, body, name+" "+change)
			}
		}
		status, _, body = store.do(ctx, &store.collector, http.MethodPut, path, nil, []byte("forged\n"), nil)
		gomega.Expect(status).To(gomega.Equal(http.StatusOK), "the collector's write: %s", body)
		gomega.Expect(store.get(ctx, gomega.Default, auditStandardBucket, target)).To(gomega.Equal(original), "the delivered version changed")
	})

	// The release's records are far shorter than the 16 KiB at which the
	// container runtime splits a line, and its standard output holds only
	// audit events, so a probe pod the collector also reads (its name and
	// container match the collector's path) plants both cases.
	ginkgo.It("audit store: rejoins an event the container runtime split into partial lines, and keeps a line that is not an event under unparsed/", func() {
		store := fixture()
		ctx, cancel := shortCtx(3 * time.Minute)
		defer cancel()
		id := "e2e-probe-" + strings.ToLower(rand.Text())
		event := fmt.Sprintf(`{"audit_id":"%s","type":"e2e_probe","component":"e2e-probe","outcome":"success","pad":"%s"}`, id, strings.Repeat("a", 40<<10))
		junk := "not an audit event " + id
		script := fmt.Sprintf(`printf '%%s' '%s'; printf '%%s' '%s'; printf '%%s\n' '"}'; echo '%s'; sleep 600`,
			event[:len(event)-len(strings.Repeat("a", 20<<10))-2], strings.Repeat("a", 20<<10), junk)
		kubectlApplyStdin(ctx, []byte(fmt.Sprintf(auditProbeManifest, as1Release+"-probe", as1Namespace, auditProbeImage, mustJSON(script))))
		defer runCmdQuiet("kubectl", "delete", "pod", "-n", as1Namespace, as1Release+"-probe", "--ignore-not-found", "--wait=false")
		gomega.Eventually(func(g gomega.Gomega) {
			var events, unparsed []string
			for _, obj := range store.versions(ctx, g, auditStandardBucket) {
				for line := range strings.Lines(string(store.get(ctx, g, auditStandardBucket, obj))) {
					line = strings.TrimSuffix(line, "\n")
					if !strings.Contains(line, id) {
						continue
					}
					if strings.HasPrefix(obj.Key, "unparsed/") {
						unparsed = append(unparsed, line)
					} else {
						events = append(events, line)
					}
				}
			}
			g.Expect(events).To(gomega.ContainElement(event), "the split event was not delivered as one whole line")
			g.Expect(unparsed).To(gomega.ContainElement(junk), "the line that is not an event was not kept under unparsed/")
		}, 2*time.Minute, 5*time.Second).Should(gomega.Succeed())
	})
}

// as1AuditLines returns the release pod's standard-output audit events by
// AuditID, each as the exact line mecak8s wrote.
func as1AuditLines(g gomega.Gomega) map[string]string {
	ctx, cancel := shortCtx(30 * time.Second)
	defer cancel()
	out, err := boundedCommandOutput(ctx, 32<<20, "kubectl", "logs", "-n", as1Namespace, "pod/"+as1AgentPod(), "-c", "agent")
	g.Expect(err).NotTo(gomega.HaveOccurred(), "kubectl logs %s", as1Release)
	lines := map[string]string{}
	for line := range strings.Lines(string(out)) {
		line = strings.TrimSuffix(line, "\n")
		var ev as1AuditEvent
		if json.Unmarshal([]byte(line), &ev) == nil && ev.AuditID != "" && ev.Component != "" && ev.Type != "" {
			lines[ev.AuditID] = line
		}
	}
	return lines
}

// s3Version is one object version in a bucket listing.
type s3Version struct {
	Key          string    `xml:"Key"`
	VersionID    string    `xml:"VersionId"`
	LastModified time.Time `xml:"LastModified"`
}

// expectRefused checks that the store refused a request with 403 and not
// because the request was badly signed: S3 also answers 403 for a wrong
// signature, key or clock, which would make a "cannot" check pass for the
// wrong reason.
func expectRefused(status int, body []byte, what string) {
	ginkgo.GinkgoHelper()
	gomega.Expect(status).To(gomega.Equal(http.StatusForbidden), "%s: %s", what, body)
	for _, code := range []string{"SignatureDoesNotMatch", "InvalidAccessKeyId", "RequestTimeTooSkewed", "AuthorizationHeaderMalformed"} {
		gomega.Expect(string(body)).NotTo(gomega.ContainSubstring(code), "%s was refused for its signature, not by the store's rules: %s", what, body)
	}
}

// versions lists every object version in bucket, as the investigator. A
// version, not the latest object under a key, is what a delivered record
// is: a write to the same key adds a version and leaves earlier ones locked.
func (s *auditStoreFixture) versions(ctx context.Context, g gomega.Gomega, bucket string) []s3Version {
	status, _, body := s.do(ctx, &s.investigator, http.MethodGet, "/"+bucket, url.Values{"versions": {""}}, nil, nil)
	g.Expect(status).To(gomega.Equal(http.StatusOK), "list %s: %s", bucket, body)
	var listing struct {
		IsTruncated bool        `xml:"IsTruncated"`
		Versions    []s3Version `xml:"Version"`
	}
	g.Expect(xml.Unmarshal(body, &listing)).To(gomega.Succeed())
	g.Expect(listing.IsTruncated).To(gomega.BeFalse(), "the %s listing is truncated", bucket)
	return listing.Versions
}

// get reads one object version as the investigator.
func (s *auditStoreFixture) get(ctx context.Context, g gomega.Gomega, bucket string, obj s3Version) []byte {
	status, _, body := s.do(ctx, &s.investigator, http.MethodGet, "/"+bucket+"/"+obj.Key, url.Values{"versionId": {obj.VersionID}}, nil, nil)
	g.Expect(status).To(gomega.Equal(http.StatusOK), "get %s/%s: %s", bucket, obj.Key, body)
	return body
}

// do sends one path-style S3 request to the forwarded store, signed with
// cred (SigV4), or unsigned when cred is nil. A body carries Content-MD5,
// which object-lock writes require.
func (s *auditStoreFixture) do(ctx context.Context, cred *s3Credential, method, path string, query url.Values, body []byte, headers map[string]string) (int, http.Header, []byte) {
	ginkgo.GinkgoHelper()
	target := "http://" + s.addr + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if body != nil {
		sum := md5.Sum(body) //nolint:gosec // see the import.
		req.Header.Set("Content-MD5", base64.StdEncoding.EncodeToString(sum[:]))
	}
	if cred != nil {
		payload := sha256.Sum256(body)
		payloadHash := hex.EncodeToString(payload[:])
		req.Header.Set("X-Amz-Content-Sha256", payloadHash)
		creds := aws.Credentials{AccessKeyID: cred.AccessKey, SecretAccessKey: cred.SecretKey}
		gomega.Expect(v4.NewSigner().SignHTTP(ctx, creds, req, payloadHash, "s3", auditStoreRegion, time.Now())).To(gomega.Succeed())
	}
	resp, err := http.DefaultClient.Do(req)
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "%s %s", method, path)
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	return resp.StatusCode, resp.Header, data
}

// auditStoreManifests run SeaweedFS as a single non-root pod with its
// identities from the Secret auditStoreName, serving S3 on auditStorePort.
var auditStoreManifests = fmt.Sprintf(`
apiVersion: apps/v1
kind: Deployment
metadata:
  name: %[1]s
  namespace: %[2]s
  labels:
    app.kubernetes.io/name: %[1]s
spec:
  replicas: 1
  selector:
    matchLabels:
      app.kubernetes.io/name: %[1]s
  template:
    metadata:
      labels:
        app.kubernetes.io/name: %[1]s
    spec:
      automountServiceAccountToken: false
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        runAsGroup: 65532
        fsGroup: 65532
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: seaweedfs
          image: %[3]s
          imagePullPolicy: IfNotPresent
          args: ["server", "-ip.bind=0.0.0.0", "-dir=/data", "-master.volumeSizeLimitMB=64", "-s3", "-s3.port=%[4]d", "-s3.config=/etc/seaweedfs/s3.json"]
          ports:
            - containerPort: %[4]d
          volumeMounts:
            - {name: data, mountPath: /data}
            - {name: tmp, mountPath: /tmp}
            - {name: identities, mountPath: /etc/seaweedfs, readOnly: true}
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: ["ALL"]
          readinessProbe:
            tcpSocket:
              port: %[4]d
            periodSeconds: 2
      volumes:
        - {name: data, emptyDir: {}}
        - {name: tmp, emptyDir: {}}
        - name: identities
          secret:
            secretName: %[1]s
            defaultMode: 0440
---
apiVersion: v1
kind: Service
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  selector:
    app.kubernetes.io/name: %[1]s
  ports:
    - name: s3
      port: %[4]d
      targetPort: %[4]d
`, auditStoreName, auditStoreNamespace, auditStoreImage, auditStorePort)

// auditCollectorStoreEgress lets the collector reach the test's store, which
// the reference NetworkPolicy, allowing only HTTPS, does not.
var auditCollectorStoreEgress = fmt.Sprintf(`
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: mecatl-audit-collector-test-store
  namespace: %[1]s
spec:
  podSelector:
    matchLabels:
      app.kubernetes.io/name: mecatl-audit-collector
  policyTypes: [Egress]
  egress:
    - to:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: %[2]s
      ports:
        - {protocol: TCP, port: %[3]d}
`, auditCollectorNamespace, auditStoreNamespace, auditStorePort)

// auditProbeImage is busybox 1.37.0.
const auditProbeImage = "busybox:1.37.0@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"

// auditProbeManifest runs a restricted pod named %[1]s in %[2]s whose
// container, named agent like mecak8s's, runs the shell script %[4]s (a JSON
// string) in image %[3]s.
const auditProbeManifest = `
apiVersion: v1
kind: Pod
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  automountServiceAccountToken: false
  restartPolicy: Never
  securityContext:
    runAsNonRoot: true
    runAsUser: 65532
    runAsGroup: 65532
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: agent
      image: %[3]s
      imagePullPolicy: IfNotPresent
      command: ["sh", "-c", %[4]s]
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities:
          drop: ["ALL"]
`

func mustJSON(v any) string {
	out, err := json.Marshal(v)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	return string(out)
}
