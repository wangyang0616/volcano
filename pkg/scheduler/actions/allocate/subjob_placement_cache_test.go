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
	"fmt"
	"sort"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	networktopologyaware "volcano.sh/volcano/pkg/scheduler/plugins/network-topology-aware"
	tasktopology "volcano.sh/volcano/pkg/scheduler/plugins/task-topology"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func newSubJobCacheTestSession(t *testing.T) (*framework.Session, *api.JobInfo, *Action, *JobWorksheet) {
	t.Helper()
	sc, tiers := newPlacementAllocationCache(t, 2, 0)
	t.Cleanup(func() { cache.ShutdownMockSchedulerCache(sc) })
	for i := 0; i < 2; i++ {
		node := util.BuildNode(fmt.Sprintf("node-%d", i), api.BuildResourceList("2", "4Gi", api.ScalarResource{Name: "pods", Value: "20"}), nil)
		require.NoError(t, sc.AddOrUpdateNode(node))
	}
	pg := util.BuildPodGroup("peer", "ns", "q", 4, nil, schedulingv1beta1.PodGroupInqueue)
	pg.Spec.NetworkTopology = &schedulingv1beta1.NetworkTopologySpec{
		Mode: schedulingv1beta1.HardNetworkTopologyMode, HighestTierAllowed: ptr.To(2),
	}
	pg.Spec.SubGroupPolicy = []schedulingv1beta1.SubGroupPolicySpec{{
		Name: "workers", MatchLabelKeys: []string{"partition"}, SubGroupSize: ptr.To(int32(2)),
		MinSubGroups: ptr.To(int32(2)), NetworkTopology: &schedulingv1beta1.NetworkTopologySpec{
			Mode: schedulingv1beta1.HardNetworkTopologyMode, HighestTierAllowed: ptr.To(1),
		},
	}}
	sc.AddPodGroupV1beta1(pg)
	for i := 0; i < 4; i++ {
		pod := util.BuildPod("ns", fmt.Sprintf("worker-%d", i), "", corev1.PodPending,
			api.BuildResourceList("1", "1Mi"), "peer",
			map[string]string{"partition": fmt.Sprintf("%d", i/2), "volcano.sh/task-index": fmt.Sprintf("%d", i)}, nil)
		pod.Annotations[partitionTaskIndexAnnotation] = fmt.Sprintf("%d", i)
		sc.AddPod(pod)
	}
	ready := &atomic.Bool{}
	ready.Store(true)
	sc.HyperNodesInfo = api.NewHyperNodesInfoWithCache(api.HyperNodeInfoMap{
		"domain-a": newPlacementTestHyperNode("domain-a", 1, ""),
		"domain-b": newPlacementTestHyperNode("domain-b", 1, ""),
	}, map[int]sets.Set[string]{1: sets.New("domain-a", "domain-b")}, map[string]sets.Set[string]{
		"domain-a": sets.New("node-0"), "domain-b": sets.New("node-1"),
	}, ready)
	framework.RegisterPluginBuilder(networktopologyaware.PluginName, networktopologyaware.New)
	tiers[0].Plugins = append(tiers[0].Plugins, conf.PluginOption{
		Name:                     networktopologyaware.PluginName,
		EnabledHyperNodeGradient: ptr.To(true), EnabledHyperNodeOrder: ptr.To(true),
	})
	ssn := framework.OpenSession(sc, tiers, nil)
	t.Cleanup(func() { framework.CloseSession(ssn) })
	job := ssn.Jobs["ns/peer"]
	require.NotNil(t, job)
	require.Len(t, job.SubJobs, 2)
	alloc := &Action{session: ssn, recorder: NewRecorder(), queueNodes: make(map[queueNodeCacheKey][]*api.NodeInfo)}
	worksheet := alloc.organizeJobWorksheet(job)
	require.Len(t, worksheet.subJobWorksheets, 2)
	return ssn, job, alloc, worksheet
}

func TestSubJobPlacementCacheReusesOtherGroupWithoutGradientSearch(t *testing.T) {
	ssn, job, alloc, worksheet := newSubJobCacheTestSession(t)
	root := ssn.HyperNodes[framework.ClusterTopHyperNode]
	require.NotNil(t, root)
	require.True(t, alloc.placementCacheJobEligible(job, root))
	require.True(t, alloc.placementCachePluginsEligible())
	ids := make([]api.SubJobID, 0, len(job.SubJobs))
	for id := range job.SubJobs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	first, second := job.SubJobs[ids[0]], job.SubJobs[ids[1]]
	firstWorksheet, secondWorksheet := worksheet.subJobWorksheets[ids[0]], worksheet.subJobWorksheets[ids[1]]
	firstKey, ok := alloc.placementKey(first, firstWorksheet)
	require.True(t, ok)
	secondKey, ok := alloc.placementKey(second, secondWorksheet)
	require.True(t, ok)
	require.Equal(t, firstKey, secondKey, "partition and task-index labels must not split a class")

	placementCache := newSubJobPlacementCache(job.UID, root.Name)
	alloc.placementCache = placementCache
	firstStmt, _ := alloc.allocateForSubJob(first, firstWorksheet, root, "")
	require.NotNil(t, firstStmt)
	require.Len(t, placementCache.classes, 1)
	placementCache.markDirty(ssn, firstStmt)

	// A cache hit must use the recorded gradient, while still trying the current
	// Pod on its selected node. Replacing the callback exposes an accidental rebuild.
	ssn.AddHyperNodeGradientForSubJobFn(networktopologyaware.PluginName, func(_ *api.SubJobInfo, _ *api.HyperNodeInfo, _ api.SearchPurpose) api.HyperNodeGradientResult {
		t.Fatal("cache hit rebuilt the SubJob gradient")
		return api.HyperNodeGradientResult{}
	})
	secondStmt, _ := alloc.allocateForSubJob(second, secondWorksheet, root, "")
	require.NotNil(t, secondStmt)
	require.Nil(t, alloc.fatalErr)
	require.NotEqual(t, first.AllocatedHyperNode, second.AllocatedHyperNode)
	require.NoError(t, secondStmt.DiscardWithError())
	require.NoError(t, firstStmt.DiscardWithError())
}

func TestSubJobPlacementCacheStopsAfterFirstSuccessfulUnknown(t *testing.T) {
	ssn, job, alloc, worksheet := newSubJobCacheTestSession(t)
	root := ssn.HyperNodes[framework.ClusterTopHyperNode]
	ids := make([]api.SubJobID, 0, len(job.SubJobs))
	for id := range job.SubJobs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	first, second := job.SubJobs[ids[0]], job.SubJobs[ids[1]]
	alloc.placementMetrics = newPlacementMetricBuffer()
	placementCache := newSubJobPlacementCache(job.UID, root.Name)
	alloc.placementCache = placementCache
	placementBefore := captureHyperNodePlacement(job, first)
	firstStmt, _ := alloc.allocateForSubJob(first, worksheet.subJobWorksheets[ids[0]], root, "")
	require.NotNil(t, firstStmt)
	placementCache.markDirty(ssn, firstStmt)
	require.NoError(t, firstStmt.DiscardWithError())
	restoreHyperNodePlacement(job, first, placementBefore)

	// Make both equal-score domains Unknown. Both can fit this group; the
	// cache should keep the first successful Statement instead of trying both.
	for _, class := range placementCache.classes {
		for _, gradient := range class.gradients {
			for name, entry := range gradient.entries {
				if entry.status == placementReusableFit {
					gradient.removeScore(name, entry.baseScore)
					entry.status = placementUnknown
					gradient.insertScore(name, entry.baseScore)
				}
			}
		}
	}
	secondStmt, _ := alloc.allocateForSubJob(second, worksheet.subJobWorksheets[ids[1]], root, "")
	require.NotNil(t, secondStmt)
	require.Equal(t, 1, alloc.placementMetrics.domainWork[placementDomainWorkMetric{operation: "domain_trial", path: "cache"}])
	require.NoError(t, secondStmt.DiscardWithError())
}

func TestSubJobPlacementCacheRejectsExplicitSpread(t *testing.T) {
	ssn, job, alloc, _ := newSubJobCacheTestSession(t)
	root := ssn.HyperNodes[framework.ClusterTopHyperNode]
	require.True(t, alloc.placementCacheJobEligible(job, root))
	for _, task := range job.Tasks {
		task.Pod.Spec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{
			MaxSkew: 1, TopologyKey: corev1.LabelHostname, WhenUnsatisfiable: corev1.ScheduleAnyway,
		}}
		break
	}
	require.False(t, alloc.placementCacheJobEligible(job, root))
}

func TestSubJobPlacementCacheRejectsCrossDomainPolicies(t *testing.T) {
	tests := []struct {
		name   string
		change func(*framework.Session, *api.JobInfo)
	}{
		{"pod affinity", func(_ *framework.Session, job *api.JobInfo) {
			for _, task := range job.Tasks {
				task.Pod.Spec.Affinity = &corev1.Affinity{PodAffinity: &corev1.PodAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{TopologyKey: corev1.LabelHostname}},
				}}
				break
			}
		}},
		{"resource claim", func(_ *framework.Session, job *api.JobInfo) {
			for _, task := range job.Tasks {
				task.Pod.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "device"}}
				break
			}
		}},
		{"queue nodegroup limit", func(ssn *framework.Session, job *api.JobInfo) {
			if ssn.Queues[job.Queue].Queue.Annotations == nil {
				ssn.Queues[job.Queue].Queue.Annotations = make(map[string]string)
			}
			ssn.Queues[job.Queue].Queue.Annotations[schedulingv1beta1.NodeGroupResourceLimitsAnnotationKey] = `{"group-a":{"cpu":"2"}}`
		}},
		{"task topology", func(_ *framework.Session, job *api.JobInfo) {
			if job.PodGroup.Annotations == nil {
				job.PodGroup.Annotations = make(map[string]string)
			}
			job.PodGroup.Annotations[tasktopology.JobAffinityAnnotations] = "worker,worker"
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ssn, job, alloc, _ := newSubJobCacheTestSession(t)
			root := ssn.HyperNodes[framework.ClusterTopHyperNode]
			require.True(t, alloc.placementCacheJobEligible(job, root))
			test.change(ssn, job)
			require.False(t, alloc.placementCacheJobEligible(job, root))
		})
	}
}

func TestSubJobPlacementCacheDisablesCurrentRootAfterWinnerRetryFails(t *testing.T) {
	ssn, job, alloc, worksheet := newSubJobCacheTestSession(t)
	root := ssn.HyperNodes[framework.ClusterTopHyperNode]
	ids := make([]api.SubJobID, 0, len(job.SubJobs))
	for id := range job.SubJobs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	first, second := job.SubJobs[ids[0]], job.SubJobs[ids[1]]
	placementCache := newSubJobPlacementCache(job.UID, root.Name)
	alloc.placementCache = placementCache
	firstStmt, _ := alloc.allocateForSubJob(first, worksheet.subJobWorksheets[ids[0]], root, "")
	require.NotNil(t, firstStmt)
	placementCache.markDirty(ssn, firstStmt)

	// The second group has different labels. A Pod-sensitive predicate rejects
	// the untouched historical-fit domain only for this group. The first
	// group's occupied domain cannot fit, so the retry must fail and fall back.
	rejectedNode := "node-0"
	if first.AllocatedHyperNode == "domain-a" {
		rejectedNode = "node-1"
	}
	ssn.Tiers[0].Plugins = append(ssn.Tiers[0].Plugins, conf.PluginOption{
		Name: "cache-test-filter", EnabledPredicate: ptr.To(true),
	})
	ssn.AddPredicateFn("cache-test-filter", func(task *api.TaskInfo, node *api.NodeInfo) error {
		if task.Pod.Labels["partition"] == "1" && node.Name == rejectedNode {
			return fmt.Errorf("second group is rejected on %s", node.Name)
		}
		return nil
	})
	secondStmt, _ := alloc.allocateForSubJob(second, worksheet.subJobWorksheets[ids[1]], root, "")
	require.Nil(t, secondStmt)
	require.Nil(t, alloc.fatalErr)
	require.Nil(t, alloc.placementCache)
	require.True(t, alloc.cacheDisabledRoots[job.UID].Has(root.Name))
	require.NoError(t, firstStmt.DiscardWithError())
}

func TestSubJobPlacementScoreBucketMovesAndRemovesHistoricalFit(t *testing.T) {
	gradient := newSubJobGradientCache()
	for _, name := range []string{"a", "b", "c"} {
		gradient.entries[name] = &hyperNodePlacementCacheEntry{resourceFit: true, baseScore: 10}
		gradient.insertScore(name, 10)
	}
	class := &subJobPlacementClassCache{valid: true, gradients: []*subJobGradientCache{gradient}}
	for _, name := range []string{"a", "b", "c"} {
		class.markFit(0, name)
	}
	require.ElementsMatch(t, []string{"a", "b", "c"}, gradient.scoreBuckets[10].fit)
	require.Empty(t, gradient.scoreBuckets[10].unknown)

	gradient.removeScore("b", 10)
	require.ElementsMatch(t, []string{"a", "c"}, gradient.scoreBuckets[10].fit)
	gradient.entries["b"].status = placementUnknown
	gradient.entries["b"].baseScore = 20
	gradient.insertScore("b", 20)
	require.Contains(t, gradient.scoreBuckets[20].unknown, "b")
	gradient.removeScore("a", 10)
	gradient.removeScore("c", 10)
	require.NotContains(t, gradient.scoreBuckets, float64(10))
	require.Equal(t, 1, gradient.scores.Len())
}

func TestPlacementScoreBucketRemoveUnknownKeepsIndex(t *testing.T) {
	bucket := newPlacementScoreBucket()
	for _, name := range []string{"a", "b", "c"} {
		bucket.addUnknown(name)
	}
	bucket.removeUnknown("b")
	require.ElementsMatch(t, []string{"a", "c"}, bucket.unknown)
	require.Equal(t, 1, bucket.unknownIndex["c"])
	bucket.removeUnknown("c")
	require.Equal(t, []string{"a"}, bucket.unknown)
	require.NotContains(t, bucket.unknownIndex, "b")
	require.NotContains(t, bucket.unknownIndex, "c")
}
