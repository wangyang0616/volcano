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

package recovery

import (
	"context"
	"errors"
	"fmt"
	"time"

	v1 "k8s.io/api/core/v1"

	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
)

// ErrNotificationPending indicates a confirmed unsuccessful notification.
// Unknown writes and invalid ownership must be rechecked, even at the deadline.
var ErrNotificationPending = errors.New("recovery notification not committed")

// Provider is optional for Job plugins. Only the Job worker chooses and commits actions.
type Provider interface {
	Validate(*batch.Job, Plan) error
	// VerifyPod checks the final plugin output and the identity of live members.
	VerifyPod(*batch.Job, *v1.Pod) error
	// TrainingContainer identifies the trainer in a multi-container Pod.
	// An empty name uses Pod-level failure and running signals.
	TrainingContainer(*v1.Pod) string
	// CanReplace checks the entire replacement against the current group.
	CanReplace(members map[string]*v1.Pod, targets []*v1.Pod) bool
	// Fault returns the occurrence time, zero for no match, or an error
	// for inconclusive evidence. Never infer a fault from an error.
	Fault(*v1.Pod, time.Time) (time.Time, error)
	// VerifyAllocation checks the current allocation, independently of historical faults.
	VerifyAllocation(*v1.Pod) error
	// Initialize runs before initial creation and after the old group has exited.
	Initialize(context.Context, *batch.Job) error
	// Notify must be idempotent for the current action.
	Notify(context.Context, *batch.Job) error
	// Cleanup releases provider objects after the terminal group's writers exit.
	Cleanup(context.Context, *batch.Job) error
}

const ActionAnnotation = "volcano.sh/recovery-action"

func ActionKey(job *batch.Job) string {
	return fmt.Sprintf("%s/%d/%d", job.UID, job.Status.Version, job.Status.RetryCount)
}
