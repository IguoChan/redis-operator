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
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/pointer"
)

func TestRedisDefaultsAndExporterValidation(t *testing.T) {
	r := &Redis{}
	r.Spec.Exporter.Enable = true
	r.Default()
	if r.Spec.Image != "redis:7.0" || r.Spec.NodePort != 31000 || r.Spec.Storage.HostPath != "" ||
		r.Spec.Storage.StorageClassName != nil || r.Spec.Storage.Size.Cmp(resource.MustParse("1Gi")) != 0 ||
		r.Spec.Exporter.Image != "oliver006/redis_exporter:v1.50.0" || r.Spec.Exporter.Port != 9121 {
		t.Fatalf("unexpected defaults: %+v", r.Spec)
	}
	if err := r.ValidateCreate(); err != nil {
		t.Fatal(err)
	}

	for _, port := range []int32{-1, 0, 6379, 65536} {
		r.Spec.Exporter.Port = port
		before := r.DeepCopy()
		requireInvalidField(t, r.ValidateCreate(), "spec.exporter.port")
		if !reflect.DeepEqual(before, r) {
			t.Fatalf("validation modified the spec for port %d", port)
		}
	}

	r.Spec.Exporter.Port = 9200
	r.Spec.Exporter.Image = "custom:v2"
	r.Default()
	if r.Spec.Exporter.Port != 9200 || r.Spec.Exporter.Image != "custom:v2" {
		t.Fatal("explicit exporter settings were overwritten")
	}
}

func TestRedisSentinelDefaultsAndMigration(t *testing.T) {
	rs := &RedisSentinel{}
	rs.Default()
	s := &rs.Spec
	if s.Image != "redis:7.0" || s.SentinelImage != "redis:7.0" || s.RedisReplicas != 3 || s.SentinelReplicas != 3 ||
		s.Storage.StorageClassName != nil || s.Storage.Size.Cmp(resource.MustParse("1Gi")) != 0 {
		t.Fatalf("unexpected defaults: %+v", s)
	}
	if err := rs.ValidateCreate(); err != nil {
		t.Fatal(err)
	}

	s.MasterNodePort, s.NodePort, s.SentinelNodePort = 30999, 31000, 31001
	s.Storage.HostPath = "/data"
	rs.Default()
	err := rs.ValidateCreate()
	for _, field := range []string{"masterNodePort", "nodePort", "sentinelNodePort", "storage.hostPath"} {
		requireInvalidField(t, err, "spec."+field)
	}
}

func TestRedisSentinelLegacyFinalizerRemoval(t *testing.T) {
	legacy := &RedisSentinel{}
	legacy.Default()
	legacy.Spec.Storage.HostPath = "/data"
	legacy.Spec.MasterNodePort, legacy.Spec.NodePort, legacy.Spec.SentinelNodePort = 30999, 31000, 31001
	legacy.Finalizers = []string{metav1.FinalizerDeleteDependents}

	next := legacy.DeepCopy()
	next.Finalizers = nil
	requireInvalidField(t, next.ValidateUpdate(legacy), "spec.storage.hostPath")

	now := metav1.Now()
	next.DeletionTimestamp = &now
	requireInvalidField(t, next.ValidateUpdate(legacy), "spec.storage.hostPath")
	legacy.DeletionTimestamp = &now
	requireInvalidField(t, legacy.DeepCopy().ValidateUpdate(legacy), "spec.storage.hostPath")
	next.Default()
	if err := next.ValidateUpdate(legacy); err != nil {
		t.Fatalf("garbage collector cannot remove foregroundDeletion: %v", err)
	}

	next.Spec.RedisReplicas++
	if err := next.ValidateUpdate(legacy); err == nil {
		t.Fatal("finalizer removal also admitted a legacy spec change")
	}

	legacy.Spec.SentinelImage = ""
	next = legacy.DeepCopy()
	next.Finalizers = nil
	next.Default()
	if !reflect.DeepEqual(legacy.Spec, next.Spec) {
		t.Fatal("defaulting changed a terminating object's spec")
	}
}

func TestServiceNames(t *testing.T) {
	r := &Redis{}
	r.Default()
	r.Name = "cache.example"
	requireInvalidField(t, r.ValidateCreate(), "metadata.name")

	rs := &RedisSentinel{}
	rs.Default()
	rs.Name = strings.Repeat("a", 45)
	if err := rs.ValidateCreate(); err != nil {
		t.Fatal(err)
	}
	rs.Name += "a"
	requireInvalidField(t, rs.ValidateCreate(), "metadata.name")
}

func TestRedisValidation(t *testing.T) {
	r := &Redis{}
	r.Default()
	r.Spec.NodePort = 29999
	r.Spec.Storage.HostPath = "/data"
	r.Spec.Storage.Size = resource.MustParse("11Gi")
	r.Spec.Storage.StorageClassName = pointer.String("invalid name")
	err := r.ValidateCreate()
	for _, field := range []string{"nodePort", "storage.hostPath", "storage.size", "storage.storageClassName"} {
		requireInvalidField(t, err, "spec."+field)
	}

	rs := &RedisSentinel{}
	rs.Default()
	rs.Spec.RedisReplicas = 8
	rs.Spec.SentinelReplicas = 2
	rs.Spec.Storage.Size = resource.MustParse("101Gi")
	err = rs.ValidateCreate()
	for _, field := range []string{"redisReplicas", "sentinelReplicas", "storage.size"} {
		requireInvalidField(t, err, "spec."+field)
	}
}

func TestRedisImmutableFields(t *testing.T) {
	prev := &Redis{}
	prev.Default()
	for field, change := range map[string]func(*RedisSpec){
		"image":                    func(s *RedisSpec) { s.Image = "redis:8" },
		"storage.size":             func(s *RedisSpec) { s.Storage.Size = resource.MustParse("2Gi") },
		"storage.storageClassName": func(s *RedisSpec) { s.Storage.StorageClassName = pointer.String("") },
	} {
		next := prev.DeepCopy()
		change(&next.Spec)
		requireInvalidField(t, next.ValidateUpdate(prev), "spec."+field)
	}
	next := prev.DeepCopy()
	next.Spec.Storage.Size = resource.MustParse("1024Mi")
	next.Spec.NodePort = 31002
	next.Spec.Exporter.Enable = true
	next.Default()
	if err := next.ValidateUpdate(prev); err != nil {
		t.Fatal(err)
	}
}

func TestRedisSentinelImmutableFields(t *testing.T) {
	prev := &RedisSentinel{}
	prev.Spec.Storage.StorageClassName = pointer.String("standard")
	prev.Default()
	for field, change := range map[string]func(*RedisSentinelSpec){
		"image":                    func(s *RedisSentinelSpec) { s.Image = "redis:8" },
		"sentinelImage":            func(s *RedisSentinelSpec) { s.SentinelImage = "redis:8" },
		"sentinelReplicas":         func(s *RedisSentinelSpec) { s.SentinelReplicas = 5 },
		"storage.size":             func(s *RedisSentinelSpec) { s.Storage.Size = resource.MustParse("2Gi") },
		"storage.storageClassName": func(s *RedisSentinelSpec) { s.Storage.StorageClassName = pointer.String("fast") },
	} {
		next := prev.DeepCopy()
		change(&next.Spec)
		requireInvalidField(t, next.ValidateUpdate(prev), "spec."+field)
	}
	next := prev.DeepCopy()
	next.Spec.RedisReplicas = 5
	if err := next.ValidateUpdate(prev); err != nil {
		t.Fatal(err)
	}
	requireInvalidField(t, prev.ValidateUpdate(next), "spec.redisReplicas")
}

func requireInvalidField(t *testing.T, err error, path string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("expected validation error at %s, got %v", path, err)
	}
}
