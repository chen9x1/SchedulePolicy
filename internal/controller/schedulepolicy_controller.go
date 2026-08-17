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
	"fmt"
	"reflect"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	policyv1 "github.com/chen9x1/SchedulePolicy/api/v1"
)

// deploymentNameIndex is the field index on SchedulePolicy used to map a
// Deployment back to the policies that target it.
const deploymentNameIndex = "spec.deploymentRef.name"

// Ready condition reasons.
const (
	reasonScheduleActive  = "ScheduleActive"
	reasonInvalidTimezone = "InvalidTimezone"
	reasonCronParseFailed = "CronParseFailed"
	reasonTargetNotFound  = "TargetNotFound"
	reasonScaleUpFailed   = "ScaleUpFailed"
	reasonRollbackFailed  = "RollbackFailed"
)

// SchedulePolicyReconciler reconciles a SchedulePolicy object
type SchedulePolicyReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
}

// +kubebuilder:rbac:groups=policy.crd.chen9x1.com,resources=schedulepolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=policy.crd.chen9x1.com,resources=schedulepolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=policy.crd.chen9x1.com,resources=schedulepolicies/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=apps,resources=deployments/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=apps,resources=replicasets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile drives the SchedulePolicy state machine:
//   - at the scale-up cron occurrence it applies the desired replicas, resource
//     limits and rolling update strategy to the target Deployment and snapshots
//     its original state;
//   - at the scale-down cron occurrence it rolls the Deployment back to the
//     revision recorded in the snapshot;
//   - while a snapshot exists (scaled-up window) it keeps the Deployment
//     aligned with the scale-up desired state;
//   - it requeues itself at the next cron occurrence.
func (r *SchedulePolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	policy := &policyv1.SchedulePolicy{}
	if err := r.Get(ctx, req.NamespacedName, policy); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("SchedulePolicy not found, ignoring since object must be deleted")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	now := time.Now()

	loc, err := time.LoadLocation(policy.Spec.Timezone)
	if err != nil {
		logger.Error(err, "Failed to load timezone", "timezone", policy.Spec.Timezone)
		return r.failPolicy(ctx, policy, reasonInvalidTimezone,
			fmt.Sprintf("Invalid timezone %q: %v", policy.Spec.Timezone, err))
	}

	scaleUpSched, err := parseCron(policy.Spec.ScaleUp.Cron, loc)
	if err != nil {
		logger.Error(err, "Failed to parse scale-up cron expression", "cron", policy.Spec.ScaleUp.Cron)
		return r.failPolicy(ctx, policy, reasonCronParseFailed,
			fmt.Sprintf("Invalid scale-up cron expression %q", policy.Spec.ScaleUp.Cron))
	}
	scaleDownSched, err := parseCron(policy.Spec.ScaleDown.Cron, loc)
	if err != nil {
		logger.Error(err, "Failed to parse scale-down cron expression", "cron", policy.Spec.ScaleDown.Cron)
		return r.failPolicy(ctx, policy, reasonCronParseFailed,
			fmt.Sprintf("Invalid scale-down cron expression %q", policy.Spec.ScaleDown.Cron))
	}

	targetNS := policy.Spec.DeploymentRef.Namespace
	if targetNS == "" {
		targetNS = policy.Namespace
	}
	deploy := &appsv1.Deployment{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: targetNS, Name: policy.Spec.DeploymentRef.Name}, deploy); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("Target Deployment not found", "deployment", policy.Spec.DeploymentRef.Name, "namespace", targetNS)
			return r.failPolicy(ctx, policy, reasonTargetNotFound,
				fmt.Sprintf("Target Deployment %s/%s not found", targetNS, policy.Spec.DeploymentRef.Name))
		}
		return ctrl.Result{}, err
	}

	newStatus := policy.Status.DeepCopy()
	snapshot := newStatus.Snapshot

	// Scale-up trigger.
	if occ, ok := latestMissedOccurrence(scaleUpSched, metav1TimePtr(newStatus.LastScaleUpTime), now); ok {
		newSnap, err := r.applyScaleUp(ctx, deploy, policy.Spec.ScaleUp, snapshot)
		if err != nil {
			logger.Error(err, "Failed to scale up Deployment", "deployment", deploy.Name)
			return r.failPolicy(ctx, policy, reasonScaleUpFailed,
				fmt.Sprintf("Failed to scale up Deployment %s: %v", deploy.Name, err))
		}
		snapshot = newSnap
		newStatus.LastScaleUpTime = &metav1.Time{Time: occ.Round(0)}
		newStatus.Snapshot = snapshot
		logger.Info("Scaled up Deployment", "deployment", deploy.Name,
			"replicas", deploy.Spec.Replicas, "occurrence", occ)
		r.Recorder.Event(policy, corev1.EventTypeNormal, "ScaledUpDeployment",
			fmt.Sprintf("Scaled Deployment %s to %d replicas at %s", deploy.Name, int32Value(deploy.Spec.Replicas), occ.Format(time.RFC3339)))
	}

	// Scale-down trigger.
	if occ, ok := latestMissedOccurrence(scaleDownSched, metav1TimePtr(newStatus.LastScaleDownTime), now); ok {
		if snapshot != nil {
			degraded, err := r.rollbackToSnapshot(ctx, deploy, snapshot)
			if err != nil {
				logger.Error(err, "Failed to roll back Deployment", "deployment", deploy.Name)
				return r.failPolicy(ctx, policy, reasonRollbackFailed,
					fmt.Sprintf("Failed to roll back Deployment %s: %v", deploy.Name, err))
			}
			newStatus.Snapshot = nil
			snapshot = nil
			if degraded {
				logger.Info("Rolled back Deployment using degraded restore", "deployment", deploy.Name, "occurrence", occ)
			} else {
				logger.Info("Rolled back Deployment to previous revision", "deployment", deploy.Name, "occurrence", occ)
			}
			r.Recorder.Event(policy, corev1.EventTypeNormal, "RolledBackDeployment",
				fmt.Sprintf("Rolled back Deployment %s at %s", deploy.Name, occ.Format(time.RFC3339)))
		} else {
			logger.Info("Scale-down triggered without a snapshot, nothing to restore", "deployment", deploy.Name)
		}
		newStatus.LastScaleDownTime = &metav1.Time{Time: occ.Round(0)}
	}

	// Keep the Deployment aligned with the scale-up desired state while the
	// scaled-up window is active.
	if snapshot != nil {
		if _, err := r.applyScaleUp(ctx, deploy, policy.Spec.ScaleUp, snapshot); err != nil {
			logger.Error(err, "Failed to align Deployment with desired state", "deployment", deploy.Name)
			return r.failPolicy(ctx, policy, reasonScaleUpFailed,
				fmt.Sprintf("Failed to align Deployment %s: %v", deploy.Name, err))
		}
	}

	newStatus.NextScaleUpTime = &metav1.Time{Time: scaleUpSched.Next(now).Round(0)}
	newStatus.NextScaleDownTime = &metav1.Time{Time: scaleDownSched.Next(now).Round(0)}
	newStatus.ObservedGeneration = policy.Generation
	setReadyCondition(&newStatus.Conditions, policy.Generation, metav1.ConditionTrue, reasonScheduleActive, "Schedule is active")

	if !reflect.DeepEqual(policy.Status, *newStatus) {
		policy.Status = *newStatus
		if err := r.Status().Update(ctx, policy); err != nil {
			return ctrl.Result{}, err
		}
	}

	requeueAfter := time.Until(newStatus.NextScaleUpTime.Time)
	if d := time.Until(newStatus.NextScaleDownTime.Time); d < requeueAfter {
		requeueAfter = d
	}
	if requeueAfter < time.Second {
		requeueAfter = time.Second
	}
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

// failPolicy sets the Ready condition to False and updates the status.
func (r *SchedulePolicyReconciler) failPolicy(ctx context.Context, policy *policyv1.SchedulePolicy, reason, message string) (ctrl.Result, error) {
	changed := setReadyCondition(&policy.Status.Conditions, policy.Generation, metav1.ConditionFalse, reason, message)
	if changed {
		if err := r.Status().Update(ctx, policy); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: time.Hour}, nil
}

// setReadyCondition updates the Ready condition of the given condition list
// in-memory and reports whether the condition actually changed.
func setReadyCondition(conditions *[]metav1.Condition, generation int64, status metav1.ConditionStatus, reason, message string) bool {
	existing := meta.FindStatusCondition(*conditions, "Ready")
	if existing != nil && existing.Status == status && existing.Reason == reason && existing.Message == message {
		return false
	}
	meta.SetStatusCondition(conditions, metav1.Condition{
		Type:               "Ready",
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: generation,
	})
	return true
}

// metav1TimePtr converts a *metav1.Time to a *time.Time, or nil.
func metav1TimePtr(t *metav1.Time) *time.Time {
	if t == nil {
		return nil
	}
	out := t.Time
	return &out
}

// int32Value returns the value of a pointer or 0 when nil.
func int32Value(p *int32) int32 {
	if p == nil {
		return 0
	}
	return *p
}

// mapDeploymentToPolicies returns the requests of the policies targeting the
// given Deployment.
func (r *SchedulePolicyReconciler) mapDeploymentToPolicies(ctx context.Context, obj client.Object) []reconcile.Request {
	deploy, ok := obj.(*appsv1.Deployment)
	if !ok {
		return nil
	}
	policies := &policyv1.SchedulePolicyList{}
	if err := r.List(ctx, policies, client.InNamespace(deploy.Namespace),
		client.MatchingFields{deploymentNameIndex: deploy.Name}); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(policies.Items))
	for i := range policies.Items {
		p := &policies.Items[i]
		refNS := p.Spec.DeploymentRef.Namespace
		if refNS == "" {
			refNS = p.Namespace
		}
		if refNS == deploy.Namespace && p.Spec.DeploymentRef.Name == deploy.Name {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(p)})
		}
	}
	return requests
}

// SetupWithManager sets up the controller with the Manager.
func (r *SchedulePolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &policyv1.SchedulePolicy{}, deploymentNameIndex,
		func(raw client.Object) []string {
			policy, ok := raw.(*policyv1.SchedulePolicy)
			if !ok {
				return nil
			}
			return []string{policy.Spec.DeploymentRef.Name}
		}); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&policyv1.SchedulePolicy{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&appsv1.Deployment{},
			handler.EnqueueRequestsFromMapFunc(r.mapDeploymentToPolicies),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Named("schedulepolicy").
		Complete(r)
}
