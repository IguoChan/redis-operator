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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("Redis admission", func() {
	It("defaults standalone storage and exporter through the API server", func() {
		instance := &Redis{ObjectMeta: metav1.ObjectMeta{Name: "standalone", Namespace: "default"}}
		instance.Spec.Exporter.Enable = true
		Expect(k8sClient.Create(ctx, instance)).To(Succeed())
		Expect(instance.Spec.Storage.Size.String()).To(Equal("1Gi"))
		Expect(instance.Spec.Storage.StorageClassName).To(BeNil())
		Expect(instance.Spec.Storage.HostPath).To(BeEmpty())
		Expect(instance.Spec.NodePort).To(Equal(int32(31000)))
		Expect(instance.Spec.Exporter.Port).To(Equal(int32(9121)))
	})

	It("defaults HA without NodePorts and permits growth but rejects shrinking", func() {
		instance := &RedisSentinel{ObjectMeta: metav1.ObjectMeta{Name: "ha", Namespace: "default"}}
		Expect(k8sClient.Create(ctx, instance)).To(Succeed())
		Expect(instance.Spec.RedisReplicas).To(Equal(int32(3)))
		Expect(instance.Spec.SentinelReplicas).To(Equal(int32(3)))
		Expect(instance.Spec.Storage.Size.String()).To(Equal("1Gi"))
		Expect(instance.Spec.NodePort).To(BeZero())
		Expect(instance.Spec.MasterNodePort).To(BeZero())
		Expect(instance.Spec.SentinelNodePort).To(BeZero())

		instance.Spec.RedisReplicas = 4
		Expect(k8sClient.Update(ctx, instance)).To(Succeed())
		instance.Spec.RedisReplicas = 3
		Expect(k8sClient.Update(ctx, instance)).To(MatchError(ContainSubstring("spec.redisReplicas")))
	})

	It("reports each deprecated routing and storage field at admission", func() {
		legacy := &RedisSentinel{ObjectMeta: metav1.ObjectMeta{Name: "legacy", Namespace: "default"}}
		legacy.Spec.MasterNodePort, legacy.Spec.NodePort, legacy.Spec.SentinelNodePort = 30999, 31000, 31001
		legacy.Spec.Storage.HostPath = "/data"
		err := k8sClient.Create(ctx, legacy)
		for _, path := range []string{"spec.masterNodePort", "spec.nodePort", "spec.sentinelNodePort", "spec.storage.hostPath"} {
			Expect(err).To(MatchError(ContainSubstring(path)))
		}

		standalone := &Redis{ObjectMeta: metav1.ObjectMeta{Name: "legacy", Namespace: "default"}}
		standalone.Spec.Storage.HostPath = "/data"
		Expect(k8sClient.Create(ctx, standalone)).To(MatchError(ContainSubstring("spec.storage.hostPath")))
	})
})
