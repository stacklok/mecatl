package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	clientset "k8s.io/client-go/kubernetes"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
)

const (
	slotTemplateLabel  = "execution.mecatl.dev/slot-template"
	slotPendingGrace   = 5 * time.Minute
	slotSweepInterval  = time.Minute
	legacySlotsKey     = "slots.json"
	executionAPIGroup  = "execution.mecatl.dev/v1alpha1"
	executionEnvKind   = "ExecutionEnvironment"
	slotCreateAttempts = 2
)

// capacitySlots reserves per-template capacity with one Lease per slot, named
// mecatl-exec-<template>-slot-<n> and owned by the ExecutionEnvironment it holds.
type capacitySlots struct {
	kube         clientset.Interface
	environments dynamic.ResourceInterface
	namespace    string
}

func slotName(profile string, index int) string {
	return "mecatl-exec-" + profile + "-slot-" + strconv.Itoa(index)
}

func slotIndex(profile string, lease *coordinationv1.Lease) (int, bool) {
	raw, ok := strings.CutPrefix(lease.Name, "mecatl-exec-"+profile+"-slot-")
	if !ok {
		return 0, false
	}
	index, err := strconv.Atoi(raw)
	return index, err == nil && index >= 0 && strconv.Itoa(index) == raw
}

func slotHolder(lease *coordinationv1.Lease) string {
	if lease.Spec.HolderIdentity == nil {
		return ""
	}
	return *lease.Spec.HolderIdentity
}

func slotOwned(lease *coordinationv1.Lease) bool {
	return slices.ContainsFunc(lease.OwnerReferences, func(ref metav1.OwnerReference) bool {
		return ref.Kind == executionEnvKind && ref.APIVersion == executionAPIGroup
	})
}

// list returns the template's slot Leases keyed by index. Foreign Leases
// carrying the label still block their index through create conflicts.
func (c capacitySlots) list(
	ctx context.Context,
	profile string,
) (map[int]*coordinationv1.Lease, error) {
	all, err := c.kube.CoordinationV1().Leases(c.namespace).List(
		ctx,
		metav1.ListOptions{LabelSelector: slotTemplateLabel + "=" + profile},
	)
	if err != nil {
		return nil, fmt.Errorf("list capacity slots: %w", err)
	}
	out := make(map[int]*coordinationv1.Lease, len(all.Items))
	for i := range all.Items {
		if index, ok := slotIndex(profile, &all.Items[i]); ok {
			out[index] = &all.Items[i]
		}
	}
	return out, nil
}

func (c capacitySlots) occupied(
	ctx context.Context,
	profile string,
	slots map[int]*coordinationv1.Lease,
) (map[string]bool, error) {
	all, err := c.environments.List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list profile allocations: %w", err)
	}
	holders := make(map[string]bool, len(slots)+len(all.Items))
	for _, lease := range slots {
		if holder := slotHolder(lease); holder != "" {
			holders[holder] = true
		}
	}
	for i := range all.Items {
		item := &all.Items[i]
		if textNested(item.Object, "spec", "templateID") == profile && !deallocating(item) {
			holders[item.GetName()] = true
		}
	}
	return holders, nil
}

func deallocating(env *unstructured.Unstructured) bool {
	op := func(field string) string {
		return textNested(env.Object, "status", "lifecycleOperation", field)
	}
	return conditionTrue(env, "Retired") && conditionTrue(env, "ExecutorTerminated") &&
		op("type") == "DeleteRetiredEnvironment" && op("phase") == "ReleasingSlot"
}

func lowestHeld(slots map[int]*coordinationv1.Lease, holder string) (int, bool) {
	for _, index := range slices.Sorted(maps.Keys(slots)) {
		if slotHolder(slots[index]) == holder {
			return index, true
		}
	}
	return 0, false
}

// reserve holds one slot below limit for holder, then recounts occupancy so a
// shrunken maxEnvironments is enforced even while higher slots remain held.
func (c capacitySlots) reserve(ctx context.Context, profile, holder string, limit int) error {
	slots, err := c.list(ctx, profile)
	if err != nil {
		return err
	}
	if _, ok := lowestHeld(slots, holder); ok {
		return nil
	}
	holders, err := c.occupied(ctx, profile, slots)
	if err != nil {
		return err
	}
	holders[holder] = true
	if len(holders) > limit {
		return errCapacityExhausted()
	}
	index, err := c.create(ctx, profile, holder, slots, limit)
	if err != nil {
		return err
	}
	slots, err = c.list(ctx, profile)
	if err != nil {
		return err
	}
	if lowest, ok := lowestHeld(slots, holder); ok && lowest < index {
		return c.delete(ctx, slots[index])
	}
	holders, err = c.occupied(ctx, profile, slots)
	if err != nil {
		return err
	}
	if len(holders) <= limit {
		return nil
	}
	if err := c.delete(ctx, slots[index]); err != nil {
		return err
	}
	return errCapacityExhausted()
}

func errCapacityExhausted() error {
	return &kubernetes.Error{
		Code:    kubernetes.CodeResourceExhausted,
		Message: "profile environment limit reached",
	}
}

func (c capacitySlots) create(
	ctx context.Context,
	profile string,
	holder string,
	slots map[int]*coordinationv1.Lease,
	limit int,
) (int, error) {
	leases := c.kube.CoordinationV1().Leases(c.namespace)
	for index := range limit {
		if slots[index] != nil {
			continue
		}
		lease := &coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{
				Name:   slotName(profile, index),
				Labels: map[string]string{slotTemplateLabel: profile},
			},
			Spec: coordinationv1.LeaseSpec{HolderIdentity: &holder},
		}
		_, err := leases.Create(ctx, lease, metav1.CreateOptions{})
		if err == nil {
			return index, nil
		}
		if !apierrors.IsAlreadyExists(err) {
			return 0, fmt.Errorf("reserve capacity slot: %w", err)
		}
	}
	return 0, errCapacityExhausted()
}

func (c capacitySlots) delete(ctx context.Context, lease *coordinationv1.Lease) error {
	if lease == nil {
		return nil
	}
	err := c.kube.CoordinationV1().Leases(c.namespace).Delete(ctx, lease.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &lease.UID},
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("release capacity slot: %w", err)
	}
	return nil
}

func (c capacitySlots) release(ctx context.Context, profile, holder string) error {
	slots, err := c.list(ctx, profile)
	if err != nil {
		return err
	}
	var errs []error
	for _, lease := range slots {
		if slotHolder(lease) == holder {
			errs = append(errs, c.delete(ctx, lease))
		}
	}
	return errors.Join(errs...)
}

// adopt hands a pending slot to the environment's garbage collection.
func (c capacitySlots) adopt(ctx context.Context, env *unstructured.Unstructured) error {
	profile := textNested(env.Object, "spec", "templateID")
	slots, err := c.list(ctx, profile)
	if err != nil {
		return err
	}
	var errs []error
	for _, lease := range slots {
		if slotHolder(lease) == env.GetName() && !slotOwned(lease) {
			errs = append(errs, c.setOwner(ctx, lease, env))
		}
	}
	return errors.Join(errs...)
}

func (c capacitySlots) setOwner(
	ctx context.Context,
	lease *coordinationv1.Lease,
	env *unstructured.Unstructured,
) error {
	lease = lease.DeepCopy()
	lease.OwnerReferences = append(lease.OwnerReferences, metav1.OwnerReference{
		APIVersion: executionAPIGroup,
		Kind:       executionEnvKind,
		Name:       env.GetName(),
		UID:        env.GetUID(),
	})
	_, err := c.kube.CoordinationV1().Leases(c.namespace).Update(ctx, lease, metav1.UpdateOptions{})
	if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return fmt.Errorf("adopt capacity slot: %w", err)
	}
	return nil
}

// sweep adopts pending slots whose environment exists and deletes those whose
// environment never appeared within the grace period, including slots of
// template IDs no longer in the catalog.
func (c capacitySlots) sweep(ctx context.Context, now time.Time) error {
	all, err := c.kube.CoordinationV1().Leases(c.namespace).List(
		ctx,
		metav1.ListOptions{LabelSelector: slotTemplateLabel},
	)
	if err != nil {
		return fmt.Errorf("list capacity slots: %w", err)
	}
	var errs []error
	for i := range all.Items {
		lease := &all.Items[i]
		profile := lease.Labels[slotTemplateLabel]
		if _, ok := slotIndex(profile, lease); !ok || slotOwned(lease) {
			continue
		}
		errs = append(errs, c.sweepPending(ctx, profile, lease, now))
	}
	return errors.Join(errs...)
}

func (c capacitySlots) sweepPending(
	ctx context.Context,
	profile string,
	lease *coordinationv1.Lease,
	now time.Time,
) error {
	holder := slotHolder(lease)
	if holder != "" {
		env, err := c.environments.Get(ctx, holder, metav1.GetOptions{})
		if err == nil && textNested(env.Object, "spec", "templateID") == profile {
			return c.setOwner(ctx, lease, env)
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("sweep capacity slot: %w", err)
		}
	}
	if now.Sub(lease.CreationTimestamp.Time) < slotPendingGrace {
		return nil
	}
	return c.delete(ctx, lease)
}

func legacyLedgerName(profile string) string {
	sum := sha256.Sum256([]byte(profile))
	return "mecatl-exec-alloc-" + hex.EncodeToString(sum[:16])
}

func decodeLegacySlots(name, raw string) ([]string, error) {
	var slots []string
	invalid := fmt.Errorf("legacy capacity ledger %s is invalid; recover it before retrying", name)
	if err := kubernetes.DecodeStrict([]byte(raw), &slots); err != nil || slots == nil {
		return nil, invalid
	}
	seen := make(map[string]bool, len(slots))
	for _, slot := range slots {
		if len(validation.IsDNS1123Subdomain(slot)) != 0 || seen[slot] {
			return nil, invalid
		}
		seen[slot] = true
	}
	return slots, nil
}

// migrate moves each legacy slots.json reservation onto a slot Lease and then
// deletes the ledger. Unowned migrated slots fall to the pending sweep.
func (c capacitySlots) migrate(ctx context.Context, profile string) error {
	name := legacyLedgerName(profile)
	cms := c.kube.CoreV1().ConfigMaps(c.namespace)
	cm, err := cms.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read legacy capacity ledger %s: %w", name, err)
	}
	raw, ok := cm.Data[legacySlotsKey]
	if !ok || len(cm.Data) != 1 || len(cm.BinaryData) != 0 {
		return fmt.Errorf("legacy capacity ledger %s must hold only %s", name, legacySlotsKey)
	}
	holders, err := decodeLegacySlots(name, raw)
	if err != nil {
		return err
	}
	for _, holder := range holders {
		if err := c.migrateHolder(ctx, profile, holder); err != nil {
			return err
		}
	}
	uid, version := cm.UID, cm.ResourceVersion
	err = cms.Delete(ctx, name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &version},
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete migrated capacity ledger %s: %w", name, err)
	}
	return nil
}

func (c capacitySlots) migrateHolder(ctx context.Context, profile, holder string) error {
	for range slotCreateAttempts {
		slots, err := c.list(ctx, profile)
		if err != nil {
			return err
		}
		if _, ok := lowestHeld(slots, holder); ok {
			return nil
		}
		index, err := c.create(ctx, profile, holder, slots, len(slots)+1)
		var exhausted *kubernetes.Error
		if errors.As(err, &exhausted) && exhausted.Code == kubernetes.CodeResourceExhausted {
			continue
		}
		if err != nil {
			return err
		}
		slots, err = c.list(ctx, profile)
		if err != nil {
			return err
		}
		if lowest, ok := lowestHeld(slots, holder); ok && lowest < index {
			return c.delete(ctx, slots[index])
		}
		return nil
	}
	return fmt.Errorf("migrate capacity slot for %s: slots changed concurrently", holder)
}
