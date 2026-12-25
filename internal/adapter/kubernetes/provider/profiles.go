package provider

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
)

const maxTolerationSeconds int64 = 86400

// Capabilities a template revision can declare.
const (
	CapabilityFilesystem        = "filesystem"
	CapabilityForegroundCommand = "foreground-command"
)

// ProfileSpec defines immutable image, storage, resource, and operation bounds.
type ProfileSpec struct {
	Image                   string              `yaml:"image"`
	StorageClass            string              `yaml:"storageClass"`
	StorageSize             string              `yaml:"storageSize"`
	CPURequest              string              `yaml:"cpuRequest"`
	MemoryRequest           string              `yaml:"memoryRequest"`
	CPULimit                string              `yaml:"cpuLimit"`
	MemoryLimit             string              `yaml:"memoryLimit"`
	EphemeralStorageRequest string              `yaml:"ephemeralStorageRequest"`
	EphemeralStorageLimit   string              `yaml:"ephemeralStorageLimit"`
	TmpSizeLimit            string              `yaml:"tmpSizeLimit"`
	RuntimeClassName        string              `yaml:"runtimeClassName"`
	ImagePullSecrets        []string            `yaml:"imagePullSecrets,omitempty"`
	NodeSelector            map[string]string   `yaml:"nodeSelector,omitempty"`
	Tolerations             []corev1.Toleration `yaml:"tolerations,omitempty"`
	MaxFileBytes            int64               `yaml:"maxFileBytes"`
	MaxCommandBytes         int64               `yaml:"maxCommandBytes"`
	MaxCommandDuration      time.Duration       `yaml:"maxCommandDuration"`
	// Capabilities is the maximum set; absent means every capability.
	Capabilities []string `yaml:"capabilities,omitempty" json:"capabilities"`
}

// Profiles pairs the live template catalog with per-replica executor settings.
type Profiles struct {
	catalog                atomic.Pointer[templateCatalog]
	executorServiceAccount string
	executorTrust          ExecutorTrust
	executorKeepalive      kubernetes.ExecutorKeepalive
	executorImage          string
}

// templateCatalog is one immutable snapshot of the operator's catalog ConfigMap.
type templateCatalog struct {
	byName          map[string]resolvedProfile
	defaultRevision map[string]string
	// revisions contains every operator-retained execution definition, including
	// definitions no longer eligible for new bindings.
	revisions     map[string]map[string]resolvedProfile
	eligibility   map[string]map[string]TemplatePolicy
	retention     map[string]map[string]WorkspaceRetention
	capacityLimit map[string]int
	display       map[string]map[string]TemplateDisplay
	history       map[string]map[string]ProfileSpec
	source        map[string]string
}

var emptyCatalog = &templateCatalog{}

func newProfiles(c *templateCatalog) *Profiles {
	p := &Profiles{}
	p.catalog.Store(c)
	return p
}

// current returns the snapshot every read in one decision must share.
func (p *Profiles) current() *templateCatalog {
	if p == nil {
		return emptyCatalog
	}
	if c := p.catalog.Load(); c != nil {
		return c
	}
	return emptyCatalog
}

// WithExecutorServiceAccount sets the chart-owned identity for Pod construction and validation.
func (p *Profiles) WithExecutorServiceAccount(name string) *Profiles {
	p.executorServiceAccount = name
	return p
}

// WithExecutorTrust sets the provider trust sources mounted into executor Pods.
func (p *Profiles) WithExecutorTrust(trust ExecutorTrust) *Profiles {
	p.executorTrust = trust
	return p
}

// WithExecutorKeepalive sets the keepalive passed to new executor Pods.
func (p *Profiles) WithExecutorKeepalive(keepalive kubernetes.ExecutorKeepalive) *Profiles {
	p.executorKeepalive = keepalive
	return p
}

// WithExecutorImage sets the image executor Pods mount at /.mecatl.
func (p *Profiles) WithExecutorImage(ref string) *Profiles {
	p.executorImage = ref
	return p
}

// ValidateExecutorImage requires a digest-pinned reference.
func ValidateExecutorImage(ref string) error {
	if !pinnedImage.MatchString(ref) {
		return errors.New("executor image must be digest-pinned")
	}
	return nil
}

type resolvedProfile struct {
	Spec                    ProfileSpec
	Digest                  string
	StorageSize             resource.Quantity
	CPURequest              resource.Quantity
	MemoryRequest           resource.Quantity
	CPULimit                resource.Quantity
	MemoryLimit             resource.Quantity
	EphemeralStorageRequest resource.Quantity
	EphemeralStorageLimit   resource.Quantity
	TmpSizeLimit            resource.Quantity
}

var pinnedImage = regexp.MustCompile(`^[^[:space:]@]+@sha256:[0-9a-fA-F]{64}$`)

func validateProfile(name string, s ProfileSpec) (resolvedProfile, error) {
	if name == "" || strings.ContainsAny(name, "/\\") {
		return resolvedProfile{}, fmt.Errorf("invalid profile name %q", name)
	}
	if !pinnedImage.MatchString(s.Image) {
		return resolvedProfile{}, fmt.Errorf("profile %q image must be digest-pinned", name)
	}
	if s.StorageClass == "" || s.StorageSize == "" {
		return resolvedProfile{}, fmt.Errorf("profile %q requires explicit storage class and size", name)
	}
	if s.CPURequest == "" || s.MemoryRequest == "" || s.CPULimit == "" || s.MemoryLimit == "" || s.EphemeralStorageRequest == "" || s.EphemeralStorageLimit == "" || s.TmpSizeLimit == "" || s.RuntimeClassName == "" {
		return resolvedProfile{}, fmt.Errorf("profile %q requires explicit resource requests, limits, tmp size, and runtime class", name)
	}
	quantities, err := resolveProfileQuantities(name, s)
	if err != nil {
		return resolvedProfile{}, err
	}
	if !validExecutionBounds(s) {
		return resolvedProfile{}, fmt.Errorf("profile %q has invalid execution bounds", name)
	}
	if err := validateImagePullSecrets(name, s.ImagePullSecrets); err != nil {
		return resolvedProfile{}, err
	}
	if err := validateScheduling(name, s.NodeSelector, s.Tolerations); err != nil {
		return resolvedProfile{}, err
	}
	if err := validateCapabilities(name, s.Capabilities); err != nil {
		return resolvedProfile{}, err
	}
	return quantities, nil
}

// canonicalCapabilities makes the declared set order-independent and spells
// out the default, so a revision pins its capabilities rather than a default.
func canonicalCapabilities(declared []string) []string {
	if declared == nil {
		return []string{CapabilityFilesystem, CapabilityForegroundCommand}
	}
	return slices.Sorted(slices.Values(declared))
}

func validateCapabilities(name string, declared []string) error {
	if declared == nil {
		return nil
	}
	seen := make(map[string]bool, len(declared))
	for _, capability := range declared {
		if capability != CapabilityFilesystem && capability != CapabilityForegroundCommand {
			return fmt.Errorf("profile %q has unknown capability %q", name, capability)
		}
		if seen[capability] {
			return fmt.Errorf("profile %q has duplicate capability %q", name, capability)
		}
		seen[capability] = true
	}
	// File-only and command-only environments are not supported yet.
	if len(seen) != 2 {
		return fmt.Errorf("profile %q must declare both %q and %q",
			name, CapabilityFilesystem, CapabilityForegroundCommand)
	}
	return nil
}

func validateScheduling(name string, nodeSelector map[string]string, tolerations []corev1.Toleration) error {
	if len(nodeSelector) > 32 {
		return fmt.Errorf("profile %q has too many nodeSelector entries", name)
	}
	for key, value := range nodeSelector {
		if len(validation.IsQualifiedName(key)) != 0 || len(validation.IsValidLabelValue(value)) != 0 {
			return fmt.Errorf("profile %q has invalid nodeSelector %q", name, key)
		}
	}
	if len(tolerations) > 16 {
		return fmt.Errorf("profile %q has too many tolerations", name)
	}
	for i, toleration := range tolerations {
		if err := validateToleration(toleration); err != nil {
			return fmt.Errorf("profile %q toleration %d: %w", name, i, err)
		}
		for _, previous := range tolerations[:i] {
			if reflect.DeepEqual(previous, toleration) {
				return fmt.Errorf("profile %q has duplicate toleration", name)
			}
		}
	}
	return nil
}

func validateToleration(t corev1.Toleration) error {
	if t.Key != "" && len(validation.IsQualifiedName(t.Key)) != 0 {
		return fmt.Errorf("invalid key %q", t.Key)
	}
	if t.Operator != corev1.TolerationOpExists && t.Operator != corev1.TolerationOpEqual {
		return fmt.Errorf("invalid operator %q", t.Operator)
	}
	if t.Operator == corev1.TolerationOpExists && t.Value != "" {
		return errors.New("exists operator requires an empty value")
	}
	if t.Operator == corev1.TolerationOpEqual && t.Key == "" {
		return errors.New("equal operator requires a key")
	}
	if t.Operator == corev1.TolerationOpEqual && len(validation.IsValidLabelValue(t.Value)) != 0 {
		return fmt.Errorf("invalid value %q", t.Value)
	}
	if t.Effect != "" && t.Effect != corev1.TaintEffectNoSchedule && t.Effect != corev1.TaintEffectPreferNoSchedule && t.Effect != corev1.TaintEffectNoExecute {
		return fmt.Errorf("invalid effect %q", t.Effect)
	}
	if t.TolerationSeconds != nil && (*t.TolerationSeconds < 0 || *t.TolerationSeconds > maxTolerationSeconds || t.Effect != corev1.TaintEffectNoExecute) {
		return fmt.Errorf("tolerationSeconds must be between 0 and %d and requires the NoExecute effect", maxTolerationSeconds)
	}
	return nil
}

func validateImagePullSecrets(name string, secrets []string) error {
	if len(secrets) > 8 {
		return fmt.Errorf("profile %q has too many imagePullSecrets", name)
	}
	seen := make(map[string]bool, len(secrets))
	for _, secret := range secrets {
		if len(validation.IsDNS1123Subdomain(secret)) != 0 || seen[secret] {
			return fmt.Errorf("profile %q has invalid or duplicate imagePullSecret %q", name, secret)
		}
		for _, label := range strings.Split(secret, ".") {
			if len(validation.IsDNS1123Label(label)) != 0 {
				return fmt.Errorf("profile %q has invalid imagePullSecret %q", name, secret)
			}
		}
		seen[secret] = true
	}
	return nil
}

func resolveProfileQuantities(name string, s ProfileSpec) (resolvedProfile, error) {
	storage, err := positiveQuantity(name, "storageSize", s.StorageSize)
	if err != nil {
		return resolvedProfile{}, err
	}
	cpuRequest, err := positiveQuantity(name, "cpuRequest", s.CPURequest)
	if err != nil {
		return resolvedProfile{}, err
	}
	memoryRequest, err := positiveQuantity(name, "memoryRequest", s.MemoryRequest)
	if err != nil {
		return resolvedProfile{}, err
	}
	cpuLimit, err := positiveQuantity(name, "cpuLimit", s.CPULimit)
	if err != nil {
		return resolvedProfile{}, err
	}
	memoryLimit, err := positiveQuantity(name, "memoryLimit", s.MemoryLimit)
	if err != nil {
		return resolvedProfile{}, err
	}
	ephemeralRequest, err := positiveQuantity(name, "ephemeralStorageRequest", s.EphemeralStorageRequest)
	if err != nil {
		return resolvedProfile{}, err
	}
	ephemeralLimit, err := positiveQuantity(name, "ephemeralStorageLimit", s.EphemeralStorageLimit)
	if err != nil {
		return resolvedProfile{}, err
	}
	tmpLimit, err := positiveQuantity(name, "tmpSizeLimit", s.TmpSizeLimit)
	if err != nil {
		return resolvedProfile{}, err
	}
	if cpuRequest.Cmp(cpuLimit) > 0 {
		return resolvedProfile{}, fmt.Errorf("profile %q cpuRequest exceeds cpuLimit", name)
	}
	if memoryRequest.Cmp(memoryLimit) > 0 {
		return resolvedProfile{}, fmt.Errorf("profile %q memoryRequest exceeds memoryLimit", name)
	}
	if ephemeralRequest.Cmp(ephemeralLimit) > 0 || tmpLimit.Cmp(ephemeralLimit) > 0 {
		return resolvedProfile{}, fmt.Errorf("profile %q ephemeral storage request or tmp limit exceeds ephemeral storage limit", name)
	}
	return resolvedProfile{StorageSize: storage, CPURequest: cpuRequest, MemoryRequest: memoryRequest, CPULimit: cpuLimit, MemoryLimit: memoryLimit, EphemeralStorageRequest: ephemeralRequest, EphemeralStorageLimit: ephemeralLimit, TmpSizeLimit: tmpLimit}, nil
}

func validExecutionBounds(s ProfileSpec) bool {
	return s.MaxFileBytes > 0 && s.MaxFileBytes <= 5<<20 &&
		s.MaxCommandBytes > 0 && s.MaxCommandBytes <= 1<<20 &&
		s.MaxCommandDuration > 0 && s.MaxCommandDuration <= MaxCommandDuration
}

func positiveQuantity(profile, field, value string) (resource.Quantity, error) {
	quantity, err := resource.ParseQuantity(value)
	if err != nil {
		return resource.Quantity{}, fmt.Errorf("profile %q %s is invalid: %w", profile, field, err)
	}
	if quantity.Sign() <= 0 {
		return resource.Quantity{}, fmt.Errorf("profile %q %s must be positive", profile, field)
	}
	return quantity, nil
}

//nolint:unparam // Production callers use the sole configured legacy profile; tests cover other names.
func (p *Profiles) get(name string) (resolvedProfile, bool) {
	v, ok := p.current().byName[name]
	return v, ok
}

func (p *Profiles) clusterResources() (runtimeClasses, storageClasses []string) {
	c := p.current()
	runtimes := make(map[string]struct{}, len(c.byName))
	storage := make(map[string]struct{}, len(c.byName))
	for id, revisions := range c.revisions {
		for revision, template := range revisions {
			if c.eligibility[id][revision] != (TemplatePolicy{}) {
				continue
			}
			runtimes[template.Spec.RuntimeClassName] = struct{}{}
			storage[template.Spec.StorageClass] = struct{}{}
		}
	}
	for _, profile := range c.byName {
		runtimes[profile.Spec.RuntimeClassName] = struct{}{}
		storage[profile.Spec.StorageClass] = struct{}{}
	}
	for name := range runtimes {
		runtimeClasses = append(runtimeClasses, name)
	}
	for name := range storage {
		storageClasses = append(storageClasses, name)
	}
	sort.Strings(runtimeClasses)
	sort.Strings(storageClasses)
	return runtimeClasses, storageClasses
}
