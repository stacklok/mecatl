package provider

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
	"github.com/stacklok/mecatl/internal/buildinfo"
)

const (
	environmentFinalizer = "execution.mecatl.dev/retain-workspace"
	executorFinalizer    = "execution.mecatl.dev/verify-termination"
	fenceHealthy         = "Healthy"
	fenceUnknown         = "FenceUnknown"
	statusField          = "status"
)

// Reconciler maintains executor Pods and retained workspace PVCs.
type Reconciler struct {
	dynamic     dynamic.Interface
	kube        clientset.Interface
	namespace   string
	profiles    *Profiles
	queue       workqueue.TypedRateLimitingInterface[string]
	initOnce    sync.Once
	initErr     error
	ready       atomic.Bool
	now         func() time.Time
	diagnostics port.Diagnostics
	buildID     string
	upgrades    executorUpgrades
	election    *leaderElection
}

// NewReconciler constructs a reconciler for one namespace.
func NewReconciler(d dynamic.Interface, k clientset.Interface, namespace string, p *Profiles) *Reconciler {
	return &Reconciler{
		dynamic:   d,
		kube:      k,
		namespace: namespace,
		profiles:  p,
		queue: workqueue.NewTypedRateLimitingQueue(
			workqueue.DefaultTypedControllerRateLimiter[string]()),
		now:         func() time.Time { return time.Now().UTC() },
		diagnostics: port.NopDiagnostics{},
		buildID:     buildinfo.BuildID,
		upgrades:    defaultExecutorUpgrades(),
	}
}

// WithDiagnostics sets the sink for executor certificate lifecycle records.
func (r *Reconciler) WithDiagnostics(d port.Diagnostics) *Reconciler {
	if d != nil {
		r.diagnostics = d
	}
	return r
}

// Initialize synchronizes informer caches before the provider may expose mutating APIs.
// Startup never mutates operation ownership: another replica may still be its live holder.
func (r *Reconciler) Initialize(ctx context.Context) error {
	r.initOnce.Do(func() {
		if err := r.preflightProfiles(ctx); err != nil {
			r.initErr = err
			return
		}
		if err := r.migrateSlotLedgers(ctx); err != nil {
			r.initErr = err
			return
		}
		factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(r.dynamic, 0, r.namespace, nil)
		environments := factory.ForResource(ExecutionEnvironmentGVR).Informer()
		r.upgrades.environments = environments.GetStore()
		_, err := environments.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: r.enqueue, UpdateFunc: r.enqueueUpdate})
		if err != nil {
			r.initErr = err
			return
		}
		runtimeFactory := informers.NewSharedInformerFactoryWithOptions(r.kube, 0, informers.WithNamespace(r.namespace), informers.WithTweakListOptions(func(options *metav1.ListOptions) {
			options.LabelSelector = "execution.mecatl.dev/environment"
		}))
		pods := runtimeFactory.Core().V1().Pods().Informer()
		pvcs := runtimeFactory.Core().V1().PersistentVolumeClaims().Informer()
		for _, informer := range []cache.SharedIndexInformer{pods, pvcs} {
			if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: r.enqueueRuntime, UpdateFunc: func(_, next any) { r.enqueueRuntime(next) }, DeleteFunc: r.enqueueRuntime}); err != nil {
				r.initErr = err
				return
			}
		}
		factory.Start(ctx.Done())
		runtimeFactory.Start(ctx.Done())
		if !cache.WaitForCacheSync(ctx.Done(), environments.HasSynced, pods.HasSynced, pvcs.HasSynced) {
			r.initErr = errors.New("execution environment informer failed to sync")
			return
		}
		r.ready.Store(true)
	})
	return r.initErr
}

func (r *Reconciler) preflightProfiles(ctx context.Context) error {
	runtimeClasses, storageClasses := r.profiles.clusterResources()
	allocations, err := r.dynamic.Resource(ExecutionEnvironmentGVR).Namespace(r.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("profile preflight: list retained allocations: %w", err)
	}
	for i := range allocations.Items {
		env := &allocations.Items[i]
		spec, ok := r.profiles.historyRecipe(env)
		if profile, err := environmentRecipe(env); err == nil {
			spec, ok = profile.Spec, true
		}
		if !ok {
			continue
		}
		runtimeClasses = append(runtimeClasses, spec.RuntimeClassName)
		storageClasses = append(storageClasses, spec.StorageClass)
	}
	return r.checkClusterResources(ctx, runtimeClasses, storageClasses)
}

func (r *Reconciler) checkClusterResources(
	ctx context.Context,
	runtimeClasses []string,
	storageClasses []string,
) error {
	slices.Sort(runtimeClasses)
	slices.Sort(storageClasses)
	for _, name := range slices.Compact(runtimeClasses) {
		runtimeClass, err := r.kube.NodeV1().RuntimeClasses().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("profile preflight: RuntimeClass %q unavailable: %w", name, err)
		}
		if runtimeClass.Scheduling != nil && (len(runtimeClass.Scheduling.NodeSelector) != 0 || len(runtimeClass.Scheduling.Tolerations) != 0) {
			return fmt.Errorf("profile preflight: RuntimeClass %q must not define scheduling", name)
		}
	}
	for _, name := range slices.Compact(storageClasses) {
		if _, err := r.kube.StorageV1().StorageClasses().Get(ctx, name, metav1.GetOptions{}); err != nil {
			return fmt.Errorf("profile preflight: StorageClass %q unavailable: %w", name, err)
		}
	}
	return nil
}

func (r *Reconciler) slots() capacitySlots {
	return capacitySlots{
		kube:         r.kube,
		environments: r.dynamic.Resource(ExecutionEnvironmentGVR).Namespace(r.namespace),
		namespace:    r.namespace,
	}
}

func (r *Reconciler) migrateSlotLedgers(ctx context.Context) error {
	for _, profile := range r.profiles.templateIDs() {
		if err := r.slots().migrate(ctx, profile); err != nil {
			return fmt.Errorf("capacity migration: %w", err)
		}
	}
	return nil
}

func (r *Reconciler) sweepSlots(ctx context.Context) {
	if err := r.slots().sweep(ctx, r.now()); err != nil {
		r.diagnostics.Log(ctx, port.LevelWarn, "capacity slot sweep failed", "error", err)
	}
}

// Ready reports whether startup fencing, profile preflight, and informer synchronization completed.
func (r *Reconciler) Ready() bool { return r.ready.Load() }

// ReadinessReason returns a bounded operator-facing reason class.
func (r *Reconciler) ReadinessReason() string {
	if r.ready.Load() {
		return "ready"
	}
	if r.initErr != nil && strings.HasPrefix(r.initErr.Error(), "profile preflight:") {
		return "profile-resource-unavailable"
	}
	if r.initErr != nil {
		return "controller-cache-unavailable"
	}
	return "controller-starting"
}

const catalogClassCheckTimeout = 10 * time.Second

// EnqueueAll requeues every cached environment so a catalog change reaches
// revocation and workspace retention without waiting for another event.
func (r *Reconciler) EnqueueAll() {
	if !r.ready.Load() {
		return
	}
	for _, obj := range r.upgrades.environments.List() {
		r.enqueue(obj)
	}
}

// CatalogChanged requeues every environment, then warns about classes the new
// catalog names that the cluster lacks. Startup preflight stays the hard gate.
func (r *Reconciler) CatalogChanged(ctx context.Context) {
	if !r.ready.Load() {
		return
	}
	r.EnqueueAll()
	ctx, cancel := context.WithTimeout(ctx, catalogClassCheckTimeout)
	defer cancel()
	runtimeClasses, storageClasses := r.profiles.clusterResources()
	if err := r.checkClusterResources(ctx, runtimeClasses, storageClasses); err != nil {
		r.diagnostics.Log(
			ctx,
			port.LevelWarn,
			"execution template catalog names unavailable cluster classes",
			"error",
			err,
		)
	}
}

// Run initializes the reconciler and blocks until shutdown.
func (r *Reconciler) Run(ctx context.Context) error {
	if err := r.Initialize(ctx); err != nil {
		return err
	}
	defer r.queue.ShutDown()
	if r.election != nil {
		r.elect(ctx)
		return nil
	}
	term := r.lead(ctx)
	<-ctx.Done()
	term.stop()
	return nil
}
func (r *Reconciler) enqueue(obj any) {
	u, ok := obj.(*unstructured.Unstructured)
	if ok {
		r.queue.Add(u.GetName())
	}
}

func (r *Reconciler) enqueueUpdate(oldObj, newObj any) {
	oldEnv, oldOK := oldObj.(*unstructured.Unstructured)
	newEnv, newOK := newObj.(*unstructured.Unstructured)
	if !oldOK || !newOK || !reconcileInputsEqual(oldEnv, newEnv) {
		r.enqueue(newObj)
	}
}

func reconcileInputsEqual(oldEnv, newEnv *unstructured.Unstructured) bool {
	if oldEnv.GetGeneration() != newEnv.GetGeneration() ||
		!reflect.DeepEqual(oldEnv.GetDeletionTimestamp(), newEnv.GetDeletionTimestamp()) ||
		!reflect.DeepEqual(oldEnv.GetFinalizers(), newEnv.GetFinalizers()) {
		return false
	}
	for _, path := range [][]string{
		{"spec"},
		{statusField, "lifecycleOperation"},
		{statusField, "references"},
		{statusField, "fenceState"},
		{statusField, replacementRequest},
	} {
		oldValue, _, _ := unstructured.NestedFieldNoCopy(oldEnv.Object, path...)
		newValue, _, _ := unstructured.NestedFieldNoCopy(newEnv.Object, path...)
		if !reflect.DeepEqual(oldValue, newValue) {
			return false
		}
	}
	return !claimReleasedIdle(oldEnv, newEnv)
}

// claimReleasedIdle lets automatic retirement and outdated executor
// replacement follow a run release instead of waiting for the claim's expiry.
func claimReleasedIdle(oldEnv, newEnv *unstructured.Unstructured) bool {
	return (unreferenced(newEnv) || conditionTrue(newEnv, executorOutdated)) &&
		textNested(oldEnv.Object, statusField, "activeRun", "claimID") != "" &&
		textNested(newEnv.Object, statusField, "activeRun", "claimID") == ""
}

func (r *Reconciler) enqueueRuntime(obj any) {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	var labels map[string]string
	switch value := obj.(type) {
	case *corev1.Pod:
		labels = value.Labels
	case *corev1.PersistentVolumeClaim:
		labels = value.Labels
	}
	if name := labels["execution.mecatl.dev/environment"]; name != "" {
		r.queue.Add(name)
	}
}
func (r *Reconciler) work(term *leaderTerm) {
	for r.process(term) {
	}
}

func (r *Reconciler) process(term *leaderTerm) bool {
	name, shutdown := r.queue.Get()
	if shutdown {
		return false
	}
	defer r.queue.Done(name)
	if !term.enter() {
		r.queue.Add(name)
		return false
	}
	defer term.exit()
	if err := r.Reconcile(term.ctx, name); err != nil {
		r.queue.AddRateLimited(name)
	} else {
		r.queue.Forget(name)
	}
	return true
}

// Reconcile converges one ExecutionEnvironment and its runtime resources.
func (r *Reconciler) Reconcile(ctx context.Context, name string) error {
	res := r.dynamic.Resource(ExecutionEnvironmentGVR).Namespace(r.namespace)
	env, err := res.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.Join(r.reconcileEnvironment(ctx, res, env), r.reconcileUnreferenced(ctx, env))
}

//nolint:gocyclo // Reconciliation order preserves lifecycle and fencing invariants.
func (r *Reconciler) reconcileEnvironment(
	ctx context.Context,
	res dynamic.ResourceInterface,
	env *unstructured.Unstructured,
) error {
	name := env.GetName()
	revoked := r.profiles.revoked(env)
	var stopErr error
	if revoked {
		stopErr = r.stopRevokedExecutor(ctx, env)
	}
	if requireCurrentSchema(env) != nil {
		return errors.Join(
			stopErr,
			r.setCondition(
				ctx,
				env,
				"Ready",
				false,
				"IncompatibleSchema",
				"only schema version 3 is supported",
			),
		)
	}
	env, err := r.snapshotSpec(ctx, res, env)
	if err != nil {
		return errors.Join(stopErr, err)
	}
	if revoked {
		if stopErr != nil {
			conditionErr := r.setCondition(
				ctx,
				env,
				"Ready",
				false,
				"InvalidTemplate",
				revokedMessage,
			)
			return errors.Join(stopErr, conditionErr)
		}
		if textNested(env.Object, "status", "lifecycleOperation", "id") == "" {
			return r.setCondition(ctx, env, "Ready", false, "InvalidTemplate", revokedMessage)
		}
	}
	// The admitted durable delete owns finalization, including after DELETE has
	// set deletionTimestamp. A peer must not re-arm the generic finalizer.
	if textNested(env.Object, "status", "lifecycleOperation", "type") == deleteRetiredEnvironment {
		return r.reconcileLifecycle(ctx, env)
	}
	if env.GetDeletionTimestamp() != nil {
		return r.reconcileDeletion(ctx, res, env)
	}
	if !contains(env.GetFinalizers(), environmentFinalizer) {
		updated := env.DeepCopy()
		updated.SetFinalizers(append(updated.GetFinalizers(), environmentFinalizer))
		if _, err := res.Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
			return err
		}
		return nil
	}
	if textNested(env.Object, "status", "lifecycleOperation", "id") != "" {
		return r.reconcileLifecycle(ctx, env)
	}
	if conditionTrue(env, "Retired") {
		return r.reclaimRetiredWorkspace(ctx, env)
	}
	if textNested(env.Object, "spec", "desired") == "Retiring" {
		return r.setCondition(ctx, env, "Ready", false, "UnsupportedRetirementRequest", "retirement requires the exact administrator lifecycle operation")
	}
	if textNested(env.Object, statusField, "fenceState") == fenceUnknown {
		return nil
	}
	p, err := environmentRecipe(env)
	if errors.Is(err, errRecipeMissing) {
		return r.setCondition(ctx, env, "Ready", false, "RecipeUnavailable",
			"execution recipe is not recorded and retained history has no matching definition")
	}
	if errors.Is(err, errRecipeRejected) {
		return r.setCondition(ctx, env, "Ready", false, "RecipeRejected", err.Error())
	}
	if err != nil {
		return r.setFenceUnknown(ctx, env, err.Error())
	}
	pvcName := resourceName("workspace", name)
	podName := resourceName("executor", name)
	pvc, err := r.ensurePVC(ctx, env, p, pvcName)
	if err != nil {
		return errors.Join(err, r.setCondition(ctx, env, "Ready", false, "PVCUnavailable", "workspace PVC unavailable"))
	}
	if pvc.Status.Phase == corev1.ClaimLost && !volumeLossRecovered(env) {
		return r.setFenceUnknown(ctx, env, "workspace volume is lost")
	}
	pod, err := r.ensurePod(ctx, env, p, podName, pvcName)
	outdated := errors.Is(err, errExecutorOutdated)
	if err != nil && !outdated {
		message := "executor Pod unavailable"
		if errors.Is(err, errServerCertificatePruned) {
			message = errServerCertificatePruned.Error()
		}
		conditionErr := r.setCondition(ctx, env, "Ready", false, "ExecutorUnavailable", message)
		return errors.Join(err, conditionErr)
	}
	ready := podReady(pod)
	refusal := ""
	if outdated {
		refusal = executorVersionRefusal(r.buildID, pod.Labels[providerVersionLabel])
	}
	if err := r.updateRuntimeStatus(ctx, env, pvc, pod, ready, outdated, refusal); err != nil {
		return err
	}
	if !ready {
		r.queue.AddAfter(name, time.Second)
		return nil
	}
	if outdated && refusal == "" {
		return r.replaceOutdatedExecutor(ctx, env, pod)
	}
	r.upgrades.backoff.forget(name)
	return nil
}

const revokedMessage = "execution template revision is revoked"

// snapshotSpec writes a backfilled recipe or a sticky revocation.
func (r *Reconciler) snapshotSpec(
	ctx context.Context,
	res dynamic.ResourceInterface,
	env *unstructured.Unstructured,
) (*unstructured.Unstructured, error) {
	updated := env.DeepCopy()
	changed, err := r.profiles.snapshotSpec(updated)
	if !changed || err != nil {
		return env, err
	}
	stored, err := res.Update(ctx, updated, metav1.UpdateOptions{})
	if err != nil {
		return nil, err
	}
	r.diagnostics.Log(ctx, port.LevelInfo, "execution environment spec snapshot recorded",
		"environment", env.GetName(), "revoked", specRevoked(stored))
	return stored, nil
}

func (r *Reconciler) stopRevokedExecutor(ctx context.Context, env *unstructured.Unstructured) error {
	name := textNested(env.Object, "status", "pod", "name")
	uid := textNested(env.Object, "status", "pod", "uid")
	if name == "" {
		name = resourceName("executor", env.GetName())
	}
	pod, err := r.kube.CoreV1().Pods(r.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if uid != "" && string(pod.UID) != uid || env.GetUID() == "" || !metav1.IsControlledBy(pod, env) {
		return errors.New("revoked executor identity cannot be verified")
	}
	if podTerminal(pod) {
		return nil
	}
	grace := int64(0)
	preconditions := &metav1.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion}
	if err := r.kube.CoreV1().Pods(r.namespace).Delete(ctx, name, metav1.DeleteOptions{GracePeriodSeconds: &grace, Preconditions: preconditions}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func (r *Reconciler) ensurePVC(ctx context.Context, env *unstructured.Unstructured, p resolvedProfile, name string) (*corev1.PersistentVolumeClaim, error) {
	pvcs := r.kube.CoreV1().PersistentVolumeClaims(r.namespace)
	cur, err := pvcs.Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		return cur, validatePVC(env, p, cur)
	}
	if !apierrors.IsNotFound(err) {
		return nil, err
	}
	if textNested(env.Object, "status", "pvc", "uid") != "" {
		return nil, errors.New("authoritative PVC disappeared; replacement is forbidden")
	}
	qty := p.StorageSize
	mode := corev1.PersistentVolumeFilesystem
	created, err := pvcs.Create(ctx, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"execution.mecatl.dev/environment": env.GetName(), "execution.mecatl.dev/revision": textNested(env.Object, "spec", "revision"), "execution.mecatl.dev/allocation-uid": string(env.GetUID())}}, Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, StorageClassName: &p.Spec.StorageClass, VolumeMode: &mode, Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: qty}}}}, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		created, err = pvcs.Get(ctx, name, metav1.GetOptions{})
	}
	if err != nil {
		return nil, err
	}
	return created, validatePVC(env, p, created)
}
func (r *Reconciler) ensurePod(ctx context.Context, env *unstructured.Unstructured, p resolvedProfile, name, pvc string) (*corev1.Pod, error) {
	if r.profiles.executorServiceAccount == "" || r.profiles.executorServiceAccount == "default" {
		return nil, errors.New("executor ServiceAccount must be dedicated")
	}
	if !r.profiles.executorTrust.valid() {
		return nil, errors.New("executor provider trust sources are not configured")
	}
	if err := ValidateExecutorImage(r.profiles.executorImage); err != nil {
		return nil, err
	}
	admitted, err := r.profiles.admittedCapabilities(env)
	if err != nil {
		return nil, err
	}
	inputs := executorPodInputs{
		pvc:            pvc,
		serviceAccount: r.profiles.executorServiceAccount,
		trust:          r.profiles.executorTrust,
		executorImage:  r.profiles.executorImage,
		serverArgs: executorServerArgs(
			admitted,
			p.Spec.MaxFileBytes,
			r.profiles.executorKeepalive.OrDefault(),
		),
	}
	pods := r.kube.CoreV1().Pods(r.namespace)
	cur, err := pods.Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		pin := readServerCertificatePin(env)
		inputs.tlsSecret = pin.SecretName
		drift := validatePod(env, p, inputs, cur)
		if drift != nil && !errors.Is(drift, errExecutorOutdated) {
			return cur, drift
		}
		if err := r.recordPinnedPod(ctx, env, pin, cur); err != nil {
			return cur, err
		}
		return cur, drift
	}
	if !apierrors.IsNotFound(err) {
		return nil, err
	}
	if textNested(env.Object, "status", "pod", "uid") != "" {
		return nil, errors.Join(
			&kubernetes.Error{Code: kubernetes.CodeFenceUnknown, Message: "previous executor termination unconfirmed"},
			r.setFenceUnknown(ctx, env, "previous executor disappearance is not externally fenced"),
		)
	}
	r.warnExecutorCAKeyMaterial(ctx, env.GetName())
	pin, err := r.ensureServerCertificate(ctx, env)
	if err != nil {
		return nil, err
	}
	inputs.tlsSecret = pin.SecretName
	cpuReq := p.CPURequest
	memReq := p.MemoryRequest
	cpuLim := p.CPULimit
	memLim := p.MemoryLimit
	ephemeralReq := p.EphemeralStorageRequest
	ephemeralLim := p.EphemeralStorageLimit
	tmpLim := p.TmpSizeLimit
	nonroot := true
	uid := int64(65532)
	noPriv := false
	ro := true
	pullSecrets := make([]corev1.LocalObjectReference, 0, len(p.Spec.ImagePullSecrets))
	for _, secret := range p.Spec.ImagePullSecrets {
		pullSecrets = append(pullSecrets, corev1.LocalObjectReference{Name: secret})
	}
	templateID := hashText(textNested(env.Object, "spec", "templateID"))[:16]
	workspaceVolume := corev1.Volume{Name: "workspace", VolumeSource: corev1.VolumeSource{
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvc},
	}}
	tmpVolume := corev1.Volume{Name: "tmp", VolumeSource: corev1.VolumeSource{
		EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &tmpLim},
	}}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				"execution.mecatl.dev/environment": env.GetName(),
				"execution.mecatl.dev/template-id": templateID,
				providerVersionLabel:               providerVersionLabelValue(buildinfo.BuildID),
			},
			Finalizers: []string{executorFinalizer},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: env.GetAPIVersion(),
				Kind:       env.GetKind(),
				Name:       env.GetName(),
				UID:        env.GetUID(),
				Controller: &nonroot,
			}},
		},
		Spec: corev1.PodSpec{
			ServiceAccountName:           r.profiles.executorServiceAccount,
			ImagePullSecrets:             pullSecrets,
			NodeSelector:                 maps.Clone(p.Spec.NodeSelector),
			Tolerations:                  expectedPodTolerations(p.Spec.Tolerations),
			AutomountServiceAccountToken: &noPriv,
			RuntimeClassName:             &p.Spec.RuntimeClassName,
			RestartPolicy:                corev1.RestartPolicyAlways,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: &nonroot,
				RunAsUser:    &uid,
				RunAsGroup:   &uid,
				FSGroup:      &uid,
				SeccompProfile: &corev1.SeccompProfile{
					Type: corev1.SeccompProfileTypeRuntimeDefault,
				},
			},
			Containers: []corev1.Container{{
				Name:            "executor",
				Image:           p.Spec.Image,
				ImagePullPolicy: corev1.PullIfNotPresent,
				Command:         executorServerCommand(),
				Args:            slices.Clone(inputs.serverArgs),
				Env:             executorEnv(),
				Ports:           executorServerPorts(),
				ReadinessProbe:  executorReadinessProbe(),
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: &noPriv,
					ReadOnlyRootFilesystem:   &ro,
					RunAsNonRoot:             &nonroot,
					RunAsUser:                &uid,
					Capabilities: &corev1.Capabilities{
						Drop: []corev1.Capability{"ALL"},
					},
				},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:              cpuReq,
						corev1.ResourceMemory:           memReq,
						corev1.ResourceEphemeralStorage: ephemeralReq,
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:              cpuLim,
						corev1.ResourceMemory:           memLim,
						corev1.ResourceEphemeralStorage: ephemeralLim,
					},
				},
				VolumeMounts: executorVolumeMounts(),
			}},
			Volumes: append(append(
				[]corev1.Volume{workspaceVolume, tmpVolume},
				executorTLSVolumes(pin.SecretName, r.profiles.executorTrust)...),
				newExecutorImageVolume(inputs.executorImage)),
		},
	}
	created, err := pods.Create(ctx, pod, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		created, err = pods.Get(ctx, name, metav1.GetOptions{})
	}
	if err != nil {
		return nil, err
	}
	if err := validatePod(env, p, inputs, created); err != nil {
		return created, err
	}
	return created, r.recordPinnedPod(ctx, env, pin, created)
}

type executorPodInputs struct {
	pvc            string
	serviceAccount string
	tlsSecret      string
	trust          ExecutorTrust
	executorImage  string
	serverArgs     []string
}

func expectedPodTolerations(configured []corev1.Toleration) []corev1.Toleration {
	tolerations := append([]corev1.Toleration(nil), configured...)
	for _, key := range []string{"node.kubernetes.io/not-ready", "node.kubernetes.io/unreachable"} {
		if toleratesDefaultNoExecute(tolerations, key) {
			continue
		}
		seconds := int64(300)
		tolerations = append(tolerations, corev1.Toleration{Key: key, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: &seconds})
	}
	return tolerations
}

func toleratesDefaultNoExecute(tolerations []corev1.Toleration, key string) bool {
	for _, toleration := range tolerations {
		if toleration.Key == key && toleration.Effect == corev1.TaintEffectNoExecute {
			return true
		}
	}
	return false
}

func validPodTolerations(got, configured []corev1.Toleration) bool {
	if reflect.DeepEqual(got, expectedPodTolerations(configured)) || reflect.DeepEqual(got, configured) {
		return true
	}
	// Older Pods could have received cluster-configured DefaultTolerationSeconds.
	// Only the exact admission key/operator/value/effect suffix may vary in duration.
	want := expectedPodTolerations(configured)
	if len(got) != len(want) || (len(configured) != 0 && !reflect.DeepEqual(got[:len(configured)], configured)) {
		return false
	}
	for i := len(configured); i < len(want); i++ {
		if got[i].Key != want[i].Key || got[i].Operator != corev1.TolerationOpExists || got[i].Value != "" || got[i].Effect != corev1.TaintEffectNoExecute || got[i].TolerationSeconds == nil || *got[i].TolerationSeconds < 0 || *got[i].TolerationSeconds > maxTolerationSeconds {
			return false
		}
	}
	return true
}

func equalNodeSelectors(got, want map[string]string) bool {
	return len(got) == 0 && len(want) == 0 || reflect.DeepEqual(got, want)
}

func validatePVC(env *unstructured.Unstructured, p resolvedProfile, pvc *corev1.PersistentVolumeClaim) error {
	storedUID := textNested(env.Object, "status", "pvc", "uid")
	qty, ok := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	if pvc.Labels["execution.mecatl.dev/environment"] != env.GetName() || pvc.Labels["execution.mecatl.dev/revision"] != textNested(env.Object, "spec", "revision") || pvc.Labels["execution.mecatl.dev/allocation-uid"] != string(env.GetUID()) || len(pvc.OwnerReferences) != 0 || (storedUID != "" && storedUID != string(pvc.UID)) || pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName != p.Spec.StorageClass || len(pvc.Spec.AccessModes) != 1 || pvc.Spec.AccessModes[0] != corev1.ReadWriteOnce || pvc.Spec.VolumeMode == nil || *pvc.Spec.VolumeMode != corev1.PersistentVolumeFilesystem || !ok || qty.Cmp(p.StorageSize) != 0 {
		return errors.New("PVC ownership or immutable specification mismatch")
	}
	return nil
}

func validatePod( //nolint:gocyclo // Every security-sensitive immutable field is checked.
	env *unstructured.Unstructured, p resolvedProfile, inputs executorPodInputs, pod *corev1.Pod,
) error {
	if pod.DeletionTimestamp != nil {
		return errors.New("pod is terminating")
	}
	storedUID := textNested(env.Object, "status", "pod", "uid")
	if pod.Labels["execution.mecatl.dev/environment"] != env.GetName() || pod.Labels["execution.mecatl.dev/template-id"] != hashText(textNested(env.Object, "spec", "templateID"))[:16] || (storedUID != "" && storedUID != string(pod.UID)) || len(pod.OwnerReferences) != 1 {
		return errors.New("pod ownership identity mismatch")
	}
	owner := pod.OwnerReferences[0]
	if owner.APIVersion != env.GetAPIVersion() || owner.Kind != env.GetKind() || owner.Name != env.GetName() || owner.UID != env.GetUID() || owner.Controller == nil || !*owner.Controller || !reflect.DeepEqual(pod.Finalizers, []string{executorFinalizer}) {
		return errors.New("pod controller ownership mismatch")
	}
	if inputs.serviceAccount == "" ||
		inputs.serviceAccount == "default" ||
		pod.Spec.ServiceAccountName != inputs.serviceAccount ||
		len(pod.Spec.ImagePullSecrets) != len(p.Spec.ImagePullSecrets) {
		return errors.New("pod service account or image pull secrets mismatch")
	}
	for i, secret := range p.Spec.ImagePullSecrets {
		if pod.Spec.ImagePullSecrets[i].Name != secret {
			return errors.New("pod image pull secrets mismatch")
		}
	}
	if !equalNodeSelectors(pod.Spec.NodeSelector, p.Spec.NodeSelector) || !validPodTolerations(pod.Spec.Tolerations, p.Spec.Tolerations) || pod.Spec.Affinity != nil {
		return errors.New("pod scheduling specification mismatch")
	}
	if pod.Spec.RestartPolicy != corev1.RestartPolicyAlways ||
		pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken ||
		pod.Spec.RuntimeClassName == nil || *pod.Spec.RuntimeClassName != p.Spec.RuntimeClassName ||
		len(pod.Spec.Containers) != 1 ||
		len(pod.Spec.InitContainers) != 0 ||
		len(pod.Spec.EphemeralContainers) != 0 ||
		len(pod.Spec.Volumes) != 4 && len(pod.Spec.Volumes) != 5 {
		return errors.New("pod immutable specification mismatch")
	}
	psc := pod.Spec.SecurityContext
	if psc == nil || psc.RunAsNonRoot == nil || !*psc.RunAsNonRoot || psc.RunAsUser == nil || *psc.RunAsUser != 65532 || psc.RunAsGroup == nil || *psc.RunAsGroup != 65532 || psc.FSGroup == nil || *psc.FSGroup != 65532 || psc.SeccompProfile == nil || psc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		return errors.New("pod security context mismatch")
	}
	c := pod.Spec.Containers[0]
	if c.Name != "executor" ||
		c.Image != p.Spec.Image ||
		!validExecutorHooks(&c) ||
		!reflect.DeepEqual(
			withoutExecutorImageMount(c.VolumeMounts),
			withoutExecutorImageMount(executorVolumeMounts()),
		) {
		return errors.New("executor container specification mismatch")
	}
	cs := c.SecurityContext
	if cs == nil || cs.AllowPrivilegeEscalation == nil || *cs.AllowPrivilegeEscalation || cs.ReadOnlyRootFilesystem == nil || !*cs.ReadOnlyRootFilesystem || cs.RunAsNonRoot == nil || !*cs.RunAsNonRoot || cs.RunAsUser == nil || *cs.RunAsUser != 65532 || cs.Capabilities == nil || !reflect.DeepEqual(cs.Capabilities.Drop, []corev1.Capability{"ALL"}) {
		return errors.New("executor container security mismatch")
	}
	wantRequests := corev1.ResourceList{corev1.ResourceCPU: p.CPURequest, corev1.ResourceMemory: p.MemoryRequest, corev1.ResourceEphemeralStorage: p.EphemeralStorageRequest}
	wantLimits := corev1.ResourceList{corev1.ResourceCPU: p.CPULimit, corev1.ResourceMemory: p.MemoryLimit, corev1.ResourceEphemeralStorage: p.EphemeralStorageLimit}
	workspace, tmp := pod.Spec.Volumes[0], pod.Spec.Volumes[1]
	if !reflect.DeepEqual(c.Resources.Requests, wantRequests) ||
		!reflect.DeepEqual(c.Resources.Limits, wantLimits) ||
		workspace.Name != "workspace" || workspace.PersistentVolumeClaim == nil ||
		workspace.PersistentVolumeClaim.ClaimName != inputs.pvc ||
		tmp.Name != "tmp" || tmp.EmptyDir == nil || tmp.EmptyDir.SizeLimit == nil ||
		tmp.EmptyDir.SizeLimit.Cmp(p.TmpSizeLimit) != 0 {
		return errors.New("executor resources or volumes mismatch")
	}
	if !validExecutorTLSVolumes(pod.Spec.Volumes[2:4], inputs.tlsSecret, inputs.trust) {
		return errors.New("executor certificate or provider trust volume mismatch")
	}
	volumes := pod.Spec.Volumes
	if inputs.executorImage == "" || len(volumes) == 5 && !isExecutorImageVolume(volumes[4]) {
		return errors.New("executor image volume mismatch")
	}
	wantImage := []corev1.Volume{newExecutorImageVolume(inputs.executorImage)}
	if currentExecutorServer(&c, inputs.serverArgs) &&
		reflect.DeepEqual(volumes[4:], wantImage) &&
		reflect.DeepEqual(c.VolumeMounts, executorVolumeMounts()) {
		return nil
	}
	if storedUID == "" {
		return errors.New("unrecorded executor Pod does not match this provider release")
	}
	return errExecutorOutdated
}

func (r *Reconciler) reconcileDeletion(ctx context.Context, _ dynamic.ResourceInterface, env *unstructured.Unstructured) error {
	return r.setCondition(ctx, env, "DeletionBlocked", true, "ExactLifecycleRequired", "deletion requires the exact retained-environment lifecycle operation")
}
func (r *Reconciler) updateRuntimeStatus(
	ctx context.Context,
	env *unstructured.Unstructured,
	pvc *corev1.PersistentVolumeClaim,
	pod *corev1.Pod,
	ready bool,
	outdated bool,
	refusal string,
) error {
	return r.updateStatus(ctx, env, func(o *unstructured.Unstructured) error {
		if !runtimeObservationMatches(o, env) {
			return lifecycleConflict()
		}
		if textNested(o.Object, statusField, "fenceState") == fenceUnknown {
			return nil
		}
		_ = unstructured.SetNestedMap(o.Object, map[string]any{"name": pvc.Name, "uid": string(pvc.UID)}, "status", "pvc")
		_ = unstructured.SetNestedMap(o.Object, map[string]any{"name": pod.Name, "uid": string(pod.UID)}, "status", "pod")
		_ = unstructured.SetNestedField(o.Object, o.GetGeneration(), "status", "observedGeneration")
		setConditionObject(o, "Ready", ready, "Reconciled", map[bool]string{true: "PVC and executor Pod are ready", false: "waiting for executor Pod readiness"}[ready])
		setExecutorOutdated(o, outdated, refusal)
		if !outdated || refusal != "" || replacementRequestedFor(o) != string(pod.UID) {
			unstructured.RemoveNestedField(o.Object, statusField, replacementRequest)
		}
		return nil
	})
}

// volumeLossRecovered reports whether recovery proved the current executor terminal,
// so a lost volume no longer fences and the environment can be retired.
func volumeLossRecovered(env *unstructured.Unstructured) bool {
	podUID := textNested(env.Object, statusField, "pod", "uid")
	return podUID != "" &&
		textNested(env.Object, statusField, "terminationProof", "podUID") == podUID &&
		textNested(env.Object, statusField, "terminationProof", "pvcUID") ==
			textNested(env.Object, statusField, "pvc", "uid") &&
		intNested(env.Object, statusField, "terminationProof", "epoch") ==
			intNested(env.Object, statusField, "epoch")
}

func (r *Reconciler) setFenceUnknown(ctx context.Context, env *unstructured.Unstructured, msg string) error {
	return r.updateStatus(ctx, env, func(o *unstructured.Unstructured) error {
		if !runtimeObservationMatches(o, env) {
			return lifecycleConflict()
		}
		_ = unstructured.SetNestedField(o.Object, fenceUnknown, "status", "fenceState")
		setConditionObject(o, "Ready", false, fenceUnknown, msg)
		return nil
	})
}
func (r *Reconciler) setCondition(ctx context.Context, env *unstructured.Unstructured, name string, status bool, reason, msg string) error {
	return r.updateStatus(ctx, env, func(o *unstructured.Unstructured) error { setConditionObject(o, name, status, reason, msg); return nil })
}
func (r *Reconciler) updateStatus(ctx context.Context, env *unstructured.Unstructured, fn func(*unstructured.Unstructured) error) error {
	_, err := r.updateStoredStatus(ctx, env, fn)
	return err
}

// updateStoredStatus returns the object as the API server stored it, after schema pruning.
func (r *Reconciler) updateStoredStatus(
	ctx context.Context, env *unstructured.Unstructured, fn func(*unstructured.Unstructured) error,
) (*unstructured.Unstructured, error) {
	res := r.dynamic.Resource(ExecutionEnvironmentGVR).Namespace(r.namespace)
	for i := 0; i < 5; i++ {
		cur, err := res.Get(ctx, env.GetName(), metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		before, _, _ := unstructured.NestedMap(cur.Object, "status")
		if err := fn(cur); err != nil {
			return nil, err
		}
		after, _, _ := unstructured.NestedMap(cur.Object, "status")
		if reflect.DeepEqual(before, after) {
			return cur, nil
		}
		stored, err := res.UpdateStatus(ctx, cur, metav1.UpdateOptions{})
		if err == nil {
			return stored, nil
		}
		if !apierrors.IsConflict(err) {
			return nil, err
		}
	}
	return nil, errors.New("status update conflict limit exceeded")
}
func setConditionObject(o *unstructured.Unstructured, name string, status bool, reason, msg string) {
	conds, _, _ := unstructured.NestedSlice(o.Object, "status", "conditions")
	st := "False"
	if status {
		st = "True"
	}
	replacement := map[string]any{"type": name, "status": st, "reason": reason, "message": msg, "observedGeneration": o.GetGeneration()}
	next := make([]any, 0, len(conds)+1)
	replaced := false
	for _, value := range conds {
		condition, ok := value.(map[string]any)
		if !ok || text(condition, "type") != name {
			next = append(next, value)
			continue
		}
		if replaced {
			continue
		}
		transitionTime := text(condition, "lastTransitionTime")
		if text(condition, "status") != st || transitionTime == "" {
			transitionTime = time.Now().UTC().Format(time.RFC3339)
		}
		replacement["lastTransitionTime"] = transitionTime
		next = append(next, replacement)
		replaced = true
	}
	if !replaced {
		replacement["lastTransitionTime"] = time.Now().UTC().Format(time.RFC3339)
		next = append(next, replacement)
	}
	_ = unstructured.SetNestedSlice(o.Object, next, "status", "conditions")
}
func podReady(p *corev1.Pod) bool {
	if p == nil || p.DeletionTimestamp != nil {
		return false
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}
func resourceName(prefix, env string) string {
	name := prefix + "-" + strings.TrimPrefix(env, "exec-")
	if len(name) > 63 {
		name = name[:63]
	}
	return strings.TrimRight(name, "-")
}
