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
	"errors"
	"testing"

	cachev1 "github.com/IguoChan/redis-operator/api/v1"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/pointer"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newStandaloneReconciler(t *testing.T, redis *cachev1.Redis, extra ...client.Object) (*RedisReconciler, ctrl.Request) {
	t.Helper()
	g := NewWithT(t)
	s := runtime.NewScheme()
	g.Expect(corev1.AddToScheme(s)).To(Succeed())
	g.Expect(appsv1.AddToScheme(s)).To(Succeed())
	g.Expect(cachev1.AddToScheme(s)).To(Succeed())
	redis.Name, redis.Namespace, redis.UID = "cache", "apps", "redis-uid"
	redis.Default()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(redis).WithObjects(extra...).Build()
	return &RedisReconciler{Client: c}, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(redis)}
}

func TestStandaloneReconcile(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	redis := &cachev1.Redis{}
	redis.Spec.NodePort = 31300
	redis.Spec.Storage.StorageClassName = pointer.String("fast")
	redis.Spec.Exporter.Enable = true
	r, req := newStandaloneReconciler(t, redis)
	sts := &appsv1.StatefulSet{}
	svc, exporter := &corev1.Service{}, &corev1.Service{}
	stsKey := client.ObjectKey{Namespace: redis.Namespace, Name: "cache-redis"}
	svcKey := client.ObjectKey{Namespace: redis.Namespace, Name: "cache-svc"}
	exporterKey := client.ObjectKey{Namespace: redis.Namespace, Name: "cache-exporter"}
	reconcile := func() {
		t.Helper()
		result, err := r.Reconcile(ctx, req)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(BeZero())
		g.Expect(r.Get(ctx, req.NamespacedName, redis)).To(Succeed())
		g.Expect(r.Get(ctx, stsKey, sts)).To(Succeed())
		g.Expect(r.Get(ctx, svcKey, svc)).To(Succeed())
	}

	reconcile()
	g.Expect(redis.Status.Phase).To(Equal(cachev1.RedisPhase(cachev1.RedisPhasePending)))
	g.Expect(redis.Status.Endpoint).To(BeEmpty())
	g.Expect(metav1.IsControlledBy(sts, redis)).To(BeTrue())
	g.Expect(sts.Spec.VolumeClaimTemplates).To(HaveLen(1))
	claim := sts.Spec.VolumeClaimTemplates[0]
	g.Expect(claim.Name).To(Equal("redis-data"))
	g.Expect(claim.Spec.StorageClassName).To(HaveValue(Equal("fast")))
	g.Expect(claim.Spec.Resources.Requests.Storage().Cmp(redis.Spec.Storage.Size)).To(BeZero())
	g.Expect(sts.Spec.Template.Spec.Containers).To(HaveLen(2))
	g.Expect(sts.Spec.Template.Spec.Containers[0].ReadinessProbe).NotTo(BeNil())
	g.Expect(sts.Spec.Template.Spec.Containers[1].Name).To(Equal("redis-exporter"))
	g.Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeNodePort))
	g.Expect(svc.Spec.Ports).To(HaveLen(1))
	g.Expect(svc.Spec.Ports[0].NodePort).To(Equal(int32(31300)))
	g.Expect(r.Get(ctx, exporterKey, exporter)).To(Succeed())
	g.Expect(exporter.Spec.Ports).To(HaveLen(1))
	g.Expect(exporter.Spec.Ports[0].Port).To(Equal(redis.Spec.Exporter.Port))

	// The fake client doesn't assign or advance generation on a write.
	sts.Generation = 2
	g.Expect(r.Update(ctx, sts)).To(Succeed())
	sts.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: 1, CurrentRevision: "v1", UpdateRevision: "v1",
		Replicas: 1, CurrentReplicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1,
	}
	g.Expect(r.Status().Update(ctx, sts)).To(Succeed())
	reconcile()
	g.Expect(redis.Status.Phase).To(Equal(cachev1.RedisPhase(cachev1.RedisPhasePending)))
	sts.Status.ObservedGeneration = sts.Generation
	g.Expect(r.Status().Update(ctx, sts)).To(Succeed())
	reconcile()
	g.Expect(redis.Status).To(Equal(cachev1.RedisStatus{
		Phase: cachev1.RedisPhaseReady, Endpoint: "cache-svc.apps.svc:6379",
	}))

	versions := func() []string {
		return []string{redis.ResourceVersion, sts.ResourceVersion, svc.ResourceVersion, exporter.ResourceVersion}
	}
	before := versions()
	reconcile()
	g.Expect(r.Get(ctx, exporterKey, exporter)).To(Succeed())
	g.Expect(versions()).To(Equal(before), "stable resources should not be rewritten")

	sts.Status.ReadyReplicas = 0
	g.Expect(r.Status().Update(ctx, sts)).To(Succeed())
	redis.Spec.Exporter.Enable = false
	redis.Spec.NodePort = 31301
	g.Expect(r.Update(ctx, redis)).To(Succeed())
	reconcile()
	g.Expect(redis.Status.Phase).To(Equal(cachev1.RedisPhase(cachev1.RedisPhasePending)))
	g.Expect(redis.Status.Endpoint).To(BeEmpty())
	g.Expect(svc.Spec.Ports[0].NodePort).To(Equal(int32(31301)))
	g.Expect(sts.Spec.Template.Spec.Containers).To(HaveLen(1))
	g.Expect(apierrors.IsNotFound(r.Get(ctx, exporterKey, exporter))).To(BeTrue())
}

func TestStandaloneLeavesUnrelatedExporterAlone(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	foreign := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: "cache-exporter", Namespace: "apps", UID: "other-service",
		OwnerReferences: []metav1.OwnerReference{{
			Kind: "Redis", Name: "cache", Controller: pointer.Bool(true), UID: "previous-owner",
		}},
	}}
	r, req := newStandaloneReconciler(t, &cachev1.Redis{}, foreign)
	_, err := r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Get(ctx, client.ObjectKeyFromObject(foreign), foreign)).To(Succeed())
	g.Expect(string(foreign.UID)).To(Equal("other-service"))
	sts := &appsv1.StatefulSet{}
	g.Expect(r.Get(ctx, client.ObjectKey{Namespace: "apps", Name: "cache-redis"}, sts)).To(Succeed())
	g.Expect(sts.Spec.VolumeClaimTemplates[0].Spec.StorageClassName).To(BeNil())
}

func TestStandaloneDoesNotAdoptSentinelStatefulSet(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	foreign := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
		Name: "cache-redis", Namespace: "apps",
		OwnerReferences: []metav1.OwnerReference{{
			Kind: "RedisSentinel", Name: "cache", Controller: pointer.Bool(true), UID: "sentinel-uid",
		}},
	}, Spec: appsv1.StatefulSetSpec{Replicas: pointer.Int32(3)}}
	r, req := newStandaloneReconciler(t, &cachev1.Redis{}, foreign)
	_, err := r.Reconcile(ctx, req)
	g.Expect(err).To(HaveOccurred())
	g.Expect(r.Get(ctx, client.ObjectKeyFromObject(foreign), foreign)).To(Succeed())
	g.Expect(foreign.Spec.Replicas).To(HaveValue(Equal(int32(3))))
}

func TestStandaloneRejectsLegacyStorageBeforeCreatingResources(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	redis := &cachev1.Redis{}
	redis.Spec.Storage.HostPath = "/data"
	r, req := newStandaloneReconciler(t, redis)
	_, err := r.Reconcile(ctx, req)
	g.Expect(err).To(HaveOccurred())
	g.Expect(r.Get(ctx, req.NamespacedName, redis)).To(Succeed())
	g.Expect(redis.Status.Message).To(ContainSubstring("hostPath"))
	sets := &appsv1.StatefulSetList{}
	g.Expect(r.List(ctx, sets)).To(Succeed())
	g.Expect(sets.Items).To(BeEmpty())
	services := &corev1.ServiceList{}
	g.Expect(r.List(ctx, services)).To(Succeed())
	g.Expect(services.Items).To(BeEmpty())
}

type standaloneCreateFailure struct {
	client.Client
	err error
}

func (c standaloneCreateFailure) Create(context.Context, client.Object, ...client.CreateOption) error {
	return c.err
}

func TestStandaloneReconcileReturnsOriginalError(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	redis := &cachev1.Redis{Status: cachev1.RedisStatus{Phase: cachev1.RedisPhaseReady, Endpoint: "stale"}}
	r, req := newStandaloneReconciler(t, redis)
	failure := errors.New("create denied")
	r.Client = standaloneCreateFailure{Client: r.Client, err: failure}
	for i := 0; i < 2; i++ {
		_, err := r.Reconcile(ctx, req)
		g.Expect(errors.Is(err, failure)).To(BeTrue())
		g.Expect(r.Get(ctx, req.NamespacedName, redis)).To(Succeed())
		g.Expect(redis.Status).To(Equal(cachev1.RedisStatus{Phase: cachev1.RedisPhaseError, Message: err.Error()}))
	}
}
