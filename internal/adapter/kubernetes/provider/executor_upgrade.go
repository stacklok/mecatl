package provider

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/blang/semver/v4"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
)

const (
	executorOutdated        = "ExecutorOutdated"
	replaceExecutor         = "ReplaceExecutor"
	upgradeOperationPrefix  = "upgrade/" + replaceExecutor + "/"
	upgradeReplacingMessage = "replacing the executor to match " +
		"this provider's executor configuration"
	upgradeOutdatedMessage = "executor Pod differs from this provider's executor configuration; " +
		"it is replaced when idle"
	defaultUpgradeLimit = 4
	defaultUpgradeRetry = 15 * time.Second
	maxUpgradeRetry     = 5 * time.Minute
)

// errExecutorOutdated marks a Pod that differs only in fields the provider's
// executor configuration owns.
var errExecutorOutdated = errors.New(
	"executor Pod differs from this provider's executor configuration",
)

var errExecutorReplacing = &kubernetes.Error{
	Code:      kubernetes.CodeExecutorReplacing,
	Message:   "executor is being replaced",
	Retryable: true,
}

// executorUpgrades caps the replacements the reconciler starts on its own.
type executorUpgrades struct {
	limit        int
	retry        time.Duration
	environments cache.Store
	backoff      *upgradeBackoff
}

func defaultExecutorUpgrades() executorUpgrades {
	return executorUpgrades{
		limit:   defaultUpgradeLimit,
		retry:   defaultUpgradeRetry,
		backoff: &upgradeBackoff{waits: map[string]int{}},
	}
}

// upgradeBackoff spaces out the retries of environments waiting for a
// replacement slot, so a large rollout doesn't flood the API server.
type upgradeBackoff struct {
	mu    sync.Mutex
	waits map[string]int
}

// next doubles name's delay from base up to maxUpgradeRetry, jittered
// down by up to half.
func (b *upgradeBackoff) next(name string, base time.Duration) time.Duration {
	if b == nil {
		return base
	}
	b.mu.Lock()
	n := b.waits[name]
	b.waits[name] = n + 1
	b.mu.Unlock()
	d := min(base<<min(n, 5), maxUpgradeRetry)
	return d - rand.N(d/2+1) //nolint:gosec // retry jitter needs no cryptographic randomness.
}

func (b *upgradeBackoff) forget(name string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	delete(b.waits, name)
	b.mu.Unlock()
}

// upgradeOperationID keys on the outdated Pod, so both triggers and every
// replica converge on one operation per replacement.
func upgradeOperationID(podUID string) string {
	return upgradeOperationPrefix + podUID
}

func upgradeRequest(o *unstructured.Unstructured) adminLifecycleRequest {
	epoch, _ := epochValue(o)
	podUID := textNested(o.Object, statusField, "pod", "uid")
	return adminLifecycleRequest{
		ExpectedEpoch:  epoch,
		ExpectedPodUID: podUID,
		ExpectedPVCUID: textNested(o.Object, statusField, "pvc", "uid"),
		OperationID:    upgradeOperationID(podUID),
	}
}

func withoutExecutorImageMount(mounts []corev1.VolumeMount) []corev1.VolumeMount {
	kept := make([]corev1.VolumeMount, 0, len(mounts))
	for _, m := range mounts {
		if m.Name != executorImageVolume {
			kept = append(kept, m)
		}
	}
	return kept
}

func isExecutorImageVolume(v corev1.Volume) bool {
	return v.Name == executorImageVolume && v.Image != nil &&
		v.VolumeSource == corev1.VolumeSource{Image: v.Image}
}

// executorVersionRefusal is the version guard: it explains why this provider
// must not replace a Pod, or returns "" when it may. Only release builds
// compare; any other build ID or Pod label skips the guard.
func executorVersionRefusal(buildID, podVersion string) string {
	own, ok := releaseVersion(buildID)
	if !ok {
		return ""
	}
	pod, ok := releaseVersion(podVersion)
	if !ok || !pod.GT(own) {
		return ""
	}
	return fmt.Sprintf(
		"executor Pod is from provider %s, newer than this provider's %s; not replacing it",
		podVersion,
		buildID,
	)
}

// releaseVersion parses a release tag, vX.Y.Z with no prerelease or build
// metadata. Git describe output parses as a prerelease, so it isn't one.
func releaseVersion(v string) (semver.Version, bool) {
	rest, ok := strings.CutPrefix(v, "v")
	if !ok {
		return semver.Version{}, false
	}
	parsed, err := semver.Parse(rest)
	return parsed, err == nil && len(parsed.Pre) == 0 && len(parsed.Build) == 0
}

func setExecutorOutdated(o *unstructured.Unstructured, outdated bool, refusal string) {
	switch {
	case !outdated:
		removeConditionObject(o, executorOutdated)
	case refusal != "":
		setConditionObject(o, executorOutdated, true, "ReplacementRefused", refusal)
	default:
		setConditionObject(o, executorOutdated, true, "ProviderUpgraded", upgradeOutdatedMessage)
	}
}

// upgradeAdmissible reports whether o's outdated executor can be replaced now.
func upgradeAdmissible(o *unstructured.Unstructured, q adminLifecycleRequest, now time.Time) bool {
	return conditionTrue(o, executorOutdated) &&
		!hasLifecycleOperation(o) &&
		!conditionTrue(o, "Retired") &&
		o.GetDeletionTimestamp() == nil &&
		textNested(o.Object, "spec", "desired") == activeDesired &&
		!lifecycleAdmissionBlocked(o, q, expiredLifecycleClaimMatches(o, q, now))
}

func (r *Reconciler) replaceOutdatedExecutor(
	ctx context.Context,
	env *unstructured.Unstructured,
	pod *corev1.Pod,
) error {
	active, err := r.activeUpgrades(ctx)
	if err != nil {
		return err
	}
	if active >= r.upgrades.limit {
		r.queue.AddAfter(env.GetName(), r.upgrades.backoff.next(env.GetName(), r.upgrades.retry))
		return nil
	}
	admitted := false
	var q adminLifecycleRequest
	var claimExpires time.Time
	err = r.updateStatus(ctx, env, func(o *unstructured.Unstructured) error {
		admitted, claimExpires = false, time.Time{}
		if _, _, expires, ok := activeRunFrom(o); ok {
			claimExpires = expires
		}
		q = upgradeRequest(o)
		now := r.now()
		if o.GetUID() != env.GetUID() || q.ExpectedPodUID != string(pod.UID) ||
			requireCurrentSchema(o) != nil || r.profiles.unusable(o) ||
			!upgradeAdmissible(o, q, now) {
			return nil
		}
		err := admitLifecycle(o, q, replaceExecutor, false, now, upgradeReplacingMessage)
		admitted = err == nil && hasLifecycleOperation(o)
		return err
	})
	if err != nil {
		return err
	}
	if !admitted {
		r.queue.AddAfter(env.GetName(), r.deferredUpgradeRetry(env.GetName(), claimExpires))
		return nil
	}
	r.upgrades.backoff.forget(env.GetName())
	r.diagnostics.Log(
		ctx,
		port.LevelInfo,
		"outdated executor replacement admitted",
		"environment",
		env.GetName(),
		"operationID",
		q.OperationID,
	)
	return nil
}

// deferredUpgradeRetry waits out a live run claim, so its expiry isn't
// noticed late, and backs off otherwise.
func (r *Reconciler) deferredUpgradeRetry(name string, claimExpires time.Time) time.Duration {
	if wait := claimExpires.Sub(r.now()); wait > 0 {
		return wait + time.Second
	}
	return r.upgrades.backoff.next(name, r.upgrades.retry)
}

// activeUpgrades counts unfenced automatic replacements across every
// replica, including those AcquireRun admitted. A replacement held on a
// recipe this release rejects never finishes, so it holds no upgrade slot.
func (r *Reconciler) activeUpgrades(ctx context.Context) (int, error) {
	var objects []any
	if r.upgrades.environments != nil {
		objects = r.upgrades.environments.List()
	} else {
		res := r.dynamic.Resource(ExecutionEnvironmentGVR).Namespace(r.namespace)
		list, err := res.List(ctx, metav1.ListOptions{})
		if err != nil {
			return 0, err
		}
		for i := range list.Items {
			objects = append(objects, &list.Items[i])
		}
	}
	active := 0
	for _, obj := range objects {
		o, ok := obj.(*unstructured.Unstructured)
		if !ok {
			continue
		}
		op, _, _ := unstructured.NestedMap(o.Object, statusField, "lifecycleOperation")
		if text(op, "type") == replaceExecutor &&
			strings.HasPrefix(text(op, "id"), upgradeOperationPrefix) &&
			textNested(o.Object, statusField, "fenceState") == fenceHealthy {
			if _, err := r.replacementProfile(o); !errors.Is(err, errRecipeRejected) {
				active++
			}
		}
	}
	return active, nil
}

// upgradeForRun admits the replacement of o's outdated executor for
// AcquireRun. It reports false when the executor is current.
func (s *Store) upgradeForRun(ctx context.Context, o *unstructured.Unstructured) (bool, error) {
	if !conditionTrue(o, executorOutdated) {
		return false, nil
	}
	if s.kube == nil {
		return false, &kubernetes.Error{
			Code:    kubernetes.CodeNotReady,
			Message: errExecutorOutdated.Error(),
		}
	}
	q := upgradeRequest(o)
	name := textNested(o.Object, statusField, "pod", "name")
	pod, err := s.kube.CoreV1().Pods(s.namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return false, &kubernetes.Error{
			Code:    kubernetes.CodeNotReady,
			Message: "executor Pod is unavailable",
		}
	}
	if string(pod.UID) != q.ExpectedPodUID {
		return false, errExecutorReplacing
	}
	refusal := executorVersionRefusal(s.buildID, pod.Labels[providerVersionLabel])
	if refusal != "" {
		return false, &kubernetes.Error{Code: kubernetes.CodeNotReady, Message: refusal}
	}
	unstructured.RemoveNestedField(o.Object, statusField, "activeRun")
	if !upgradeAdmissible(o, q, s.now()) {
		return false, &kubernetes.Error{
			Code:    kubernetes.CodeNotReady,
			Message: "environment is not ready",
		}
	}
	err = admitLifecycle(o, q, replaceExecutor, false, s.now(), upgradeReplacingMessage)
	if err == nil && !hasLifecycleOperation(o) {
		return false, &kubernetes.Error{
			Code:    kubernetes.CodeNotReady,
			Message: "environment is not ready",
		}
	}
	return true, err
}
