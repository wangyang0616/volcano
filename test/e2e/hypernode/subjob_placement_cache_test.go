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

package hypernode

import (
	"context"
	"fmt"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	batchv1alpha1 "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	topologyv1alpha1 "volcano.sh/apis/pkg/apis/topology/v1alpha1"
	e2eutil "volcano.sh/volcano/test/e2e/util"
)

const subJobCacheDecisionMetric = "volcano_subjob_placement_cache_decisions_total"

var _ = Describe("SubJob placement cache", Label("subjob-placement-cache"), func() {
	var testCtx *e2eutil.TestContext

	BeforeEach(func() {
		// The regular HyperNode suite uses the default-disabled scheduler config.
		if os.Getenv("HYPERNODE_E2E_PROFILE") != "subjob-cache" {
			Skip("requires the dedicated cache-enabled scheduler profile")
		}
		testCtx = e2eutil.InitTestContext(e2eutil.Options{NodesNumLimit: 8})
		setupSubJobCacheTopology(testCtx)
	})

	AfterEach(func() {
		if testCtx != nil {
			e2eutil.CleanupTestContext(testCtx)
			testCtx = nil
		}
	})

	It("reuses a placement class across controller-created partitions", func() {
		buildBefore := subJobCacheDecisionValue(testCtx, "build", "class")
		hitBefore := subJobCacheDecisionValue(testCtx, "hit", "winner_succeeded")

		job := e2eutil.CreateJob(testCtx, subJobCacheJobSpec("cache-fit", 8, 4, nil))
		Expect(e2eutil.WaitJobReady(testCtx, job)).To(Succeed())
		expectSubJobCacheTopology(testCtx, job, 4)

		expectSubJobCacheDecisionIncrease(testCtx, "build", "class", buildBefore)
		expectSubJobCacheDecisionIncrease(testCtx, "hit", "winner_succeeded", hitBefore)
	})

	It("uses the original path for Pod anti-affinity", func() {
		bypassBefore := subJobCacheDecisionValue(testCtx, "bypass", "job_policy_or_state")
		hitBefore := subJobCacheDecisionValue(testCtx, "hit", "winner_succeeded")
		affinity := &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
				Weight: 1,
				PodAffinityTerm: corev1.PodAffinityTerm{
					LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"cache-e2e": "worker"}},
					TopologyKey:   corev1.LabelHostname,
				},
			}},
		}}

		job := e2eutil.CreateJob(testCtx, subJobCacheJobSpec("cache-bypass", 4, 2, affinity))
		Expect(e2eutil.WaitJobReady(testCtx, job)).To(Succeed())
		expectSubJobCacheTopology(testCtx, job, 2)
		expectSubJobCacheDecisionIncrease(testCtx, "bypass", "job_policy_or_state", bypassBefore)
		Expect(subJobCacheDecisionValue(testCtx, "hit", "winner_succeeded")).To(Equal(hitBefore))
	})
})

func setupSubJobCacheTopology(testCtx *e2eutil.TestContext) {
	// Four two-node racks, two spines, and one root mirror the production
	// hierarchy while keeping the pull-request E2E suite small.
	type domain struct {
		name     string
		tier     int
		members  []string
		memberTy topologyv1alpha1.MemberType
	}
	domains := []domain{
		{name: "cache-rack-0", tier: 1, members: []string{"kwok-node-0", "kwok-node-1"}, memberTy: topologyv1alpha1.MemberTypeNode},
		{name: "cache-rack-1", tier: 1, members: []string{"kwok-node-2", "kwok-node-3"}, memberTy: topologyv1alpha1.MemberTypeNode},
		{name: "cache-rack-2", tier: 1, members: []string{"kwok-node-4", "kwok-node-5"}, memberTy: topologyv1alpha1.MemberTypeNode},
		{name: "cache-rack-3", tier: 1, members: []string{"kwok-node-6", "kwok-node-7"}, memberTy: topologyv1alpha1.MemberTypeNode},
		{name: "cache-spine-0", tier: 2, members: []string{"cache-rack-0", "cache-rack-1"}, memberTy: topologyv1alpha1.MemberTypeHyperNode},
		{name: "cache-spine-1", tier: 2, members: []string{"cache-rack-2", "cache-rack-3"}, memberTy: topologyv1alpha1.MemberTypeHyperNode},
		{name: "cache-root", tier: 3, members: []string{"cache-spine-0", "cache-spine-1"}, memberTy: topologyv1alpha1.MemberTypeHyperNode},
	}
	for _, d := range domains {
		members := make([]topologyv1alpha1.MemberSpec, 0, len(d.members))
		for _, name := range d.members {
			members = append(members, topologyv1alpha1.MemberSpec{
				Type: d.memberTy,
				Selector: topologyv1alpha1.MemberSelector{
					ExactMatch: &topologyv1alpha1.ExactMatch{Name: name},
				},
			})
		}
		Expect(e2eutil.SetupHyperNode(testCtx, &topologyv1alpha1.HyperNode{
			ObjectMeta: metav1.ObjectMeta{Name: d.name},
			Spec:       topologyv1alpha1.HyperNodeSpec{Tier: d.tier, Members: members},
		})).To(Succeed())
	}
}

func subJobCacheJobSpec(name string, replicas, partitions int32, affinity *corev1.Affinity) *e2eutil.JobSpec {
	return &e2eutil.JobSpec{
		Name: name,
		Min:  replicas,
		NetworkTopology: &batchv1alpha1.NetworkTopologySpec{
			Mode:               batchv1alpha1.HardNetworkTopologyMode,
			HighestTierAllowed: ptr.To(3),
		},
		Tasks: []e2eutil.TaskSpec{{
			Name:     "worker",
			Img:      e2eutil.DefaultBusyBoxImage,
			Command:  "sleep 300",
			Rep:      replicas,
			Min:      replicas,
			Req:      corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("7"), corev1.ResourceMemory: resource.MustParse("1Gi")},
			Labels:   map[string]string{"cache-e2e": "worker"},
			Affinity: affinity,
			Tolerations: []corev1.Toleration{{
				Key: "kwok.x-k8s.io/node", Operator: corev1.TolerationOpEqual,
				Value: "fake", Effect: corev1.TaintEffectNoSchedule,
			}},
			PartitionPolicy: &batchv1alpha1.PartitionPolicySpec{
				TotalPartitions: partitions,
				PartitionSize:   2,
				MinPartitions:   partitions,
				NetworkTopology: &batchv1alpha1.NetworkTopologySpec{
					Mode:               batchv1alpha1.HardNetworkTopologyMode,
					HighestTierAllowed: ptr.To(2),
				},
			},
		}},
	}
}

func expectSubJobCacheTopology(testCtx *e2eutil.TestContext, job *batchv1alpha1.Job, partitions int) {
	pods := e2eutil.GetTasksOfJob(testCtx, job)
	Expect(pods).To(HaveLen(partitions * 2))
	byPartition := make(map[string][]*corev1.Pod, partitions)
	for _, pod := range pods {
		Expect(pod.Spec.NodeName).NotTo(BeEmpty())
		partition := pod.Labels[batchv1alpha1.TaskPartitionID]
		Expect(partition).NotTo(BeEmpty())
		byPartition[partition] = append(byPartition[partition], pod)
	}
	Expect(byPartition).To(HaveLen(partitions))
	for partition, group := range byPartition {
		Expect(group).To(HaveLen(2), "partition %s", partition)
		firstSpine := subJobCacheSpineForNode(group[0].Spec.NodeName)
		Expect(firstSpine).NotTo(BeEmpty(), "partition %s", partition)
		Expect(subJobCacheSpineForNode(group[1].Spec.NodeName)).To(Equal(firstSpine), "partition %s", partition)
	}
}

func subJobCacheSpineForNode(node string) string {
	for i := 0; i < 8; i++ {
		if node == fmt.Sprintf("kwok-node-%d", i) {
			if i < 4 {
				return "cache-spine-0"
			}
			return "cache-spine-1"
		}
	}
	return ""
}

func subJobCacheDecisionValue(testCtx *e2eutil.TestContext, result, reason string) float64 {
	value, err := e2eutil.SchedulerCounterValue(context.TODO(), testCtx.Kubeclient,
		subJobCacheDecisionMetric, map[string]string{"result": result, "reason": reason})
	Expect(err).NotTo(HaveOccurred())
	return value
}

func expectSubJobCacheDecisionIncrease(testCtx *e2eutil.TestContext, result, reason string, baseline float64) {
	Expect(e2eutil.WaitSchedulerCounterIncrease(context.TODO(), testCtx.Kubeclient,
		subJobCacheDecisionMetric, map[string]string{"result": result, "reason": reason},
		baseline, 2*time.Minute)).To(Succeed())
}
