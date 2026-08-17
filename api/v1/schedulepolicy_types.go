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

package v1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// SchedulePolicySpec defines the desired state of SchedulePolicy.
// It configures a scale-up and a scale-down schedule for a target Deployment.
// +kubebuilder:validation:XValidation:rule="has(self.scaleUp.replicas) || has(self.scaleUp.resourceLimits)",message="spec.scaleUp must specify replicas and/or resourceLimits"
type SchedulePolicySpec struct {
	// DeploymentRef points to the Deployment managed by this policy.
	// +required
	DeploymentRef DeploymentRef `json:"deploymentRef"`

	// ScaleUp defines the schedule and desired state applied at the scale-up time.
	// +required
	ScaleUp Schedule `json:"scaleUp"`

	// ScaleDown defines the schedule to roll the Deployment back to the
	// revision recorded at the last scale-up.
	// +required
	ScaleDown Schedule `json:"scaleDown"`

	// Timezone is the IANA timezone (e.g. "Asia/Shanghai") used to interpret
	// the cron expressions. Defaults to "UTC".
	// +kubebuilder:default="UTC"
	// +optional
	Timezone string `json:"timezone,omitempty"`
}

// DeploymentRef identifies the target Deployment.
type DeploymentRef struct {
	// Name of the target Deployment.
	// +kubebuilder:validation:MinLength=1
	// +required
	Name string `json:"name"`

	// Namespace of the target Deployment. Defaults to the namespace of the
	// SchedulePolicy itself.
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// Schedule describes one scheduled action. The cron expression supports the
// standard 5 fields (minute hour day-of-month month day-of-week) and an
// optional leading seconds field (6 fields) for finer granularity, e.g. tests.
type Schedule struct {
	// Cron is the cron expression at which the action triggers, e.g. "0 9 * * *".
	// +kubebuilder:validation:MinLength=1
	// +required
	Cron string `json:"cron"`

	// Replicas is the desired replica count applied at the trigger time.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// ResourceLimits are the resource limits applied to the containers of the
	// target Deployment at the trigger time. Containers without limits in the
	// original template are left untouched.
	// +optional
	ResourceLimits *ResourceLimits `json:"resourceLimits,omitempty"`
}

// ResourceLimits holds configurable CPU and memory limits.
type ResourceLimits struct {
	// CPU limit, e.g. "2" or "500m".
	// +optional
	CPU *resource.Quantity `json:"cpu,omitempty"`

	// Memory limit, e.g. "4Gi".
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty"`
}

// SchedulePolicyStatus defines the observed state of SchedulePolicy.
type SchedulePolicyStatus struct {
	// Conditions represent the current state of the SchedulePolicy resource.
	// Standard condition type:
	// - "Ready": the policy is valid and its last action succeeded
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// LastScaleUpTime is the occurrence time of the last applied scale-up.
	// +optional
	LastScaleUpTime *metav1.Time `json:"lastScaleUpTime,omitempty"`

	// LastScaleDownTime is the occurrence time of the last applied scale-down.
	// +optional
	LastScaleDownTime *metav1.Time `json:"lastScaleDownTime,omitempty"`

	// NextScaleUpTime is the next occurrence of the scale-up schedule.
	// +optional
	NextScaleUpTime *metav1.Time `json:"nextScaleUpTime,omitempty"`

	// NextScaleDownTime is the next occurrence of the scale-down schedule.
	// +optional
	NextScaleDownTime *metav1.Time `json:"nextScaleDownTime,omitempty"`

	// ObservedGeneration is the most recent generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Snapshot records the target Deployment state at the last scale-up and is
	// used as the rollback target at the scale-down time. It is cleared after a
	// successful rollback. A non-nil Snapshot means the Deployment is currently
	// in the scaled-up window.
	// +optional
	Snapshot *DeploymentSnapshot `json:"snapshot,omitempty"`
}

// DeploymentSnapshot captures the target Deployment state before a scale-up.
type DeploymentSnapshot struct {
	// Revision is the value of the "deployment.kubernetes.io/revision"
	// annotation of the Deployment at snapshot time. The scale-down rolls the
	// Deployment back to this revision.
	// +required
	Revision int64 `json:"revision"`

	// Replicas is the replica count before the scale-up.
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// StrategyType is the Deployment strategy type before the scale-up.
	// +optional
	StrategyType string `json:"strategyType,omitempty"`

	// MaxSurge is the maxSurge value before the scale-up.
	// +optional
	MaxSurge *intstr.IntOrString `json:"maxSurge,omitempty"`

	// MaxUnavailable is the maxUnavailable value before the scale-up.
	// +optional
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`

	// ContainerLimits records the limits of the containers that already had
	// limits before the scale-up, keyed by container name. Used by the
	// degraded rollback path and by the "no limits, no touch" rule.
	// +optional
	ContainerLimits []ContainerLimits `json:"containerLimits,omitempty"`
}

// ContainerLimits records the original limits of one container.
type ContainerLimits struct {
	// Name is the container name.
	// +required
	Name string `json:"name"`

	// CPU is the original CPU limit.
	// +optional
	CPU resource.Quantity `json:"cpu,omitempty"`

	// Memory is the original memory limit.
	// +optional
	Memory resource.Quantity `json:"memory,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="LastScaleUp",type=date,JSONPath=".status.lastScaleUpTime"
// +kubebuilder:printcolumn:name="LastScaleDown",type=date,JSONPath=".status.lastScaleDownTime"

// SchedulePolicy is the Schema for the schedulepolicies API
type SchedulePolicy struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of SchedulePolicy
	// +required
	Spec SchedulePolicySpec `json:"spec"`

	// status defines the observed state of SchedulePolicy
	// +optional
	Status SchedulePolicyStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// SchedulePolicyList contains a list of SchedulePolicy
type SchedulePolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []SchedulePolicy `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &SchedulePolicy{}, &SchedulePolicyList{})
		return nil
	})
}
