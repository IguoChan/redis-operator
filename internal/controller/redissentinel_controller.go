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
	"fmt"

	cachev1 "github.com/IguoChan/redis-operator/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/pointer"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const SentinelPort = 26379

// RedisSentinelReconciler manages infrastructure. Sentinel owns the live topology.
type RedisSentinelReconciler struct {
	client.Client
	Recorder record.EventRecorder
}

//+kubebuilder:rbac:groups=cache.iguochan.io,resources=redissentinels,verbs=get;list;watch
//+kubebuilder:rbac:groups=cache.iguochan.io,resources=redissentinels/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=cache.iguochan.io,resources=redissentinels/finalizers,verbs=update

func (r *RedisSentinelReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	rs := &cachev1.RedisSentinel{}
	if err := r.Get(ctx, req.NamespacedName, rs); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !rs.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	status, err := r.reconcileResources(ctx, rs)
	if err != nil {
		status = cachev1.RedisSentinelStatus{Phase: cachev1.RedisPhaseError, Message: err.Error()}
	}
	if rs.Status != status {
		rs.Status = status
		if err != nil && r.Recorder != nil {
			r.Recorder.Event(rs, corev1.EventTypeWarning, RecordReasonFailed, status.Message)
		}
		if statusErr := r.Status().Update(ctx, rs); statusErr != nil {
			if err != nil {
				return ctrl.Result{}, fmt.Errorf("%w (updating RedisSentinel status failed: %v)", err, statusErr)
			}
			return ctrl.Result{}, statusErr
		}
	}
	return ctrl.Result{}, err
}

// A component has its own network identity, bootstrap configuration and PVC per Pod.
type component struct {
	name     string
	port     int32
	image    string
	replicas int32
	storage  resource.Quantity
	config   map[string]string
}

func (r *RedisSentinelReconciler) reconcileResources(ctx context.Context, rs *cachev1.RedisSentinel) (cachev1.RedisSentinelStatus, error) {
	status := cachev1.RedisSentinelStatus{Phase: cachev1.RedisPhasePending}
	// Check old objects too, before changing any bootstrap or network resources.
	if err := rs.ValidateCreate(); err != nil {
		return status, err
	}
	redis := component{
		name: "redis", port: RedisPort, image: rs.Spec.Image, replicas: rs.Spec.RedisReplicas,
		storage: rs.Spec.Storage.Size, config: redisConfigData(rs),
	}
	sentinel := component{
		name: "sentinel", port: SentinelPort, image: rs.Spec.SentinelImage, replicas: rs.Spec.SentinelReplicas,
		storage: resource.MustParse(cachev1.MinSentinelSize), config: sentinelConfigData(rs),
	}

	for _, svc := range []*corev1.Service{redis.service(rs, true), sentinel.service(rs, true), sentinel.service(rs, false)} {
		if err := ensureService(ctx, r.Client, rs, svc); err != nil {
			return status, fmt.Errorf("reconcile Service %s: %w", svc.Name, err)
		}
	}
	for _, part := range []component{redis, sentinel} {
		cm := &corev1.ConfigMap{ObjectMeta: part.metadata(rs, "-config")}
		_, err := controllerutil.CreateOrUpdate(ctx, r.Client, cm, func() error {
			if err := reconcileMetadata(r.Client, rs, cm, part.labels(rs)); err != nil {
				return err
			}
			cm.Data = part.config
			return nil
		})
		if err != nil {
			return status, fmt.Errorf("reconcile ConfigMap %s: %w", cm.Name, err)
		}
	}

	// Create both workloads before checking readiness. Redis needs Sentinel to
	// discover its role, and Sentinel needs the Redis Pod DNS records.
	redisSet, err := ensureStatefulSet(ctx, r.Client, rs, redis.statefulSet(rs))
	if err != nil {
		return status, fmt.Errorf("reconcile Redis StatefulSet: %w", err)
	}
	sentinelSet, err := ensureStatefulSet(ctx, r.Client, rs, sentinel.statefulSet(rs))
	if err != nil {
		return status, fmt.Errorf("reconcile Sentinel StatefulSet: %w", err)
	}
	if !statefulSetReady(redisSet) || !statefulSetReady(sentinelSet) {
		status.Message = fmt.Sprintf("Waiting for StatefulSets (Redis %d/%d, Sentinel %d/%d ready)",
			redisSet.Status.ReadyReplicas, redis.replicas, sentinelSet.Status.ReadyReplicas, sentinel.replicas)
		return status, nil
	}
	status.Phase = cachev1.RedisPhaseReady
	status.SentinelEndpoint = fmt.Sprintf("%s-sentinel.%s.svc:%d", rs.Name, rs.Namespace, SentinelPort)
	return status, nil
}

func (part component) labels(rs *cachev1.RedisSentinel) map[string]string {
	return map[string]string{"app": "redis-sentinel", "name": rs.Name, "component": part.name}
}

func (part component) metadata(rs *cachev1.RedisSentinel, suffix string) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name: rs.Name + "-" + part.name + suffix, Namespace: rs.Namespace, Labels: part.labels(rs),
	}
}

func (part component) service(rs *cachev1.RedisSentinel, headless bool) *corev1.Service {
	svc := &corev1.Service{
		ObjectMeta: part.metadata(rs, ""),
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: part.labels(rs),
			Ports: []corev1.ServicePort{{
				Name: part.name, Protocol: corev1.ProtocolTCP, Port: part.port, TargetPort: intstr.FromInt(int(part.port)),
			}},
		},
	}
	if headless {
		svc.Name += "-headless"
		svc.Spec.ClusterIP = corev1.ClusterIPNone
		svc.Spec.PublishNotReadyAddresses = true
	}
	return svc
}

func (part component) statefulSet(rs *cachev1.RedisSentinel) *appsv1.StatefulSet {
	meta := part.metadata(rs, "")
	configDir := "/" + part.name + "-config"
	claim := dataClaim(part.name+"-data", part.storage, rs.Spec.Storage.StorageClassName)
	return &appsv1.StatefulSet{
		ObjectMeta: meta,
		Spec: appsv1.StatefulSetSpec{
			ServiceName:          meta.Name + "-headless",
			PodManagementPolicy:  appsv1.ParallelPodManagement,
			Replicas:             pointer.Int32(part.replicas),
			Selector:             &metav1.LabelSelector{MatchLabels: part.labels(rs)},
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{claim},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: part.labels(rs)},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: part.name, Image: part.image, ImagePullPolicy: corev1.PullIfNotPresent,
						Command: []string{"sh", configDir + "/init.sh"},
						Ports: []corev1.ContainerPort{{
							Name: part.name, Protocol: corev1.ProtocolTCP, ContainerPort: part.port,
						}},
						ReadinessProbe: redisProbe(part.port),
						VolumeMounts: []corev1.VolumeMount{
							{Name: "config", MountPath: configDir, ReadOnly: true},
							{Name: claim.Name, MountPath: "/data"},
						},
					}},
					Volumes: []corev1.Volume{{
						Name: "config",
						VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
							LocalObjectReference: corev1.LocalObjectReference{Name: meta.Name + "-config"},
						}},
					}},
				},
			},
		},
	}
}

func (r *RedisSentinelReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&cachev1.RedisSentinel{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.ConfigMap{}).
		Complete(r)
}
