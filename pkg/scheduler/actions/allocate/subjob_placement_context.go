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

package allocate

import (
	"time"

	"k8s.io/klog/v2"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/metrics"
)

// subJobPlacementContext stores the allocate action's per-execution cache state.
// Its domain results belong only to the current Job candidate root.
type subJobPlacementContext struct {
	enabled       bool
	cache         *subJobPlacementCache
	buildingClass *subJobPlacementClassCache
	metrics       *placementMetricBuffer
	startedAt     time.Time
}

func (placement *subJobPlacementContext) startSession() {
	placement.finishRoot()
	placement.metrics = nil
	placement.startedAt = time.Time{}
	if placement.enabled {
		placement.metrics = newPlacementMetricBuffer()
		placement.startedAt = time.Now()
	}
}

func (placement *subJobPlacementContext) finishSession() {
	placement.finishRoot()
	if placement.metrics != nil {
		placement.metrics.flush()
		metrics.ObserveSubJobPlacementDuration("allocate_session", time.Since(placement.startedAt))
		placement.metrics = nil
	}
	placement.startedAt = time.Time{}
}

func (alloc *Action) startPlacementRoot(job *api.JobInfo, root *api.HyperNodeInfo) {
	alloc.placement.finishRoot()
	if !alloc.placement.enabled {
		return
	}
	// Plugins using HyperNode placement hooks must honor the cache's key and
	// invalidation contract. Admission depends on workload state, not plugin names.
	if reason := alloc.placementCacheJobBypassReason(job, root); reason != "" {
		alloc.recordSubJobCacheDecision("bypass", reason)
		return
	}
	alloc.placement.cache = newSubJobPlacementCache(root.Name)
	alloc.recordSubJobCacheDecision("admit", "root")
}

func (placement *subJobPlacementContext) finishRoot() {
	placement.cache = nil
	placement.buildingClass = nil
}

func (placement *subJobPlacementContext) markDirty(ssn *framework.Session, stmt *framework.Statement) {
	if placement.cache != nil {
		// Allocate and Pipeline both change node-local resources.
		placement.cache.markDirty(ssn, stmt)
	}
}

func (placement *subJobPlacementContext) initializeClass(ssn *framework.Session, subJob *api.SubJobInfo, gradients [][]*api.HyperNodeInfo) {
	if placement.buildingClass == nil || len(gradients) == 0 {
		return
	}
	if err := placement.buildingClass.initialize(ssn, subJob, gradients, placement.metrics); err != nil {
		klog.V(4).InfoS("Skip SubJob placement cache class", "subJob", subJob.UID, "error", err)
		placement.buildingClass.valid = false
	}
}

func (placement *subJobPlacementContext) markFit(gradient int, name string) {
	if placement.buildingClass != nil {
		placement.buildingClass.markFit(gradient, name)
	}
}
