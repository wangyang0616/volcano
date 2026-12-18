/*
Copyright 2026 The Volcano Authors.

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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// RecoveryScope identifies the set of replicas to replace.
// +kubebuilder:validation:Enum=Pod;Partition;Job
type RecoveryScope string

const (
	RecoveryScopePod       RecoveryScope = "Pod"
	RecoveryScopePartition RecoveryScope = "Partition"
	RecoveryScopeJob       RecoveryScope = "Job"
)

// RecoveryFallbackReason authorizes the next step of a recovery policy.
// +kubebuilder:validation:Enum=NotApplicable;Failure;Timeout
type RecoveryFallbackReason string

const (
	RecoveryNotApplicable RecoveryFallbackReason = "NotApplicable"
	RecoveryFailure       RecoveryFallbackReason = "Failure"
	RecoveryTimeout       RecoveryFallbackReason = "Timeout"
)

// RecoveryPolicy applies to a single lifecycle rule.
type RecoveryPolicy struct {
	// Pod and Partition may each fall back to Job. Job must be the final step.
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=2
	Steps []RecoveryStep `json:"steps" protobuf:"bytes,1,rep,name=steps"`
}

// RecoveryStep describes one authorized recovery attempt.
type RecoveryStep struct {
	Scope RecoveryScope `json:"scope" protobuf:"bytes,1,opt,name=scope"`
	// TimeoutSeconds defaults to 600 only when Timeout is authorized.
	// +optional
	// +kubebuilder:validation:Minimum=1
	TimeoutSeconds *int32 `json:"timeoutSeconds,omitempty" protobuf:"varint,2,opt,name=timeoutSeconds"`
	// FallbackOn defaults to Failure on a non-final step.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	FallbackOn []RecoveryFallbackReason `json:"fallbackOn,omitempty" protobuf:"bytes,3,rep,name=fallbackOn"`
}

// RecoveryStatus is the intent persisted before any destructive side effects.
type RecoveryStatus struct {
	Scope RecoveryScope `json:"scope" protobuf:"bytes,1,opt,name=scope"`
	// PodGroupUID identifies the group in use at the start of recovery.
	PodGroupUID types.UID `json:"podGroupUID" protobuf:"bytes,2,opt,name=podGroupUID"`
	// StartedAt is persisted only for timed fallback.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty" protobuf:"bytes,3,opt,name=startedAt"`
	// Targets freezes the original Pod identities for local replacement only.
	// +optional
	// +listType=atomic
	Targets []RecoveryTarget `json:"targets,omitempty" protobuf:"bytes,4,rep,name=targets"`
}

// RecoveryTarget prevents delayed requests from deleting a replacement Pod.
type RecoveryTarget struct {
	Name string    `json:"name" protobuf:"bytes,1,opt,name=name"`
	UID  types.UID `json:"uid" protobuf:"bytes,2,opt,name=uid"`
}
