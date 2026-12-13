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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/pointer"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// RedisReconciler reconciles a standalone Redis instance.
type RedisReconciler struct {
	client.Client
	Recorder record.EventRecorder
}

const (
	RedisPort          = 6379
	RecordReasonFailed = "Failed"
)

//+kubebuilder:rbac:groups=cache.iguochan.io,resources=redis,verbs=get;list;watch
//+kubebuilder:rbac:groups=cache.iguochan.io,resources=redis/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=cache.iguochan.io,resources=redis/finalizers,verbs=update
//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch

func (r *RedisReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	redis := &cachev1.Redis{}
	if err := r.Get(ctx, req.NamespacedName, redis); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !redis.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	sts, err := r.reconcileResources(ctx, redis)
	var status cachev1.RedisStatus
	switch {
	case err != nil:
		status.Phase = cachev1.RedisPhaseError
		status.Message = err.Error()
	case !statefulSetReady(sts):
		status.Phase = cachev1.RedisPhasePending
		status.Message = "Waiting for the Redis StatefulSet to become ready"
	default:
		status.Phase = cachev1.RedisPhaseReady
		status.Endpoint = fmt.Sprintf("%s-svc.%s.svc:%d", redis.Name, redis.Namespace, RedisPort)
	}

	if redis.Status != status {
		redis.Status = status
		if err != nil && r.Recorder != nil {
			r.Recorder.Event(redis, corev1.EventTypeWarning, RecordReasonFailed, status.Message)
		}
		if statusErr := r.Status().Update(ctx, redis); statusErr != nil {
			if err != nil {
				return ctrl.Result{}, fmt.Errorf("%w (updating Redis status failed: %v)", err, statusErr)
			}
			return ctrl.Result{}, statusErr
		}
	}
	return ctrl.Result{}, err
}

func (r *RedisReconciler) reconcileResources(ctx context.Context, redis *cachev1.Redis) (*appsv1.StatefulSet, error) {
	// Existing objects may predate admission rules, including the hostPath migration.
	if err := redis.ValidateCreate(); err != nil {
		return nil, err
	}

	sts, err := ensureStatefulSet(ctx, r.Client, redis, standaloneStatefulSet(redis))
	if err != nil {
		return nil, fmt.Errorf("reconcile Redis StatefulSet: %w", err)
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: redis.Name + "-svc", Namespace: redis.Namespace},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeNodePort,
			Selector: standaloneLabels(redis.Name),
			Ports: []corev1.ServicePort{{
				Name:       "redis",
				Protocol:   corev1.ProtocolTCP,
				Port:       RedisPort,
				TargetPort: intstr.FromInt(RedisPort),
				NodePort:   redis.Spec.NodePort,
			}},
		},
	}
	if err := ensureService(ctx, r.Client, redis, svc); err != nil {
		return nil, fmt.Errorf("reconcile Redis Service: %w", err)
	}
	if err := r.reconcileExporterService(ctx, redis); err != nil {
		return nil, fmt.Errorf("reconcile exporter Service: %w", err)
	}
	return sts, nil
}

func standaloneLabels(name string) map[string]string {
	return map[string]string{"app": "redis", "name": name}
}

func standaloneStatefulSet(redis *cachev1.Redis) *appsv1.StatefulSet {
	containers := []corev1.Container{{
		Name:            "redis",
		Image:           redis.Spec.Image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Ports: []corev1.ContainerPort{{
			Name: "redis", ContainerPort: RedisPort, Protocol: corev1.ProtocolTCP,
		}},
		ReadinessProbe: redisProbe(RedisPort),
		VolumeMounts:   []corev1.VolumeMount{{Name: "redis-data", MountPath: "/data"}},
	}}
	if exporter := redis.Spec.Exporter; exporter.Enable {
		containers = append(containers, corev1.Container{
			Name:            "redis-exporter",
			Image:           exporter.Image,
			ImagePullPolicy: corev1.PullIfNotPresent,
			Ports: []corev1.ContainerPort{{
				Name: "metrics", ContainerPort: exporter.Port, Protocol: corev1.ProtocolTCP,
			}},
			Args: []string{
				fmt.Sprintf("--redis.addr=localhost:%d", RedisPort),
				fmt.Sprintf("--web.listen-address=:%d", exporter.Port),
			},
			Resources: exporter.Resources,
		})
	}

	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: redis.Name + "-redis", Namespace: redis.Namespace},
		Spec: appsv1.StatefulSetSpec{
			ServiceName: redis.Name + "-svc",
			Replicas:    pointer.Int32(1),
			Selector:    &metav1.LabelSelector{MatchLabels: standaloneLabels(redis.Name)},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: standaloneLabels(redis.Name)},
				Spec:       corev1.PodSpec{Containers: containers},
			},
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
				dataClaim("redis-data", redis.Spec.Storage.Size, redis.Spec.Storage.StorageClassName),
			},
		},
	}
}

func (r *RedisReconciler) reconcileExporterService(ctx context.Context, redis *cachev1.Redis) error {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: redis.Name + "-exporter", Namespace: redis.Namespace},
	}
	if !redis.Spec.Exporter.Enable {
		if err := r.Get(ctx, client.ObjectKeyFromObject(svc), svc); err != nil {
			return client.IgnoreNotFound(err)
		}
		if !metav1.IsControlledBy(svc, redis) || !svc.DeletionTimestamp.IsZero() {
			return nil
		}
		// A replacement at the same name must survive a stale cache read.
		return client.IgnoreNotFound(r.Delete(ctx, svc, client.Preconditions{
			UID: &svc.UID, ResourceVersion: &svc.ResourceVersion,
		}))
	}

	port := redis.Spec.Exporter.Port
	svc.Labels = standaloneLabels(redis.Name)
	svc.Spec = corev1.ServiceSpec{
		Type:     corev1.ServiceTypeClusterIP,
		Selector: standaloneLabels(redis.Name),
		Ports: []corev1.ServicePort{{
			Name:       "metrics",
			Protocol:   corev1.ProtocolTCP,
			Port:       port,
			TargetPort: intstr.FromInt(int(port)),
		}},
	}
	return ensureService(ctx, r.Client, redis, svc)
}

func (r *RedisReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&cachev1.Redis{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.Service{}).
		Complete(r)
}
