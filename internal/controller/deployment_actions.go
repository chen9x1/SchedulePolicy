/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	policyv1 "github.com/chen9x1/SchedulePolicy/api/v1"
)

// revisionAnnotation is the annotation set by the Deployment controller that
// records the revision of a Deployment or its ReplicaSets.
const revisionAnnotation = "deployment.kubernetes.io/revision"

// applyScaleUp applies the desired scale-up state (replicas, resource limits
// and rolling update strategy) to the Deployment. On the first application it
// also snapshots the Deployment state for the later rollback. Containers
// without limits in the original template are left untouched.
func (r *SchedulePolicyReconciler) applyScaleUp(ctx context.Context, deploy *appsv1.Deployment, schedule policyv1.Schedule, snapshot *policyv1.DeploymentSnapshot) (*policyv1.DeploymentSnapshot, error) {
	original := deploy.DeepCopy()

	if snapshot == nil {
		snapshot = buildSnapshot(deploy)
	}

	changed := false

	if schedule.Replicas != nil && (deploy.Spec.Replicas == nil || *deploy.Spec.Replicas != *schedule.Replicas) {
		deploy.Spec.Replicas = schedule.Replicas
		changed = true
	}

	if !isRollingUpdateOneOne(deploy) {
		one := intstr.FromInt32(1)
		deploy.Spec.Strategy.Type = appsv1.RollingUpdateDeploymentStrategyType
		deploy.Spec.Strategy.RollingUpdate = &appsv1.RollingUpdateDeployment{
			MaxSurge:       &one,
			MaxUnavailable: &one,
		}
		changed = true
	}

	if schedule.ResourceLimits != nil && applyLimits(deploy, schedule.ResourceLimits, snapshot) {
		changed = true
	}

	if !changed {
		return snapshot, nil
	}
	if err := r.Patch(ctx, deploy, client.MergeFrom(original)); err != nil {
		return nil, err
	}
	return snapshot, nil
}

// isRollingUpdateOneOne reports whether the Deployment already uses a rolling
// update strategy with maxSurge=1 and maxUnavailable=1.
func isRollingUpdateOneOne(deploy *appsv1.Deployment) bool {
	if deploy.Spec.Strategy.Type != appsv1.RollingUpdateDeploymentStrategyType || deploy.Spec.Strategy.RollingUpdate == nil {
		return false
	}
	ru := deploy.Spec.Strategy.RollingUpdate
	return ru.MaxSurge != nil && ru.MaxSurge.Type == intstr.Int && ru.MaxSurge.IntVal == 1 &&
		ru.MaxUnavailable != nil && ru.MaxUnavailable.Type == intstr.Int && ru.MaxUnavailable.IntVal == 1
}

// applyLimits applies the configured limits to the containers of the template
// that already had limits before the scale-up. Containers without original
// limits are skipped ("no limits, no touch"). Returns whether the template
// changed.
func applyLimits(deploy *appsv1.Deployment, limits *policyv1.ResourceLimits, snapshot *policyv1.DeploymentSnapshot) bool {
	hadLimits := make(map[string]bool, len(snapshot.ContainerLimits))
	for i := range snapshot.ContainerLimits {
		hadLimits[snapshot.ContainerLimits[i].Name] = true
	}
	changed := false
	for i := range deploy.Spec.Template.Spec.Containers {
		c := &deploy.Spec.Template.Spec.Containers[i]
		if !hadLimits[c.Name] {
			continue
		}
		if c.Resources.Limits == nil {
			c.Resources.Limits = corev1.ResourceList{}
		}
		if limits.CPU != nil {
			if q, ok := c.Resources.Limits[corev1.ResourceCPU]; !ok || q.Cmp(*limits.CPU) != 0 {
				c.Resources.Limits[corev1.ResourceCPU] = *limits.CPU
				changed = true
			}
		}
		if limits.Memory != nil {
			if q, ok := c.Resources.Limits[corev1.ResourceMemory]; !ok || q.Cmp(*limits.Memory) != 0 {
				c.Resources.Limits[corev1.ResourceMemory] = *limits.Memory
				changed = true
			}
		}
	}
	return changed
}

// buildSnapshot captures the state of the Deployment before the first
// scale-up: the revision, replicas, rolling update strategy and the limits of
// the containers that already had limits.
func buildSnapshot(deploy *appsv1.Deployment) *policyv1.DeploymentSnapshot {
	snapshot := &policyv1.DeploymentSnapshot{
		Replicas:     deploy.Spec.Replicas,
		StrategyType: string(deploy.Spec.Strategy.Type),
	}
	if revStr, ok := deploy.Annotations[revisionAnnotation]; ok {
		if rev, err := strconv.ParseInt(revStr, 10, 64); err == nil {
			snapshot.Revision = rev
		}
	}
	if ru := deploy.Spec.Strategy.RollingUpdate; ru != nil {
		if ru.MaxSurge != nil {
			surge := *ru.MaxSurge
			snapshot.MaxSurge = &surge
		}
		if ru.MaxUnavailable != nil {
			unavailable := *ru.MaxUnavailable
			snapshot.MaxUnavailable = &unavailable
		}
	}
	for i := range deploy.Spec.Template.Spec.Containers {
		c := &deploy.Spec.Template.Spec.Containers[i]
		cl := policyv1.ContainerLimits{Name: c.Name}
		has := false
		if q, ok := c.Resources.Limits[corev1.ResourceCPU]; ok {
			cl.CPU = q
			has = true
		}
		if q, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
			cl.Memory = q
			has = true
		}
		if has {
			snapshot.ContainerLimits = append(snapshot.ContainerLimits, cl)
		}
	}
	return snapshot
}

// rollbackToSnapshot rolls the Deployment back to the revision recorded in the
// snapshot (kubectl rollout undo semantics) and restores the replicas and the
// rolling update strategy. If the ReplicaSet of that revision has been pruned
// by revisionHistoryLimit, it falls back to restoring the original container
// limits from the snapshot instead of the full template. The returned bool
// reports whether the degraded fallback was used.
func (r *SchedulePolicyReconciler) rollbackToSnapshot(ctx context.Context, deploy *appsv1.Deployment, snapshot *policyv1.DeploymentSnapshot) (bool, error) {
	original := deploy.DeepCopy()

	rsList := &appsv1.ReplicaSetList{}
	if err := r.List(ctx, rsList, client.InNamespace(deploy.Namespace), client.MatchingLabels(deploy.Spec.Selector.MatchLabels)); err != nil {
		return false, err
	}
	var target *appsv1.ReplicaSet
	for i := range rsList.Items {
		rs := &rsList.Items[i]
		if revStr, ok := rs.Annotations[revisionAnnotation]; ok {
			if rev, err := strconv.ParseInt(revStr, 10, 64); err == nil && rev == snapshot.Revision {
				target = rs
				break
			}
		}
	}

	degraded := target == nil
	if target != nil {
		deploy.Spec.Template = *target.Spec.Template.DeepCopy()
		delete(deploy.Annotations, revisionAnnotation)
	} else {
		restoreLimits(deploy, snapshot)
	}
	if snapshot.Replicas != nil {
		deploy.Spec.Replicas = snapshot.Replicas
	}
	restoreStrategy(deploy, snapshot)

	if err := r.Patch(ctx, deploy, client.MergeFrom(original)); err != nil {
		return degraded, err
	}
	return degraded, nil
}

// restoreLimits restores the original per-container limits recorded in the
// snapshot. Containers that originally had no limits get the CPU and memory
// limits removed again.
func restoreLimits(deploy *appsv1.Deployment, snapshot *policyv1.DeploymentSnapshot) {
	original := make(map[string]*policyv1.ContainerLimits, len(snapshot.ContainerLimits))
	for i := range snapshot.ContainerLimits {
		original[snapshot.ContainerLimits[i].Name] = &snapshot.ContainerLimits[i]
	}
	for i := range deploy.Spec.Template.Spec.Containers {
		c := &deploy.Spec.Template.Spec.Containers[i]
		cl, ok := original[c.Name]
		if !ok {
			if c.Resources.Limits == nil {
				continue
			}
			delete(c.Resources.Limits, corev1.ResourceCPU)
			delete(c.Resources.Limits, corev1.ResourceMemory)
			if len(c.Resources.Limits) == 0 {
				c.Resources.Limits = nil
			}
			continue
		}
		if c.Resources.Limits == nil {
			c.Resources.Limits = corev1.ResourceList{}
		}
		if cl.CPU.IsZero() {
			delete(c.Resources.Limits, corev1.ResourceCPU)
		} else {
			c.Resources.Limits[corev1.ResourceCPU] = cl.CPU
		}
		if cl.Memory.IsZero() {
			delete(c.Resources.Limits, corev1.ResourceMemory)
		} else {
			c.Resources.Limits[corev1.ResourceMemory] = cl.Memory
		}
		if len(c.Resources.Limits) == 0 {
			c.Resources.Limits = nil
		}
	}
}

// restoreStrategy restores the Deployment strategy recorded in the snapshot.
func restoreStrategy(deploy *appsv1.Deployment, snapshot *policyv1.DeploymentSnapshot) {
	strategy := appsv1.DeploymentStrategy{Type: appsv1.DeploymentStrategyType(snapshot.StrategyType)}
	if snapshot.MaxSurge != nil || snapshot.MaxUnavailable != nil {
		ru := &appsv1.RollingUpdateDeployment{}
		if snapshot.MaxSurge != nil {
			surge := *snapshot.MaxSurge
			ru.MaxSurge = &surge
		}
		if snapshot.MaxUnavailable != nil {
			unavailable := *snapshot.MaxUnavailable
			ru.MaxUnavailable = &unavailable
		}
		strategy.RollingUpdate = ru
	}
	deploy.Spec.Strategy = strategy
}
