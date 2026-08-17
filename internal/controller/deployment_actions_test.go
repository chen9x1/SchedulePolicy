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
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	policyv1 "github.com/chen9x1/SchedulePolicy/api/v1"
)

func newFakeClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	if err := appsv1.AddToScheme(s); err != nil {
		t.Fatalf("failed to add apps scheme: %v", err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("failed to add core scheme: %v", err)
	}
	if err := policyv1.AddToScheme(s); err != nil {
		t.Fatalf("failed to add policy scheme: %v", err)
	}
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
}

func fakeDeployment(replicas int32, limits corev1.ResourceList, rev string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "web",
			Namespace:   "default",
			Annotations: map[string]string{revisionAnnotation: rev},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "web"}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:      "app",
						Image:     "nginx:1.25",
						Resources: corev1.ResourceRequirements{Limits: limits},
					}},
				},
			},
		},
	}
}

func oneOneStrategy(deploy *appsv1.Deployment) {
	one := intstr.FromInt32(1)
	deploy.Spec.Strategy.Type = appsv1.RollingUpdateDeploymentStrategyType
	deploy.Spec.Strategy.RollingUpdate = &appsv1.RollingUpdateDeployment{
		MaxSurge:       &one,
		MaxUnavailable: &one,
	}
}

func mustQuantity(t *testing.T, s string) resource.Quantity {
	t.Helper()
	q, err := resource.ParseQuantity(s)
	if err != nil {
		t.Fatalf("failed to parse quantity %q: %v", s, err)
	}
	return q
}

func TestApplyScaleUpSnapshotsAndPatches(t *testing.T) {
	c := newFakeClient(t, fakeDeployment(2, corev1.ResourceList{
		corev1.ResourceCPU:    mustQuantity(t, "500m"),
		corev1.ResourceMemory: mustQuantity(t, "512Mi"),
	}, "3"))
	r := &SchedulePolicyReconciler{Client: c}

	replicas := int32(5)
	limits := &policyv1.ResourceLimits{
		CPU:    quantityPtr(mustQuantity(t, "2")),
		Memory: quantityPtr(mustQuantity(t, "2Gi")),
	}
	schedule := policyv1.Schedule{Replicas: &replicas, ResourceLimits: limits}

	deploy := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "web", Namespace: "default"}, deploy); err != nil {
		t.Fatalf("failed to get deployment: %v", err)
	}

	snapshot, err := r.applyScaleUp(context.Background(), deploy, schedule, nil)
	if err != nil {
		t.Fatalf("applyScaleUp failed: %v", err)
	}
	if snapshot == nil {
		t.Fatal("expected a snapshot to be created")
	}
	if snapshot.Revision != 3 || snapshot.Replicas == nil || *snapshot.Replicas != 2 {
		t.Fatalf("unexpected snapshot: %+v", snapshot)
	}
	if len(snapshot.ContainerLimits) != 1 || snapshot.ContainerLimits[0].Name != "app" {
		t.Fatalf("unexpected snapshot container limits: %+v", snapshot.ContainerLimits)
	}

	got := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "web", Namespace: "default"}, got); err != nil {
		t.Fatalf("failed to re-fetch deployment: %v", err)
	}
	if got.Spec.Replicas == nil || *got.Spec.Replicas != 5 {
		t.Fatalf("replicas = %v, want 5", got.Spec.Replicas)
	}
	limitsGot := got.Spec.Template.Spec.Containers[0].Resources.Limits
	if limitsGot.Cpu().String() != "2" || limitsGot.Memory().String() != "2Gi" {
		t.Fatalf("limits = %v, want cpu=2 mem=2Gi", limitsGot)
	}
	if got.Spec.Strategy.Type != appsv1.RollingUpdateDeploymentStrategyType ||
		got.Spec.Strategy.RollingUpdate.MaxSurge.IntVal != 1 ||
		got.Spec.Strategy.RollingUpdate.MaxUnavailable.IntVal != 1 {
		t.Fatalf("strategy = %+v, want RollingUpdate 1/1", got.Spec.Strategy)
	}

	// A second application with the same snapshot must be a no-op.
	deploy2 := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "web", Namespace: "default"}, deploy2); err != nil {
		t.Fatalf("failed to get deployment: %v", err)
	}
	if _, err := r.applyScaleUp(context.Background(), deploy2, schedule, snapshot); err != nil {
		t.Fatalf("second applyScaleUp failed: %v", err)
	}
}

func TestApplyScaleUpSkipsContainersWithoutLimits(t *testing.T) {
	deploy := fakeDeployment(2, corev1.ResourceList{
		corev1.ResourceCPU:    mustQuantity(t, "500m"),
		corev1.ResourceMemory: mustQuantity(t, "512Mi"),
	}, "1")
	sidecar := corev1.Container{Name: "sidecar", Image: "sidecar:1"}
	deploy.Spec.Template.Spec.Containers = append(deploy.Spec.Template.Spec.Containers, sidecar)
	c := newFakeClient(t, deploy)
	r := &SchedulePolicyReconciler{Client: c}

	replicas := int32(4)
	schedule := policyv1.Schedule{Replicas: &replicas, ResourceLimits: &policyv1.ResourceLimits{
		CPU:    quantityPtr(mustQuantity(t, "2")),
		Memory: quantityPtr(mustQuantity(t, "2Gi")),
	}}

	got := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "web", Namespace: "default"}, got); err != nil {
		t.Fatalf("failed to get deployment: %v", err)
	}
	if _, err := r.applyScaleUp(context.Background(), got, schedule, nil); err != nil {
		t.Fatalf("applyScaleUp failed: %v", err)
	}

	fetched := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "web", Namespace: "default"}, fetched); err != nil {
		t.Fatalf("failed to re-fetch deployment: %v", err)
	}
	containers := fetched.Spec.Template.Spec.Containers
	if len(containers) != 2 {
		t.Fatalf("expected 2 containers, got %d", len(containers))
	}
	appLimits := containers[0].Resources.Limits
	if containers[0].Name != "app" || appLimits.Cpu().String() != "2" || appLimits.Memory().String() != "2Gi" {
		t.Fatalf("container with original limits must be updated: %+v", appLimits)
	}
	if containers[1].Name != "sidecar" || len(containers[1].Resources.Limits) != 0 {
		t.Fatalf("container without original limits must be left untouched: %+v", containers[1].Resources.Limits)
	}
}

func TestRollbackToSnapshotViaRevision(t *testing.T) {
	deploy := fakeDeployment(5, corev1.ResourceList{
		corev1.ResourceCPU:    mustQuantity(t, "2"),
		corev1.ResourceMemory: mustQuantity(t, "2Gi"),
	}, "4")
	oneOneStrategy(deploy)

	originalTemplate := deploy.Spec.Template.DeepCopy()
	originalTemplate.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
		corev1.ResourceCPU:    mustQuantity(t, "500m"),
		corev1.ResourceMemory: mustQuantity(t, "512Mi"),
	}
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "web-3",
			Namespace:   "default",
			Labels:      map[string]string{"app": "web"},
			Annotations: map[string]string{revisionAnnotation: "3"},
		},
		Spec: appsv1.ReplicaSetSpec{
			Selector: deploy.Spec.Selector,
			Template: *originalTemplate,
		},
	}

	c := newFakeClient(t, deploy, rs)
	r := &SchedulePolicyReconciler{Client: c}

	snapshot := &policyv1.DeploymentSnapshot{
		Revision:     3,
		Replicas:     ptrTo(int32(2)),
		StrategyType: "Recreate",
	}
	got := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "web", Namespace: "default"}, got); err != nil {
		t.Fatalf("failed to get deployment: %v", err)
	}
	degraded, err := r.rollbackToSnapshot(context.Background(), got, snapshot)
	if err != nil {
		t.Fatalf("rollbackToSnapshot failed: %v", err)
	}
	if degraded {
		t.Fatal("expected a full revision rollback, not the degraded path")
	}

	fetched := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "web", Namespace: "default"}, fetched); err != nil {
		t.Fatalf("failed to re-fetch deployment: %v", err)
	}
	if fetched.Spec.Replicas == nil || *fetched.Spec.Replicas != 2 {
		t.Fatalf("replicas = %v, want 2", fetched.Spec.Replicas)
	}
	limits := fetched.Spec.Template.Spec.Containers[0].Resources.Limits
	if limits.Cpu().String() != "500m" || limits.Memory().String() != "512Mi" {
		t.Fatalf("template limits = %v, want 500m/512Mi", limits)
	}
	if _, ok := fetched.Annotations[revisionAnnotation]; ok {
		t.Fatal("revision annotation must be removed after rollback")
	}
	if fetched.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
		t.Fatalf("strategy type = %q, want Recreate", fetched.Spec.Strategy.Type)
	}
}

func TestRollbackDegradedWhenRevisionPruned(t *testing.T) {
	deploy := fakeDeployment(5, corev1.ResourceList{
		corev1.ResourceCPU:    mustQuantity(t, "2"),
		corev1.ResourceMemory: mustQuantity(t, "2Gi"),
	}, "4")
	oneOneStrategy(deploy)
	deploy.Spec.Template.Spec.Containers = append(deploy.Spec.Template.Spec.Containers, corev1.Container{
		Name:      "sidecar",
		Image:     "sidecar:1",
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: mustQuantity(t, "1Gi")}},
	})

	// No ReplicaSet with the snapshot revision exists.
	c := newFakeClient(t, deploy)
	r := &SchedulePolicyReconciler{Client: c}

	snapshot := &policyv1.DeploymentSnapshot{
		Revision: 9,
		Replicas: ptrTo(int32(2)),
		ContainerLimits: []policyv1.ContainerLimits{{
			Name:   "app",
			CPU:    mustQuantity(t, "500m"),
			Memory: mustQuantity(t, "512Mi"),
		}},
	}
	got := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "web", Namespace: "default"}, got); err != nil {
		t.Fatalf("failed to get deployment: %v", err)
	}
	degraded, err := r.rollbackToSnapshot(context.Background(), got, snapshot)
	if err != nil {
		t.Fatalf("rollbackToSnapshot failed: %v", err)
	}
	if !degraded {
		t.Fatal("expected the degraded rollback path")
	}

	fetched := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "web", Namespace: "default"}, fetched); err != nil {
		t.Fatalf("failed to re-fetch deployment: %v", err)
	}
	if fetched.Spec.Replicas == nil || *fetched.Spec.Replicas != 2 {
		t.Fatalf("replicas = %v, want 2", fetched.Spec.Replicas)
	}
	containers := fetched.Spec.Template.Spec.Containers
	appLimits := containers[0].Resources.Limits
	if appLimits.Cpu().String() != "500m" || appLimits.Memory().String() != "512Mi" {
		t.Fatalf("app limits = %v, want 500m/512Mi", appLimits)
	}
	if len(containers[1].Resources.Limits) != 0 {
		t.Fatalf("sidecar limits must be removed, got %v", containers[1].Resources.Limits)
	}
}

func quantityPtr(q resource.Quantity) *resource.Quantity {
	return &q
}

func ptrTo[T any](v T) *T {
	return &v
}
