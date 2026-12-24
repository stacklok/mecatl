package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/goccy/go-yaml"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utiljson "k8s.io/apimachinery/pkg/util/json"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
)

const (
	recipeField  = "recipe"
	revokedField = "revoked"
)

var (
	errRecipeMissing   = errors.New("execution recipe is not recorded")
	errRecipeMismatch  = errors.New("execution recipe does not match its template digest")
	errRecipeRejected  = errors.New("execution recipe fails this release's template validation")
	errTemplateRevoked = errors.New(revokedMessage)
)

// recipeWire is the spec.recipe encoding of ProfileSpec. Pointer collections
// keep an authored empty list or map distinct from an omitted one, because
// CanonicalTemplateRevision hashes them differently.
type recipeWire struct {
	Image                   string               `json:"image"`
	StorageClass            string               `json:"storageClass"`
	StorageSize             string               `json:"storageSize"`
	CPURequest              string               `json:"cpuRequest"`
	MemoryRequest           string               `json:"memoryRequest"`
	CPULimit                string               `json:"cpuLimit"`
	MemoryLimit             string               `json:"memoryLimit"`
	EphemeralStorageRequest string               `json:"ephemeralStorageRequest"`
	EphemeralStorageLimit   string               `json:"ephemeralStorageLimit"`
	TmpSizeLimit            string               `json:"tmpSizeLimit"`
	RuntimeClassName        string               `json:"runtimeClassName"`
	ImagePullSecrets        *[]string            `json:"imagePullSecrets,omitempty"`
	NodeSelector            *map[string]string   `json:"nodeSelector,omitempty"`
	Tolerations             *[]corev1.Toleration `json:"tolerations,omitempty"`
	MaxFileBytes            int64                `json:"maxFileBytes"`
	MaxCommandBytes         int64                `json:"maxCommandBytes"`
	MaxCommandDuration      string               `json:"maxCommandDuration"`
	Capabilities            []string             `json:"capabilities"`
}

func recipeObject(s ProfileSpec) (map[string]any, error) {
	w := recipeWire{
		Image:                   s.Image,
		StorageClass:            s.StorageClass,
		StorageSize:             s.StorageSize,
		CPURequest:              s.CPURequest,
		MemoryRequest:           s.MemoryRequest,
		CPULimit:                s.CPULimit,
		MemoryLimit:             s.MemoryLimit,
		EphemeralStorageRequest: s.EphemeralStorageRequest,
		EphemeralStorageLimit:   s.EphemeralStorageLimit,
		TmpSizeLimit:            s.TmpSizeLimit,
		RuntimeClassName:        s.RuntimeClassName,
		MaxFileBytes:            s.MaxFileBytes,
		MaxCommandBytes:         s.MaxCommandBytes,
		MaxCommandDuration:      s.MaxCommandDuration.String(),
		Capabilities:            canonicalCapabilities(s.Capabilities),
	}
	if s.ImagePullSecrets != nil {
		w.ImagePullSecrets = &s.ImagePullSecrets
	}
	if s.NodeSelector != nil {
		w.NodeSelector = &s.NodeSelector
	}
	if s.Tolerations != nil {
		w.Tolerations = &s.Tolerations
	}
	raw, err := json.Marshal(w)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	return out, utiljson.Unmarshal(raw, &out)
}

func decodeRecipe(m map[string]any) (ProfileSpec, error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return ProfileSpec{}, err
	}
	var w recipeWire
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&w); err != nil {
		return ProfileSpec{}, err
	}
	duration, err := time.ParseDuration(w.MaxCommandDuration)
	if err != nil {
		return ProfileSpec{}, err
	}
	s := ProfileSpec{
		Image:                   w.Image,
		StorageClass:            w.StorageClass,
		StorageSize:             w.StorageSize,
		CPURequest:              w.CPURequest,
		MemoryRequest:           w.MemoryRequest,
		CPULimit:                w.CPULimit,
		MemoryLimit:             w.MemoryLimit,
		EphemeralStorageRequest: w.EphemeralStorageRequest,
		EphemeralStorageLimit:   w.EphemeralStorageLimit,
		TmpSizeLimit:            w.TmpSizeLimit,
		RuntimeClassName:        w.RuntimeClassName,
		MaxFileBytes:            w.MaxFileBytes,
		MaxCommandBytes:         w.MaxCommandBytes,
		MaxCommandDuration:      duration,
		Capabilities:            w.Capabilities,
	}
	if w.ImagePullSecrets != nil {
		s.ImagePullSecrets = *w.ImagePullSecrets
	}
	if w.NodeSelector != nil {
		s.NodeSelector = *w.NodeSelector
	}
	if w.Tolerations != nil {
		s.Tolerations = *w.Tolerations
	}
	return s, nil
}

// TemplateSnapshot returns the ExecutionEnvironment spec fields that pin a
// catalog revision to an environment.
func (p *Profiles) TemplateSnapshot(id, revision string) (map[string]any, error) {
	profile, ok := p.getRevision(id, revision)
	if !ok {
		return nil, errors.New("execution template revision not found")
	}
	return snapshotFields(id, revision, profile)
}

func snapshotFields(id, revision string, p resolvedProfile) (map[string]any, error) {
	recipe, err := recipeObject(p.Spec)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"templateID":       id,
		"templateRevision": revision,
		"templateDigest":   p.Digest,
		"image":            p.Spec.Image,
		"storageClass":     p.Spec.StorageClass,
		"storageSize":      p.Spec.StorageSize,
		"resources": map[string]any{
			"cpuRequest":    p.Spec.CPURequest,
			"memoryRequest": p.Spec.MemoryRequest,
			"cpuLimit":      p.Spec.CPULimit,
			"memoryLimit":   p.Spec.MemoryLimit,
		},
		recipeField: recipe,
	}, nil
}

func templateDigest(revision string) string {
	return "sha256:" + strings.TrimPrefix(revision, "v1-")
}

// environmentRecipe recomputes the canonical digest of spec.recipe and
// requires it to match the environment's template identity and snapshot.
// The digest is the integrity authority: a matching recipe that a later
// release's validation rejects is refused but never fenced.
func environmentRecipe(env *unstructured.Unstructured) (resolvedProfile, error) {
	raw, found, err := unstructured.NestedMap(env.Object, "spec", recipeField)
	if err != nil {
		return resolvedProfile{}, errRecipeMismatch
	}
	if !found {
		return resolvedProfile{}, errRecipeMissing
	}
	spec, err := decodeRecipe(raw)
	if err != nil {
		return resolvedProfile{}, errRecipeMismatch
	}
	revision, err := CanonicalTemplateRevision(spec)
	if err != nil || revision != textNested(env.Object, "spec", "templateRevision") ||
		templateDigest(revision) != textNested(env.Object, "spec", "templateDigest") ||
		!snapshotMatches(env, spec) {
		return resolvedProfile{}, errRecipeMismatch
	}
	resolved, err := validateProfile(textNested(env.Object, "spec", "templateID"), spec)
	if err != nil {
		return resolvedProfile{}, errRecipeRejected
	}
	spec.Capabilities = canonicalCapabilities(spec.Capabilities)
	resolved.Spec, resolved.Digest = spec, templateDigest(revision)
	return resolved, nil
}

func snapshotMatches(env *unstructured.Unstructured, s ProfileSpec) bool {
	resources, _, _ := unstructured.NestedStringMap(env.Object, "spec", "resources")
	return textNested(env.Object, "spec", "image") == s.Image &&
		textNested(env.Object, "spec", "storageClass") == s.StorageClass &&
		textNested(env.Object, "spec", "storageSize") == s.StorageSize &&
		reflect.DeepEqual(resources, map[string]string{
			"cpuRequest":    s.CPURequest,
			"memoryRequest": s.MemoryRequest,
			"cpuLimit":      s.CPULimit,
			"memoryLimit":   s.MemoryLimit,
		})
}

func specRevoked(env *unstructured.Unstructured) bool {
	revoked, _, _ := unstructured.NestedBool(env.Object, "spec", revokedField)
	return revoked
}

// catalogRevokes reports the operator's revocation; a missing revision is not one.
func (p *Profiles) catalogRevokes(env *unstructured.Unstructured) bool {
	if p == nil {
		return false
	}
	id := textNested(env.Object, "spec", "templateID")
	return p.eligibility[id][textNested(env.Object, "spec", "templateRevision")].Revoked
}

// revoked is sticky: the catalog issues revocation and spec.revoked keeps it.
func (p *Profiles) revoked(env *unstructured.Unstructured) bool {
	return specRevoked(env) || p.catalogRevokes(env)
}

func (p *Profiles) unusable(env *unstructured.Unstructured) bool {
	_, err := environmentRecipe(env)
	return err != nil || p.revoked(env)
}

// usableRecipe refuses revoked environments and unverifiable recipes.
func (p *Profiles) usableRecipe(env *unstructured.Unstructured) (resolvedProfile, error) {
	if p.revoked(env) {
		return resolvedProfile{}, &kubernetes.Error{
			Code:    kubernetes.CodeNotReady,
			Message: templateRevokedMessage,
		}
	}
	profile, err := environmentRecipe(env)
	if errors.Is(err, errRecipeMissing) {
		return resolvedProfile{}, &kubernetes.Error{
			Code:      kubernetes.CodeNotReady,
			Message:   err.Error(),
			Retryable: true,
		}
	}
	if err != nil {
		return resolvedProfile{}, &kubernetes.Error{
			Code:    kubernetes.CodeNotReady,
			Message: err.Error(),
		}
	}
	return profile, nil
}

// workspaceRetention is catalog policy outside the recipe; a revision missing
// from the catalog retains.
func (p *Profiles) workspaceRetention(env *unstructured.Unstructured) WorkspaceRetention {
	id := textNested(env.Object, "spec", "templateID")
	revision := textNested(env.Object, "spec", "templateRevision")
	if _, ok := p.getRevision(id, revision); !ok || p.retention[id][revision] == "" {
		return WorkspaceRetain
	}
	return p.retention[id][revision]
}

func (p *Profiles) declaresWorkspaceDelete(env *unstructured.Unstructured) bool {
	return p.workspaceRetention(env) == WorkspaceDelete
}

// retainsWorkspace fails safe for revoked environments and unverifiable recipes.
func (p *Profiles) retainsWorkspace(env *unstructured.Unstructured) bool {
	return p.unusable(env) || !p.declaresWorkspaceDelete(env)
}

type templateHistory struct {
	Definitions map[string]map[string]ProfileSpec `yaml:"definitions"`
}

// LoadHistory reads the chart's retained lifetime.json so environments created
// without spec.recipe can be backfilled once. Every entry must match its key;
// validation is deferred to use, so a tightened release still starts.
func (p *Profiles) LoadHistory(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read execution template history: %w", err)
	}
	if len(b) > 1<<20 {
		return errors.New("execution template history exceeds 1 MiB")
	}
	var h templateHistory
	if err := yaml.Unmarshal(b, &h); err != nil {
		return fmt.Errorf("decode execution template history: %w", err)
	}
	history := make(map[string]map[string]ProfileSpec, len(h.Definitions))
	for id, revisions := range h.Definitions {
		history[id] = make(map[string]ProfileSpec, len(revisions))
		for revision, spec := range revisions {
			want, err := CanonicalTemplateRevision(spec)
			if err != nil || want != revision {
				return fmt.Errorf("execution template history %q has a non-canonical revision", id)
			}
			history[id][revision] = spec
		}
	}
	p.history = history
	return nil
}

func (p *Profiles) historyRecipe(env *unstructured.Unstructured) (ProfileSpec, bool) {
	if p == nil {
		return ProfileSpec{}, false
	}
	revision := textNested(env.Object, "spec", "templateRevision")
	spec, ok := p.history[textNested(env.Object, "spec", "templateID")][revision]
	return spec, ok && templateDigest(revision) == textNested(env.Object, "spec", "templateDigest")
}

// snapshotSpec backfills a missing recipe from history and records catalog
// revocation, reporting whether env needs a spec update.
func (p *Profiles) snapshotSpec(env *unstructured.Unstructured) (bool, error) {
	changed := false
	if _, found, _ := unstructured.NestedFieldNoCopy(env.Object, "spec", recipeField); !found {
		if spec, ok := p.historyRecipe(env); ok {
			recipe, err := recipeObject(spec)
			if err != nil {
				return false, err
			}
			err = unstructured.SetNestedMap(env.Object, recipe, "spec", recipeField)
			if err != nil {
				return false, err
			}
			if _, err := environmentRecipe(env); errors.Is(err, errRecipeMismatch) {
				unstructured.RemoveNestedField(env.Object, "spec", recipeField)
			} else {
				changed = true
			}
		}
	}
	if p.catalogRevokes(env) && !specRevoked(env) {
		if err := unstructured.SetNestedField(env.Object, true, "spec", revokedField); err != nil {
			return false, err
		}
		changed = true
	}
	return changed, nil
}
