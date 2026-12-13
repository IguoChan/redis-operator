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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/pointer"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

//+kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update
//+kubebuilder:rbac:groups=core,resources=services,verbs=get;list;watch;create;update;delete
//+kubebuilder:rbac:groups=core,resources=configmaps,verbs=get;list;watch;create;update

// Never adopt a name collision, including an object left by an earlier CR of the same name.
func reconcileMetadata(c client.Client, owner, obj client.Object, labels map[string]string) error {
	if obj.GetResourceVersion() != "" && !metav1.IsControlledBy(obj, owner) {
		return fmt.Errorf("%T %s is not controlled by this instance", obj, client.ObjectKeyFromObject(obj))
	}
	if obj.GetDeletionTimestamp() != nil {
		return fmt.Errorf("%T %s is being deleted", obj, client.ObjectKeyFromObject(obj))
	}
	merged := obj.GetLabels()
	if len(labels) > 0 && merged == nil {
		merged = make(map[string]string)
	}
	for k, v := range labels {
		merged[k] = v
	}
	obj.SetLabels(merged)
	return ctrl.SetControllerReference(owner, obj, c.Scheme())
}

func ensureService(ctx context.Context, c client.Client, owner client.Object, desired *corev1.Service) error {
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: desired.Name, Namespace: desired.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, c, svc, func() error {
		if err := reconcileMetadata(c, owner, svc, desired.Labels); err != nil {
			return err
		}
		// Keep the API server's assigned ClusterIP, IP families and policy defaults.
		if svc.ResourceVersion == "" {
			svc.Spec.ClusterIP = desired.Spec.ClusterIP
		} else if (svc.Spec.ClusterIP == corev1.ClusterIPNone) != (desired.Spec.ClusterIP == corev1.ClusterIPNone) {
			return fmt.Errorf("Service %s has incompatible clusterIP", svc.Name)
		}
		svc.Spec.Type = desired.Spec.Type
		svc.Spec.Selector = desired.Spec.Selector
		svc.Spec.Ports = desired.Spec.Ports
		svc.Spec.PublishNotReadyAddresses = desired.Spec.PublishNotReadyAddresses
		return nil
	})
	return err
}

func ensureStatefulSet(ctx context.Context, c client.Client, owner client.Object, desired *appsv1.StatefulSet) (*appsv1.StatefulSet, error) {
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: desired.Name, Namespace: desired.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, c, sts, func() error {
		if err := reconcileMetadata(c, owner, sts, desired.Labels); err != nil {
			return err
		}
		if sts.ResourceVersion == "" {
			sts.Spec = desired.Spec
			return nil
		}
		if err := checkStatefulSet(sts, desired); err != nil {
			return err
		}
		sts.Spec.Replicas = desired.Spec.Replicas
		// Ignore fields defaulted by the API server. Compare the managed container
		// list and exporter resources explicitly so removing them is effective too.
		want, have := desired.Spec.Template.Spec, &sts.Spec.Template.Spec
		for k, v := range desired.Spec.Template.Labels {
			if sts.Spec.Template.Labels == nil {
				sts.Spec.Template.Labels = map[string]string{}
			}
			sts.Spec.Template.Labels[k] = v
		}
		if !containersMatch(want.Containers, have.Containers) {
			have.Containers = want.Containers
		}
		if !equality.Semantic.DeepDerivative(want.Volumes, have.Volumes) {
			have.Volumes = want.Volumes
		}
		return nil
	})
	return sts, err
}

func containersMatch(want, have []corev1.Container) bool {
	if len(want) != len(have) || !equality.Semantic.DeepDerivative(want, have) {
		return false
	}
	for i := range want {
		if !equality.Semantic.DeepEqual(want[i].Resources, have[i].Resources) {
			return false
		}
	}
	return true
}

// The claim template, governing Service and pod management policy cannot be
// changed in place. Leave existing storage intact and report a migration error.
func checkStatefulSet(sts, desired *appsv1.StatefulSet) error {
	spec, want := sts.Spec, desired.Spec
	if spec.ServiceName != want.ServiceName || !equality.Semantic.DeepEqual(spec.Selector, want.Selector) ||
		(want.PodManagementPolicy != "" && spec.PodManagementPolicy != want.PodManagementPolicy) {
		return fmt.Errorf("StatefulSet %s has incompatible immutable fields, migrate to a new instance", sts.Name)
	}
	claims, expected := spec.VolumeClaimTemplates, want.VolumeClaimTemplates
	if len(claims) != 1 || len(expected) != 1 || claims[0].Name != expected[0].Name ||
		!pointer.StringEqual(claims[0].Spec.StorageClassName, expected[0].Spec.StorageClassName) ||
		!equality.Semantic.DeepDerivative(expected[0].Spec, claims[0].Spec) {
		return fmt.Errorf("StatefulSet %s has incompatible volume claims, migrate data to a new instance", sts.Name)
	}
	return nil
}

func statefulSetReady(sts *appsv1.StatefulSet) bool {
	if sts == nil || sts.Spec.Replicas == nil || *sts.Spec.Replicas == 0 {
		return false
	}
	expected, status := *sts.Spec.Replicas, &sts.Status
	return status.ObservedGeneration >= sts.Generation && status.Replicas == expected &&
		status.ReadyReplicas == expected && status.UpdatedReplicas == expected &&
		status.CurrentRevision == status.UpdateRevision
}

func dataClaim(name string, size resource.Quantity, storageClassName *string) corev1.PersistentVolumeClaim {
	return corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: storageClassName,
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: size},
			},
		},
	}
}

func redisProbe(port int32) *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{
			Command: []string{"sh", "-c", fmt.Sprintf(`test "$(redis-cli -p %d ping)" = PONG`, port)},
		}},
		PeriodSeconds: 5, TimeoutSeconds: 2, SuccessThreshold: 1, FailureThreshold: 3,
	}
}
