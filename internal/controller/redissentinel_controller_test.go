/*
Copyright 2025.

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

	cachev1 "github.com/IguoChan/redis-operator/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/pointer"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func sentinelInstance() *cachev1.RedisSentinel {
	rs := &cachev1.RedisSentinel{ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "default"}}
	rs.Default()
	return rs
}

func sentinelClient(t *testing.T, rs *cachev1.RedisSentinel, extra ...client.Object) client.Client {
	t.Helper()
	g := NewWithT(t)
	s := runtime.NewScheme()
	g.Expect(cachev1.AddToScheme(s)).To(Succeed())
	g.Expect(appsv1.AddToScheme(s)).To(Succeed())
	g.Expect(corev1.AddToScheme(s)).To(Succeed())
	rs.UID = "sentinel-uid"
	return fake.NewClientBuilder().WithScheme(s).WithObjects(rs).WithObjects(extra...).Build()
}

func TestSentinelInfrastructure(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	rs := sentinelInstance()
	rs.Spec.Storage.StorageClassName = pointer.String("fast")
	rs.Spec.Storage.Size = resource.MustParse("2Gi")
	rs.Spec.SentinelReplicas = 5
	r := RedisSentinelReconciler{Client: sentinelClient(t, rs)}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rs)}
	reconcile := func() {
		t.Helper()
		result, err := r.Reconcile(ctx, req)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(BeZero())
		g.Expect(r.Get(ctx, req.NamespacedName, rs)).To(Succeed())
	}
	reconcile()
	g.Expect(rs.Status.Phase).To(Equal(cachev1.RedisPhase(cachev1.RedisPhasePending)))
	services := &corev1.ServiceList{}
	g.Expect(r.List(ctx, services)).To(Succeed())
	g.Expect(services.Items).To(HaveLen(3))
	for _, svc := range services.Items {
		g.Expect(metav1.IsControlledBy(&svc, rs)).To(BeTrue())
		g.Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeClusterIP))
		g.Expect(svc.Spec.Selector).NotTo(HaveKey("redis-role"))
		g.Expect(svc.Spec.Ports[0].NodePort).To(BeZero())
		if svc.Name == "cache-sentinel" {
			g.Expect(svc.Spec.Selector).To(HaveKeyWithValue("component", "sentinel"))
			g.Expect(svc.Spec.Ports[0].Port).To(Equal(int32(SentinelPort)))
			g.Expect(svc.Spec.PublishNotReadyAddresses).To(BeFalse())
		} else {
			g.Expect(svc.Name).To(BeElementOf("cache-redis-headless", "cache-sentinel-headless"))
			g.Expect(svc.Spec.ClusterIP).To(Equal(corev1.ClusterIPNone))
			g.Expect(svc.Spec.PublishNotReadyAddresses).To(BeTrue())
		}
	}
	volumes := &corev1.PersistentVolumeList{}
	endpoints := &corev1.EndpointsList{}
	g.Expect(r.List(ctx, volumes)).To(Succeed())
	g.Expect(r.List(ctx, endpoints)).To(Succeed())
	g.Expect(volumes.Items).To(BeEmpty())
	g.Expect(endpoints.Items).To(BeEmpty())

	for _, name := range []string{"redis", "sentinel"} {
		sts := &appsv1.StatefulSet{}
		g.Expect(r.Get(ctx, client.ObjectKey{Name: "cache-" + name, Namespace: rs.Namespace}, sts)).To(Succeed())
		g.Expect(metav1.IsControlledBy(sts, rs)).To(BeTrue())
		g.Expect(sts.Spec.PodManagementPolicy).To(Equal(appsv1.ParallelPodManagement))
		g.Expect(sts.Spec.ServiceName).To(Equal(sts.Name + "-headless"))
		g.Expect(sts.Spec.VolumeClaimTemplates).To(HaveLen(1))
		claim := sts.Spec.VolumeClaimTemplates[0]
		g.Expect(claim.Spec.StorageClassName).To(HaveValue(Equal("fast")))
		expected, size := int32(3), "2Gi"
		if name == "sentinel" {
			expected, size = 5, "100Mi"
		}
		g.Expect(*sts.Spec.Replicas).To(Equal(expected))
		g.Expect(claim.Spec.Resources.Requests.Storage().Cmp(resource.MustParse(size))).To(BeZero())
		container := sts.Spec.Template.Spec.Containers[0]
		g.Expect(container.ReadinessProbe).NotTo(BeNil())
		g.Expect(container.VolumeMounts).To(ContainElement(corev1.VolumeMount{Name: claim.Name, MountPath: "/data"}))
		cm := &corev1.ConfigMap{}
		g.Expect(r.Get(ctx, client.ObjectKey{Name: sts.Spec.Template.Spec.Volumes[0].ConfigMap.Name, Namespace: rs.Namespace}, cm)).To(Succeed())
		g.Expect(cm.Data["init.sh"]).NotTo(BeEmpty())
		g.Expect(metav1.IsControlledBy(cm, rs)).To(BeTrue())
		g.Expect(rs.Status.SentinelEndpoint).To(BeEmpty())
		sts.Status = appsv1.StatefulSetStatus{
			ObservedGeneration: sts.Generation, Replicas: expected, ReadyReplicas: expected, UpdatedReplicas: expected,
			CurrentRevision: "v1", UpdateRevision: "v1",
		}
		g.Expect(r.Status().Update(ctx, sts)).To(Succeed())
		reconcile()
	}
	g.Expect(rs.Status).To(Equal(cachev1.RedisSentinelStatus{
		Phase: cachev1.RedisPhaseReady, SentinelEndpoint: "cache-sentinel.default.svc:26379",
	}))
	rs.Spec.RedisReplicas++
	g.Expect(r.Update(ctx, rs)).To(Succeed())
	reconcile()
	g.Expect(rs.Status.Phase).To(Equal(cachev1.RedisPhase(cachev1.RedisPhasePending)))
	g.Expect(rs.Status.SentinelEndpoint).To(BeEmpty())
}

func TestSentinelRefusesLegacySpecOrForeignService(t *testing.T) {
	for _, legacy := range []bool{true, false} {
		g := NewWithT(t)
		ctx := context.Background()
		rs := sentinelInstance()
		if legacy {
			rs.Spec.MasterNodePort = 30999
		}
		foreign := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "cache-redis-headless", Namespace: rs.Namespace}}
		r := RedisSentinelReconciler{Client: sentinelClient(t, rs, foreign)}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rs)}
		_, err := r.Reconcile(ctx, req)
		g.Expect(err).To(HaveOccurred())
		g.Expect(r.Get(ctx, req.NamespacedName, rs)).To(Succeed())
		g.Expect(rs.Status.Phase).To(Equal(cachev1.RedisPhase(cachev1.RedisPhaseError)))
		if legacy {
			g.Expect(rs.Status.Message).To(ContainSubstring("masterNodePort"))
		} else {
			g.Expect(rs.Status.Message).To(ContainSubstring("not controlled"))
		}
		g.Expect(r.Get(ctx, client.ObjectKeyFromObject(foreign), foreign)).To(Succeed())
		g.Expect(foreign.OwnerReferences).To(BeEmpty())
		g.Expect(foreign.Spec.Selector).To(BeEmpty())
		g.Expect(r.Delete(ctx, rs)).To(Succeed())
		result, err := r.Reconcile(ctx, req)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(BeZero())
	}
}

func TestSentinelKeepsIncompatibleVolumesIntact(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	rs := sentinelInstance()
	r := RedisSentinelReconciler{Client: sentinelClient(t, rs)}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rs)}
	_, err := r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred())

	// Simulate storage from an older installation, with no migration in place.
	key := client.ObjectKey{Namespace: rs.Namespace, Name: "cache-redis"}
	sts := &appsv1.StatefulSet{}
	g.Expect(r.Get(ctx, key, sts)).To(Succeed())
	sts.Spec.VolumeClaimTemplates[0].Spec.StorageClassName = pointer.String("legacy")
	g.Expect(r.Update(ctx, sts)).To(Succeed())
	before := sts.DeepCopy()
	_, err = r.Reconcile(ctx, req)
	g.Expect(err).To(MatchError(ContainSubstring("incompatible volume claims")))
	g.Expect(r.Get(ctx, key, sts)).To(Succeed())
	g.Expect(sts).To(Equal(before))
	g.Expect(r.Get(ctx, req.NamespacedName, rs)).To(Succeed())
	g.Expect(rs.Status.Phase).To(Equal(cachev1.RedisPhase(cachev1.RedisPhaseError)))
}

var _ = Describe("RedisSentinel API server reconciliation", func() {
	It("preserves server defaults and assigned addresses, and repairs drift without unnecessary writes", func() {
		ctx := context.Background()
		rs := sentinelInstance()
		Expect(k8sClient.Create(ctx, rs)).To(Succeed())
		r := &RedisSentinelReconciler{Client: k8sClient}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rs)}
		reconcile := func() {
			result, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeZero())
		}
		reconcile()
		svc := &corev1.Service{}
		key := client.ObjectKey{Name: "cache-sentinel", Namespace: rs.Namespace}
		Expect(r.Get(ctx, key, svc)).To(Succeed())
		ip := svc.Spec.ClusterIP
		Expect(ip).NotTo(BeEmpty())
		svc.Spec.Selector["redis-role"] = "master"
		Expect(r.Update(ctx, svc)).To(Succeed())
		reconcile()
		Expect(r.Get(ctx, key, svc)).To(Succeed())
		Expect(svc.Spec.Selector).NotTo(HaveKey("redis-role"))
		Expect(svc.Spec.ClusterIP).To(Equal(ip))

		// Reject redundant spec and status updates.
		r.Client = readOnlyClient{Client: k8sClient}
		reconcile()
	})
})

type readOnlyClient struct{ client.Client }

func (c readOnlyClient) Update(_ context.Context, obj client.Object, _ ...client.UpdateOption) error {
	Fail("unexpected update to " + obj.GetName())
	return nil
}

func (c readOnlyClient) Status() client.SubResourceWriter {
	Fail("unexpected status write")
	return nil
}
