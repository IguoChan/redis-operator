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

package v1

import (
	"fmt"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

const (
	MinRedisSize    = "1Gi"
	MaxRedisSize    = "100Gi"
	MinSentinelSize = "100Mi"
	MinReplicas     = 3
	MaxReplicas     = 7
)

func (r *RedisSentinel) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr).For(r).Complete()
}

//+kubebuilder:webhook:path=/mutate-cache-iguochan-io-v1-redissentinel,mutating=true,failurePolicy=fail,sideEffects=None,groups=cache.iguochan.io,resources=redissentinels,verbs=create;update,versions=v1,name=mredissentinel.kb.io,admissionReviewVersions=v1

var _ webhook.Defaulter = &RedisSentinel{}

func (r *RedisSentinel) Default() {
	// Keep the stored spec intact when Kubernetes removes finalizers.
	if !r.DeletionTimestamp.IsZero() {
		return
	}
	if r.Spec.Image == "" {
		r.Spec.Image = "redis:7.0"
	}
	if r.Spec.SentinelImage == "" {
		r.Spec.SentinelImage = "redis:7.0"
	}
	if r.Spec.RedisReplicas == 0 {
		r.Spec.RedisReplicas = MinReplicas
	}
	if r.Spec.SentinelReplicas == 0 {
		r.Spec.SentinelReplicas = MinReplicas
	}
	if r.Spec.Storage.Size.IsZero() {
		r.Spec.Storage.Size = resource.MustParse(MinRedisSize)
	}
}

//+kubebuilder:webhook:path=/validate-cache-iguochan-io-v1-redissentinel,mutating=false,failurePolicy=fail,sideEffects=None,groups=cache.iguochan.io,resources=redissentinels,verbs=create;update,versions=v1,name=vredissentinel.kb.io,admissionReviewVersions=v1

var _ webhook.Validator = &RedisSentinel{}

func (r *RedisSentinel) ValidateCreate() error {
	spec := r.Spec
	errs := validateStorage(StorageSpec(spec.Storage), MinRedisSize, MaxRedisSize)
	errs = append(errs, validateServiceName(r.Name, "-sentinel-headless")...)
	path := field.NewPath("spec")
	replicaRange := fmt.Sprintf("must be between %d and %d", MinReplicas, MaxReplicas)
	if spec.RedisReplicas < MinReplicas || spec.RedisReplicas > MaxReplicas {
		errs = append(errs, field.Invalid(path.Child("redisReplicas"), spec.RedisReplicas, replicaRange))
	}
	if spec.SentinelReplicas < MinReplicas || spec.SentinelReplicas > MaxReplicas {
		errs = append(errs, field.Invalid(path.Child("sentinelReplicas"), spec.SentinelReplicas, replicaRange))
	}

	const migrate = "NodePort access is no longer supported, migrate clients to the in-cluster Sentinel service"
	if spec.MasterNodePort != 0 {
		errs = append(errs, field.Forbidden(path.Child("masterNodePort"), migrate))
	}
	if spec.NodePort != 0 {
		errs = append(errs, field.Forbidden(path.Child("nodePort"), migrate))
	}
	if spec.SentinelNodePort != 0 {
		errs = append(errs, field.Forbidden(path.Child("sentinelNodePort"), migrate))
	}
	return errs.ToAggregate()
}

func (r *RedisSentinel) ValidateUpdate(old runtime.Object) error {
	prev, ok := old.(*RedisSentinel)
	if !ok {
		return fmt.Errorf("expected a RedisSentinel object but got %T", old)
	}
	// A legacy spec can fail current admission rules. Its garbage collector
	// still needs to remove foregroundDeletion after the dependents are gone.
	if !prev.DeletionTimestamp.IsZero() && !r.DeletionTimestamp.IsZero() &&
		len(r.Finalizers) < len(prev.Finalizers) && equality.Semantic.DeepEqual(prev.Spec, r.Spec) {
		return nil
	}
	if err := r.ValidateCreate(); err != nil {
		return err
	}
	path := field.NewPath("spec")
	if prev.Spec.Image != r.Spec.Image {
		return field.Forbidden(path.Child("image"), "Redis image cannot be changed after creation")
	}
	if prev.Spec.SentinelImage != r.Spec.SentinelImage {
		return field.Forbidden(path.Child("sentinelImage"), "Sentinel image cannot be changed after creation")
	}
	if r.Spec.RedisReplicas < prev.Spec.RedisReplicas {
		return field.Forbidden(path.Child("redisReplicas"), "scaling down could remove the current Redis master")
	}
	if prev.Spec.SentinelReplicas != r.Spec.SentinelReplicas {
		return field.Forbidden(path.Child("sentinelReplicas"), "Sentinel persists its quorum, changing membership online is unsupported")
	}
	return validateStorageUpdate(StorageSpec(prev.Spec.Storage), StorageSpec(r.Spec.Storage))
}

func (r *RedisSentinel) ValidateDelete() error { return nil }
