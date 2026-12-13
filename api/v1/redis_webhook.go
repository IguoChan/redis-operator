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

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/pointer"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

const (
	MinStorageSize = "1Gi"
	MaxStorageSize = "10Gi"
)

func (r *Redis) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr).For(r).Complete()
}

//+kubebuilder:webhook:path=/mutate-cache-iguochan-io-v1-redis,mutating=true,failurePolicy=fail,sideEffects=None,groups=cache.iguochan.io,resources=redis,verbs=create;update,versions=v1,name=mredis.kb.io,admissionReviewVersions=v1

var _ webhook.Defaulter = &Redis{}

func (r *Redis) Default() {
	if r.Spec.Image == "" {
		r.Spec.Image = "redis:7.0"
	}
	if r.Spec.NodePort == 0 {
		r.Spec.NodePort = 31000
	}
	if r.Spec.Storage.Size.IsZero() {
		r.Spec.Storage.Size = resource.MustParse(MinStorageSize)
	}
	if r.Spec.Exporter.Enable {
		if r.Spec.Exporter.Image == "" {
			r.Spec.Exporter.Image = "oliver006/redis_exporter:v1.50.0"
		}
		if r.Spec.Exporter.Port == 0 {
			r.Spec.Exporter.Port = 9121
		}
	}
}

//+kubebuilder:webhook:path=/validate-cache-iguochan-io-v1-redis,mutating=false,failurePolicy=fail,sideEffects=None,groups=cache.iguochan.io,resources=redis,verbs=create;update,versions=v1,name=vredis.kb.io,admissionReviewVersions=v1

var _ webhook.Validator = &Redis{}

func (r *Redis) ValidateCreate() error {
	errs := validateStorage(r.Spec.Storage, MinStorageSize, MaxStorageSize)
	errs = append(errs, validateServiceName(r.Name, "-exporter")...)
	if r.Spec.NodePort < 30000 || r.Spec.NodePort > 32767 {
		errs = append(errs, field.Invalid(field.NewPath("spec", "nodePort"), r.Spec.NodePort, "must be between 30000 and 32767"))
	}
	if exporter := r.Spec.Exporter; exporter.Enable {
		path := field.NewPath("spec", "exporter")
		if exporter.Image == "" {
			errs = append(errs, field.Required(path.Child("image"), "set the exporter image"))
		}
		if exporter.Port < 1 || exporter.Port > 65535 || exporter.Port == 6379 {
			errs = append(errs, field.Invalid(path.Child("port"), exporter.Port, "must be between 1 and 65535 and different from Redis port 6379"))
		}
	}
	return errs.ToAggregate()
}

func (r *Redis) ValidateUpdate(old runtime.Object) error {
	prev, ok := old.(*Redis)
	if !ok {
		return fmt.Errorf("expected a Redis object but got %T", old)
	}
	if err := r.ValidateCreate(); err != nil {
		return err
	}
	if prev.Spec.Image != r.Spec.Image {
		return field.Forbidden(field.NewPath("spec", "image"), "image cannot be changed after creation")
	}
	return validateStorageUpdate(prev.Spec.Storage, r.Spec.Storage)
}

func (r *Redis) ValidateDelete() error { return nil }

// A CR name can be a DNS subdomain, while the derived Services require a
// single DNS label. Check the longest suffix before creating any resources.
func validateServiceName(name, suffix string) field.ErrorList {
	if name == "" {
		return nil
	}
	if problems := validation.IsDNS1035Label(name + suffix); len(problems) > 0 {
		return field.ErrorList{field.Invalid(field.NewPath("metadata", "name"), name,
			fmt.Sprintf("must form a valid Service name with suffix %q: %s", suffix, problems[0]))}
	}
	return nil
}

func validateStorage(storage StorageSpec, min, max string) field.ErrorList {
	var errs field.ErrorList
	path := field.NewPath("spec", "storage")
	if storage.HostPath != "" {
		errs = append(errs, field.Forbidden(path.Child("hostPath"), "migrate data to PVCs and use storageClassName instead"))
	}
	if storage.Size.Cmp(resource.MustParse(min)) < 0 || storage.Size.Cmp(resource.MustParse(max)) > 0 {
		errs = append(errs, field.Invalid(path.Child("size"), storage.Size.String(), fmt.Sprintf("must be between %s and %s", min, max)))
	}
	if name := storage.StorageClassName; name != nil && *name != "" {
		for _, reason := range validation.IsDNS1123Subdomain(*name) {
			errs = append(errs, field.Invalid(path.Child("storageClassName"), *name, reason))
		}
	}
	return errs
}

func validateStorageUpdate(old, current StorageSpec) error {
	path := field.NewPath("spec", "storage")
	if old.HostPath != current.HostPath {
		return field.Forbidden(path.Child("hostPath"), "migrate data to a new instance using PVCs")
	}
	if old.Size.Cmp(current.Size) != 0 {
		return field.Forbidden(path.Child("size"), "volume claim size cannot be changed after creation")
	}
	if !pointer.StringEqual(old.StorageClassName, current.StorageClassName) {
		return field.Forbidden(path.Child("storageClassName"), "storage class cannot be changed after creation")
	}
	return nil
}
