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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type RedisPhase string

const (
	RedisPhasePending = "Pending"
	RedisPhaseError   = "Error"
	RedisPhaseReady   = "Ready"
)

// RedisSpec defines the desired state of Redis
type RedisSpec struct {
	// Image: Redis Image
	// +kubebuilder:default="redis:7.0"
	Image string `json:"image,omitempty"`

	// NodePort Service
	// +kubebuilder:validation:Minimum=30000
	// +kubebuilder:validation:Maximum=32767
	// +kubebuilder:default=31000
	NodePort int32 `json:"nodePort,omitempty"`

	// 存储配置，创建后不可更改
	// +kubebuilder:default={size:"1Gi"}
	Storage StorageSpec `json:"storage,omitempty"`

	// Exporter
	Exporter ExporterSpec `json:"exporter,omitempty"`
}

// StorageSpec 定义 Redis 存储配置
type StorageSpec struct {
	// 存储大小
	// +kubebuilder:default="1Gi"
	Size resource.Quantity `json:"size,omitempty"`

	// 省略时使用集群默认 StorageClass，空字符串表示使用无存储类的卷。
	StorageClassName *string `json:"storageClassName,omitempty"`

	// Deprecated: 仅用于识别旧配置。请先迁移数据，再改用 PVC。
	HostPath string `json:"hostPath,omitempty"`
}

// ExporterSpec 定义 Redis Exporter 配置
type ExporterSpec struct {
	// 是否启用监控
	Enable bool `json:"enable,omitempty"`

	// 镜像
	// +kubebuilder:default="oliver006/redis_exporter:v1.50.0"
	Image string `json:"image,omitempty"`

	// 端口
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=9121
	Port int32 `json:"port,omitempty"`

	// 资源限制
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`
}

// RedisStatus defines the observed state of Redis
type RedisStatus struct {
	// 部署状态
	Phase RedisPhase `json:"phase,omitempty"`

	// Redis 服务端点
	Endpoint string `json:"endpoint,omitempty"`

	// 等待或调谐失败的原因
	Message string `json:"message,omitempty"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:printcolumn:JSONPath=".status.phase",name=phase,type=string,description="当前阶段"
//+kubebuilder:printcolumn:name="Endpoint",type="string",JSONPath=".status.endpoint",description="访问端点"
//+kubebuilder:printcolumn:name="Image",type="string",JSONPath=".spec.image",description="使用的镜像"
//+kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp",description="创建时间"

// Redis is the Schema for the redis API
type Redis struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RedisSpec   `json:"spec,omitempty"`
	Status RedisStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// RedisList contains a list of Redis
type RedisList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Redis `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Redis{}, &RedisList{})
}
