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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"

	policyv1 "github.com/chen9x1/SchedulePolicy/api/v1"
)

// everyFiveSeconds is a 6-field (with seconds) cron expression firing at
// second 1, 6, 11, ... of every minute; it drives integration tests within
// a few seconds.
const everyFiveSeconds = "1/5 * * * * *"

// farFutureCron only fires on Jan 1st and therefore never triggers during
// tests; it is used for the side of the policy that must stay inactive.
const farFutureCron = "0 0 1 1 *"

// createTestDeployment creates a Deployment with a single "app" container in
// the default namespace and the given replica count, limits and revision
// annotation.
func createTestDeployment(ctx context.Context, name string, replicas int32, limits corev1.ResourceList, rev string) *appsv1.Deployment {
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   "default",
			Annotations: map[string]string{revisionAnnotation: rev},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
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
	Expect(k8sClient.Create(ctx, deploy)).To(Succeed())
	return deploy
}

var _ = Describe("SchedulePolicy controller", func() {
	ctx := context.Background()

	Context("scale-up", func() {
		It("applies replicas, limits and the 1/1 rolling strategy at the scale-up occurrence", func() {
			By("creating a Deployment with 2 replicas and 500m/512Mi limits")
			deployName := "web-scaleup"
			createTestDeployment(ctx, deployName, 2, corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("500m"),
				corev1.ResourceMemory: resource.MustParse("512Mi"),
			}, "3")
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: deployName, Namespace: "default"}})).To(Succeed())
			})

			By("creating a SchedulePolicy whose scale-up cron fires within seconds")
			policy := &policyv1.SchedulePolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "policy-scaleup", Namespace: "default"},
				Spec: policyv1.SchedulePolicySpec{
					DeploymentRef: policyv1.DeploymentRef{Name: deployName},
					ScaleUp: policyv1.Schedule{
						Cron:     everyFiveSeconds,
						Replicas: ptrTo(int32(5)),
						ResourceLimits: &policyv1.ResourceLimits{
							CPU:    quantityPtr(resource.MustParse("2")),
							Memory: quantityPtr(resource.MustParse("2Gi")),
						},
					},
					ScaleDown: policyv1.Schedule{Cron: farFutureCron},
				},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, policy)).To(Succeed())
			})

			By("waiting for the Deployment to be scaled up")
			Eventually(func(g Gomega) {
				got := &appsv1.Deployment{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: deployName, Namespace: "default"}, got)).To(Succeed())
				g.Expect(got.Spec.Replicas).NotTo(BeNil())
				g.Expect(*got.Spec.Replicas).To(Equal(int32(5)))
				limits := got.Spec.Template.Spec.Containers[0].Resources.Limits
				g.Expect(limits.Cpu().Cmp(resource.MustParse("2"))).To(Equal(0))
				g.Expect(limits.Memory().Cmp(resource.MustParse("2Gi"))).To(Equal(0))
				g.Expect(got.Spec.Strategy.Type).To(Equal(appsv1.RollingUpdateDeploymentStrategyType))
				g.Expect(got.Spec.Strategy.RollingUpdate.MaxSurge.IntVal).To(Equal(int32(1)))
				g.Expect(got.Spec.Strategy.RollingUpdate.MaxUnavailable.IntVal).To(Equal(int32(1)))
			}, 30*time.Second, time.Second).Should(Succeed())

			By("checking the snapshot and the Ready condition")
			fetched := &policyv1.SchedulePolicy{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "policy-scaleup", Namespace: "default"}, fetched)).To(Succeed())
			Expect(fetched.Status.Snapshot).NotTo(BeNil())
			Expect(fetched.Status.Snapshot.Revision).To(Equal(int64(3)))
			Expect(fetched.Status.Snapshot.Replicas).NotTo(BeNil())
			Expect(*fetched.Status.Snapshot.Replicas).To(Equal(int32(2)))
			Expect(fetched.Status.LastScaleUpTime).NotTo(BeNil())
			Expect(fetched.Status.LastScaleDownTime).To(BeNil())
			cond := meta.FindStatusCondition(fetched.Status.Conditions, "Ready")
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		})
	})

	Context("scale-down rollback", func() {
		It("rolls the Deployment back to the snapshot revision at the scale-down occurrence", func() {
			By("creating a scaled-up Deployment with 2/2Gi limits and a 1/1 strategy")
			deployName := "web-rollback"
			deploy := createTestDeployment(ctx, deployName, 5, corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: resource.MustParse("2Gi"),
			}, "4")
			one := intstr.FromInt32(1)
			deploy.Spec.Strategy = appsv1.DeploymentStrategy{
				Type: appsv1.RollingUpdateDeploymentStrategyType,
				RollingUpdate: &appsv1.RollingUpdateDeployment{
					MaxSurge:       &one,
					MaxUnavailable: &one,
				},
			}
			Expect(k8sClient.Update(ctx, deploy)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: deployName, Namespace: "default"}})).To(Succeed())
			})

			By("creating the previous ReplicaSet (revision 3) as the rollback target")
			oldTemplate := deploy.Spec.Template.DeepCopy()
			oldTemplate.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("500m"),
				corev1.ResourceMemory: resource.MustParse("512Mi"),
			}
			rs := &appsv1.ReplicaSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:        deployName + "-old",
					Namespace:   "default",
					Labels:      map[string]string{"app": deployName},
					Annotations: map[string]string{revisionAnnotation: "3"},
				},
				Spec: appsv1.ReplicaSetSpec{
					Selector: deploy.Spec.Selector,
					Template: *oldTemplate,
				},
			}
			Expect(k8sClient.Create(ctx, rs)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, rs)).To(Succeed())
			})

			By("creating a SchedulePolicy whose scale-down cron fires within seconds")
			policy := &policyv1.SchedulePolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "policy-rollback", Namespace: "default"},
				Spec: policyv1.SchedulePolicySpec{
					DeploymentRef: policyv1.DeploymentRef{Name: deployName},
					// scaleUp must carry replicas/resourceLimits to satisfy the
					// CEL validation; the far-future cron never triggers it.
					ScaleUp:   policyv1.Schedule{Cron: farFutureCron, Replicas: ptrTo(int32(5))},
					ScaleDown: policyv1.Schedule{Cron: everyFiveSeconds},
				},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, policy)).To(Succeed())
			})

			By("waiting for the first reconcile before seeding the status")
			Eventually(func(g Gomega) {
				fetched := &policyv1.SchedulePolicy{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "policy-rollback", Namespace: "default"}, fetched)).To(Succeed())
				g.Expect(fetched.Status.LastScaleDownTime).NotTo(BeNil())
			}, 30*time.Second, time.Second).Should(Succeed())

			By("seeding the status snapshot as if a previous scale-up had happened")
			Eventually(func(g Gomega) {
				seeded := &policyv1.SchedulePolicy{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "policy-rollback", Namespace: "default"}, seeded)).To(Succeed())
				seeded.Status.Snapshot = &policyv1.DeploymentSnapshot{
					Revision:     3,
					Replicas:     ptrTo(int32(2)),
					StrategyType: string(appsv1.RecreateDeploymentStrategyType),
					ContainerLimits: []policyv1.ContainerLimits{{
						Name:   "app",
						CPU:    resource.MustParse("500m"),
						Memory: resource.MustParse("512Mi"),
					}},
				}
				g.Expect(k8sClient.Status().Update(ctx, seeded)).To(Succeed())
			}, 10*time.Second, time.Second).Should(Succeed())

			By("waiting for the rollback to the previous revision")
			Eventually(func(g Gomega) {
				got := &appsv1.Deployment{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: deployName, Namespace: "default"}, got)).To(Succeed())
				g.Expect(got.Spec.Replicas).NotTo(BeNil())
				g.Expect(*got.Spec.Replicas).To(Equal(int32(2)))
				limits := got.Spec.Template.Spec.Containers[0].Resources.Limits
				g.Expect(limits.Cpu().Cmp(resource.MustParse("500m"))).To(Equal(0))
				g.Expect(limits.Memory().Cmp(resource.MustParse("512Mi"))).To(Equal(0))
				g.Expect(got.Spec.Strategy.Type).To(Equal(appsv1.RecreateDeploymentStrategyType))
				_, hasRev := got.Annotations[revisionAnnotation]
				g.Expect(hasRev).To(BeFalse())
			}, 30*time.Second, time.Second).Should(Succeed())

			By("checking the snapshot is cleared")
			fetched := &policyv1.SchedulePolicy{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "policy-rollback", Namespace: "default"}, fetched)).To(Succeed())
			Expect(fetched.Status.Snapshot).To(BeNil())
			Expect(fetched.Status.LastScaleDownTime).NotTo(BeNil())
		})
	})

	Context("no pre-existing limits", func() {
		It("never sets limits on containers that had none before the scale-up", func() {
			By("creating a Deployment without resource limits")
			deployName := "web-nolimits"
			createTestDeployment(ctx, deployName, 2, nil, "1")
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: deployName, Namespace: "default"}})).To(Succeed())
			})

			By("creating a SchedulePolicy that requests limits at scale-up")
			policy := &policyv1.SchedulePolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "policy-nolimits", Namespace: "default"},
				Spec: policyv1.SchedulePolicySpec{
					DeploymentRef: policyv1.DeploymentRef{Name: deployName},
					ScaleUp: policyv1.Schedule{
						Cron:     everyFiveSeconds,
						Replicas: ptrTo(int32(4)),
						ResourceLimits: &policyv1.ResourceLimits{
							CPU:    quantityPtr(resource.MustParse("2")),
							Memory: quantityPtr(resource.MustParse("2Gi")),
						},
					},
					ScaleDown: policyv1.Schedule{Cron: farFutureCron},
				},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, policy)).To(Succeed())
			})

			By("waiting for the scale-up while limits stay empty")
			Eventually(func(g Gomega) {
				got := &appsv1.Deployment{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: deployName, Namespace: "default"}, got)).To(Succeed())
				g.Expect(got.Spec.Replicas).NotTo(BeNil())
				g.Expect(*got.Spec.Replicas).To(Equal(int32(4)))
				g.Expect(len(got.Spec.Template.Spec.Containers[0].Resources.Limits)).To(Equal(0))
			}, 30*time.Second, time.Second).Should(Succeed())

			By("checking the snapshot records no container limits")
			fetched := &policyv1.SchedulePolicy{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "policy-nolimits", Namespace: "default"}, fetched)).To(Succeed())
			Expect(fetched.Status.Snapshot).NotTo(BeNil())
			Expect(len(fetched.Status.Snapshot.ContainerLimits)).To(Equal(0))
		})
	})

	Context("failure conditions", func() {
		It("reports Ready=False/TargetNotFound when the target Deployment is missing", func() {
			policy := &policyv1.SchedulePolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "policy-missing", Namespace: "default"},
				Spec: policyv1.SchedulePolicySpec{
					DeploymentRef: policyv1.DeploymentRef{Name: "does-not-exist"},
					ScaleUp:       policyv1.Schedule{Cron: everyFiveSeconds, Replicas: ptrTo(int32(3))},
					ScaleDown:     policyv1.Schedule{Cron: farFutureCron},
				},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, policy)).To(Succeed())
			})

			Eventually(func(g Gomega) {
				fetched := &policyv1.SchedulePolicy{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "policy-missing", Namespace: "default"}, fetched)).To(Succeed())
				cond := meta.FindStatusCondition(fetched.Status.Conditions, "Ready")
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal(reasonTargetNotFound))
			}, 30*time.Second, time.Second).Should(Succeed())
		})

		It("reports Ready=False/CronParseFailed for an invalid cron expression", func() {
			policy := &policyv1.SchedulePolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "policy-badcron", Namespace: "default"},
				Spec: policyv1.SchedulePolicySpec{
					DeploymentRef: policyv1.DeploymentRef{Name: "web-badcron"},
					ScaleUp:       policyv1.Schedule{Cron: "not a cron", Replicas: ptrTo(int32(3))},
					ScaleDown:     policyv1.Schedule{Cron: farFutureCron},
				},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(ctx, policy)).To(Succeed())
			})

			Eventually(func(g Gomega) {
				fetched := &policyv1.SchedulePolicy{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "policy-badcron", Namespace: "default"}, fetched)).To(Succeed())
				cond := meta.FindStatusCondition(fetched.Status.Conditions, "Ready")
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal(reasonCronParseFailed))
			}, 30*time.Second, time.Second).Should(Succeed())
		})
	})
})
