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
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"sort"
	"time"

	"github.com/google/btree"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	schedulingv1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/metrics"
	tasktopology "volcano.sh/volcano/pkg/scheduler/plugins/task-topology"
	"volcano.sh/volcano/pkg/scheduler/util"
)

const (
	maxSubJobPlacementClasses    = 32
	maxSubJobPlacementDomains    = 4096
	partitionTaskIndexAnnotation = "volcano.sh/task-index"
)

type subJobPlacementKey string

type subJobPlacementStatus uint8

const (
	placementUnknown subJobPlacementStatus = iota
	placementReusableFit
)

type hyperNodePlacementCacheEntry struct {
	resourceFit bool
	status      subJobPlacementStatus
	baseScore   float64
}

// A score bucket keeps historical successes separately so a large same-score
// set does not need to be enumerated on every subsequent SubJob.
type placementScoreBucket struct {
	fit      []string
	fitIndex map[string]int
	unknown  sets.Set[string]
}

func newPlacementScoreBucket() *placementScoreBucket {
	return &placementScoreBucket{fitIndex: make(map[string]int), unknown: sets.New[string]()}
}

func (bucket *placementScoreBucket) addFit(name string) {
	bucket.fitIndex[name] = len(bucket.fit)
	bucket.fit = append(bucket.fit, name)
}

func (bucket *placementScoreBucket) removeFit(name string) {
	index, found := bucket.fitIndex[name]
	if !found {
		return
	}
	last := len(bucket.fit) - 1
	bucket.fit[index] = bucket.fit[last]
	bucket.fitIndex[bucket.fit[index]] = index
	bucket.fit = bucket.fit[:last]
	delete(bucket.fitIndex, name)
}

type subJobGradientCache struct {
	entries      map[string]*hyperNodePlacementCacheEntry
	scoreBuckets map[float64]*placementScoreBucket
	scores       *btree.BTreeG[float64]
}

func newSubJobGradientCache() *subJobGradientCache {
	return &subJobGradientCache{
		entries:      make(map[string]*hyperNodePlacementCacheEntry),
		scoreBuckets: make(map[float64]*placementScoreBucket),
		scores:       btree.NewOrderedG[float64](8),
	}
}

func (gradient *subJobGradientCache) removeScore(name string, score float64) {
	bucket := gradient.scoreBuckets[score]
	if bucket == nil {
		return
	}
	if gradient.entries[name].status == placementReusableFit {
		bucket.removeFit(name)
	} else {
		bucket.unknown.Delete(name)
	}
	if len(bucket.fit) == 0 && bucket.unknown.Len() == 0 {
		delete(gradient.scoreBuckets, score)
		gradient.scores.Delete(score)
	}
}

func (gradient *subJobGradientCache) insertScore(name string, score float64) {
	bucket := gradient.scoreBuckets[score]
	if bucket == nil {
		bucket = newPlacementScoreBucket()
		gradient.scoreBuckets[score] = bucket
		gradient.scores.ReplaceOrInsert(score)
	}
	if gradient.entries[name].status == placementReusableFit {
		bucket.addFit(name)
	} else {
		bucket.unknown.Insert(name)
	}
}

type subJobPlacementClassCache struct {
	gradients []*subJobGradientCache
	dirty     sets.Set[string]
	minRes    *api.Resource
	valid     bool
}

type subJobPlacementCache struct {
	jobID             api.JobID
	rootHyperNodeName string
	classes           map[subJobPlacementKey]*subJobPlacementClassCache
}

func newSubJobPlacementCache(jobID api.JobID, root string) *subJobPlacementCache {
	return &subJobPlacementCache{
		jobID: jobID, rootHyperNodeName: root,
		classes: make(map[subJobPlacementKey]*subJobPlacementClassCache),
	}
}

// placementCacheJobEligible checks declarations on the admitted Pod objects,
// including mutations made by admission webhooks. System-default soft spread
// does not appear in Pod.Spec and remains in the real NodeOrder trial.
func (alloc *Action) placementCacheJobEligible(job *api.JobInfo, root *api.HyperNodeInfo) bool {
	if job == nil || root == nil || alloc.session.RejectionTrackingEnabled() || len(job.Skip.Tasks) > 0 {
		return false
	}
	if queue := alloc.session.Queues[job.Queue]; queue != nil && queue.Queue != nil && queue.Queue.Annotations[schedulingv1.NodeGroupResourceLimitsAnnotationKey] != "" {
		return false
	}
	if job.PodGroup != nil {
		annotations := job.PodGroup.Annotations
		if annotations[tasktopology.JobAffinityAnnotations] != "" || annotations[tasktopology.JobAntiAffinityAnnotations] != "" || annotations[tasktopology.TaskOrderAnnotations] != "" {
			return false
		}
	}
	for _, task := range job.Tasks {
		if task == nil || task.Pod == nil || task.SchGated || len(task.ResourceClaimKeys) > 0 || len(task.DRAResreq) > 0 {
			return false
		}
		pod := task.Pod
		if len(pod.Spec.ResourceClaims) > 0 {
			return false
		}
		if len(pod.Spec.TopologySpreadConstraints) > 0 {
			return false
		}
		if affinity := pod.Spec.Affinity; affinity != nil {
			if affinity.PodAffinity != nil && (len(affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution) > 0 || len(affinity.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution) > 0) {
				return false
			}
			if affinity.PodAntiAffinity != nil && (len(affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution) > 0 || len(affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution) > 0) {
				return false
			}
		}
		for _, volume := range pod.Spec.Volumes {
			if volume.PersistentVolumeClaim != nil || volume.CSI != nil || volume.Ephemeral != nil {
				return false
			}
		}
	}
	// A releasing or pipelined task can allow a placement through FutureIdle.
	// The first version only reuses trials against currently idle resources.
	for _, node := range alloc.session.RealNodesList[root.Name] {
		if node == nil || !node.Idle.Equal(node.FutureIdle(), api.Zero) {
			return false
		}
	}
	return true
}

func (alloc *Action) placementCachePluginsEligible() bool {
	// These are the built-in gradient/order implementations whose per-domain
	// score and gradient inputs are covered by the class key and domain refresh.
	// Other plugins may read ignored Pod identity or candidate-set state.
	for _, tier := range alloc.session.Tiers {
		for _, plugin := range tier.Plugins {
			if plugin.Name == "extender" {
				return false
			}
			if !ptr.Deref(plugin.EnabledHyperNodeGradient, false) && !ptr.Deref(plugin.EnabledHyperNodeOrder, false) {
				continue
			}
			if plugin.Name != "network-topology-aware" && plugin.Name != "group-topology-affinity" {
				return false
			}
		}
	}
	return true
}

type placementTaskKey struct {
	Namespace   string
	Role        string
	Priority    int32
	Revocable   string
	Preemptable bool
	VolumeReady bool
	Resreq      *api.Resource
	InitResreq  *api.Resource
	Spec        corev1.PodSpec
	Annotations map[string]string
}

func (alloc *Action) placementKey(subJob *api.SubJobInfo, worksheet *SubJobWorksheet) (subJobPlacementKey, bool) {
	if subJob == nil || worksheet == nil || worksheet.tasks == nil || subJob.NominatedHyperNode != "" || subJob.AllocatedHyperNode != "" {
		return "", false
	}
	hard, _ := subJob.IsHardTopologyMode()
	if !hard || len(subJob.Tasks) == 0 || int(subJob.MinAvailable) != len(subJob.Tasks) || worksheet.tasks.Len() != len(subJob.Tasks) {
		return "", false
	}
	key := struct {
		MinAvailable int32
		Topology     any
		Tasks        []placementTaskKey
	}{MinAvailable: subJob.MinAvailable, Topology: subJob.NetworkTopology}
	preview := worksheet.tasks.Clone()
	for !preview.Empty() {
		task := preview.Pop().(*api.TaskInfo)
		if task == nil || task.Pod == nil || task.Status != api.Pending || task.NodeName != "" || task.Pod.Spec.NodeName != "" || task.Pod.Status.NominatedNodeName != "" || task.BestEffort || task.SchGated || len(task.DRAResreq) > 0 || len(task.ResourceClaimKeys) > 0 || task.InitResreq == nil || task.Resreq == nil {
			return "", false
		}
		annotations := make(map[string]string, len(task.Pod.Annotations)+len(task.PodAnnotations))
		for name, value := range task.Pod.Annotations {
			if name != partitionTaskIndexAnnotation {
				annotations[name] = value
			}
		}
		for name, value := range task.PodAnnotations {
			if name != partitionTaskIndexAnnotation {
				annotations[name] = value
			}
		}
		key.Tasks = append(key.Tasks, placementTaskKey{
			Namespace: task.Namespace, Role: task.TaskRole, Priority: task.Priority,
			Revocable: task.RevocableZone, Preemptable: task.Preemptable,
			VolumeReady: task.VolumeReady, Resreq: task.Resreq, InitResreq: task.InitResreq,
			Spec: task.Pod.Spec, Annotations: annotations,
		})
	}
	encoded, err := json.Marshal(key)
	if err != nil {
		return "", false
	}
	return subJobPlacementKey(encoded), true
}

func (class *subJobPlacementClassCache) initialize(ssn *framework.Session, subJob *api.SubJobInfo, gradients [][]*api.HyperNodeInfo) error {
	class.minRes = subJob.GetMinResources()
	class.dirty = sets.New[string]()
	class.gradients = make([]*subJobGradientCache, 0, len(gradients))
	domainCount := 0
	scoredDomains := 0
	defer func() { metrics.RecordSubJobPlacementDomainWork("domain_score", "cache", scoredDomains) }()
	for _, hyperNodes := range gradients {
		domainCount += len(hyperNodes)
		if domainCount > maxSubJobPlacementDomains {
			return fmt.Errorf("placement cache domain limit exceeded")
		}
		gradient := newSubJobGradientCache()
		groups := make(map[string][]*api.NodeInfo, len(hyperNodes))
		for _, hyperNode := range hyperNodes {
			gradient.entries[hyperNode.Name] = &hyperNodePlacementCacheEntry{resourceFit: true}
			groups[hyperNode.Name] = ssn.RealNodesList[hyperNode.Name]
		}
		if len(groups) > 0 {
			// NTA adds a candidate-set tie breaker based on tasks already placed
			// from this SubJob. Complete Pending groups have none, so its score
			// is zero in both batch initialization and later single-domain refresh.
			scores, err := util.PrioritizeHyperNodes(groups, subJob, ssn.HyperNodeOrderMapFn)
			scoredDomains += len(groups)
			if err != nil {
				return err
			}
			for score, names := range scores {
				if math.IsNaN(score) || math.IsInf(score, 0) {
					return fmt.Errorf("non-finite HyperNode score")
				}
				for _, name := range names {
					gradient.entries[name].baseScore = score
					gradient.insertScore(name, score)
				}
			}
		}
		class.gradients = append(class.gradients, gradient)
	}
	class.valid = true
	return nil
}

func (class *subJobPlacementClassCache) markFit(gradientIndex int, name string) {
	if class.valid && gradientIndex < len(class.gradients) {
		gradient := class.gradients[gradientIndex]
		if entry := gradient.entries[name]; entry != nil && entry.resourceFit && entry.status == placementUnknown {
			bucket := gradient.scoreBuckets[entry.baseScore]
			bucket.unknown.Delete(name)
			bucket.addFit(name)
			entry.status = placementReusableFit
		}
	}
}

func (cache *subJobPlacementCache) markDirty(ssn *framework.Session, stmt *framework.Statement) {
	for _, node := range stmt.TouchedNodeNames() {
		for _, domain := range ssn.HyperNodeIndex().DomainsForNode(node) {
			for _, class := range cache.classes {
				class.dirty.Insert(domain)
			}
		}
	}
}

func (class *subJobPlacementClassCache) refresh(ssn *framework.Session, subJob *api.SubJobInfo) error {
	refreshedDomains, scoredDomains := 0, 0
	defer func() {
		metrics.RecordSubJobPlacementDomainWork("domain_refresh", "cache", refreshedDomains)
		metrics.RecordSubJobPlacementDomainWork("domain_score", "cache", scoredDomains)
	}()
	for name := range class.dirty {
		for _, gradient := range class.gradients {
			entry := gradient.entries[name]
			if entry == nil {
				continue
			}
			refreshedDomains++
			if entry.resourceFit {
				gradient.removeScore(name, entry.baseScore)
			}
			entry.resourceFit = class.minRes == nil || hyperNodeSatisfiesMinResource(ssn, name, class.minRes)
			entry.status = placementUnknown
			if !entry.resourceFit {
				continue
			}
			scores, err := util.PrioritizeHyperNodes(map[string][]*api.NodeInfo{name: ssn.RealNodesList[name]}, subJob, ssn.HyperNodeOrderMapFn)
			scoredDomains++
			if err != nil {
				return fmt.Errorf("refresh HyperNode %s score: %w", name, err)
			}
			if len(scores) != 1 {
				return fmt.Errorf("refresh HyperNode %s returned %d scores", name, len(scores))
			}
			for score := range scores {
				if math.IsNaN(score) || math.IsInf(score, 0) {
					return fmt.Errorf("non-finite HyperNode score")
				}
				entry.baseScore = score
				gradient.insertScore(name, score)
			}
		}
	}
	class.dirty = sets.New[string]()
	return nil
}

// sortedPlacementCandidates stabilizes only the enumeration within a score
// bucket. Selection among equal-score candidates remains the original random choice.
func sortedPlacementCandidates(names sets.Set[string]) []string {
	result := sets.List(names)
	sort.Strings(result)
	return result
}

func (alloc *Action) allocateForSubJob(subJob *api.SubJobInfo, worksheet *SubJobWorksheet, root *api.HyperNodeInfo, fitErrorBaseline string) (*framework.Statement, float64) {
	started := time.Now()
	defer func() { metrics.ObserveSubJobPlacementDuration("subjob_cache_dispatch", time.Since(started)) }()
	cache := alloc.placementCache
	if cache == nil || root == nil || cache.rootHyperNodeName != root.Name {
		return alloc.allocateForSubJobOriginal(subJob, worksheet, root, fitErrorBaseline)
	}
	key, eligible := alloc.placementKey(subJob, worksheet)
	if !eligible {
		metrics.RecordSubJobPlacementCacheDecision("bypass", "subjob_state_or_key")
		return alloc.allocateForSubJobOriginal(subJob, worksheet, root, fitErrorBaseline)
	}
	class := cache.classes[key]
	if class == nil {
		if len(cache.classes) >= maxSubJobPlacementClasses {
			metrics.RecordSubJobPlacementCacheDecision("bypass", "class_limit")
			return alloc.allocateForSubJobOriginal(subJob, worksheet, root, fitErrorBaseline)
		}
		class = &subJobPlacementClassCache{}
		alloc.buildingPlacementClass = class
		stmt, score := alloc.allocateForSubJobOriginal(subJob, worksheet, root, fitErrorBaseline)
		alloc.buildingPlacementClass = nil
		if stmt != nil && class.valid && alloc.fatalErr == nil {
			cache.classes[key] = class
			metrics.RecordSubJobPlacementDomainWork("class_build", "cache", 1)
			metrics.RecordSubJobPlacementCacheDecision("build", "class")
		}
		return stmt, score
	}
	if err := class.refresh(alloc.session, subJob); err != nil {
		metrics.RecordSubJobPlacementCacheDecision("fallback", "refresh_error")
		alloc.disablePlacementCacheRoot(cache)
		return alloc.allocateForSubJobOriginal(subJob, worksheet, root, fitErrorBaseline)
	}
	metrics.RecordSubJobPlacementDomainWork("class_lookup", "cache", 1)
	stmt, score, handled := alloc.placeSubJobFromCache(cache, class, subJob, worksheet, root)
	if handled {
		return stmt, score
	}
	return alloc.allocateForSubJobOriginal(subJob, worksheet, root, fitErrorBaseline)
}

func (alloc *Action) disablePlacementCacheRoot(cache *subJobPlacementCache) {
	if alloc.cacheDisabledRoots == nil {
		alloc.cacheDisabledRoots = make(map[api.JobID]sets.Set[string])
	}
	if alloc.cacheDisabledRoots[cache.jobID] == nil {
		alloc.cacheDisabledRoots[cache.jobID] = sets.New[string]()
	}
	alloc.cacheDisabledRoots[cache.jobID].Insert(cache.rootHyperNodeName)
	alloc.placementCache = nil
	metrics.RecordSubJobPlacementDomainWork("cache_disable", "cache", 1)
}

type placementTrial struct {
	statement *framework.Statement
	worksheet *SubJobWorksheet
}

// placeSubJobFromCache only skips trials for historical successful candidates.
// All unknown candidates at a score level are tried before a winner is picked.
// A historical winner is tried with the current Pods before it is returned.
func (alloc *Action) placeSubJobFromCache(cache *subJobPlacementCache, class *subJobPlacementClassCache, subJob *api.SubJobInfo, worksheet *SubJobWorksheet, root *api.HyperNodeInfo) (*framework.Statement, float64, bool) {
	historicalFits, domainTrials := 0, 0
	defer func() {
		metrics.RecordSubJobPlacementDomainWork("historical_fit", "cache", historicalFits)
		metrics.RecordSubJobPlacementDomainWork("domain_trial", "cache", domainTrials)
	}()
	ssn := alloc.session
	job := ssn.Jobs[subJob.Job]
	fitErrorsBefore := job.NodesFitErrors
	jobFitErrorBefore := job.JobFitErrors
	job.NodesFitErrors = make(map[api.TaskID]*api.FitErrors, len(fitErrorsBefore))
	for taskID, fitError := range fitErrorsBefore {
		job.NodesFitErrors[taskID] = fitError
	}
	defer func() {
		job.NodesFitErrors = fitErrorsBefore
		job.JobFitErrors = jobFitErrorBefore
	}()

	for _, gradient := range class.gradients {
		var winner *placementTrial
		var winnerName string
		var winnerScore float64
		gradient.scores.Descend(func(score float64) bool {
			bucket := gradient.scoreBuckets[score]
			historicalFits += len(bucket.fit)
			var successfulUnknown []string
			trials := make(map[string]*placementTrial)
			for _, name := range sortedPlacementCandidates(bucket.unknown) {
				trialWorksheet := worksheet.Clone()
				placementBefore := captureHyperNodePlacement(job, subJob)
				domainTrials++
				stmt := alloc.allocateResourcesForTasks(subJob, trialWorksheet.tasks, name)
				if stmt != nil && len(stmt.Operations()) > 0 {
					trials[name] = &placementTrial{statement: framework.SaveOperations(stmt), worksheet: trialWorksheet}
					if err := stmt.DiscardWithError(); err != nil {
						alloc.stopAfterTrialError(err)
					}
					if alloc.fatalErr == nil {
						successfulUnknown = append(successfulUnknown, name)
					}
				}
				restoreHyperNodePlacement(job, subJob, placementBefore)
				if alloc.fatalErr != nil {
					return false
				}
			}
			candidateCount := len(bucket.fit) + len(successfulUnknown)
			if candidateCount == 0 {
				return true
			}
			selection := rand.Intn(candidateCount)
			if selection < len(bucket.fit) {
				winnerName = bucket.fit[selection]
			} else {
				winnerName = successfulUnknown[selection-len(bucket.fit)]
			}
			winnerScore = score
			winner = trials[winnerName]
			return false
		})
		if alloc.fatalErr != nil {
			return nil, 0, true
		}
		if winnerName == "" {
			continue
		}
		var stmt *framework.Statement
		if winner == nil {
			trialWorksheet := worksheet.Clone()
			metrics.RecordSubJobPlacementDomainWork("winner_trial", "cache", 1)
			stmt = alloc.allocateResourcesForTasks(subJob, trialWorksheet.tasks, winnerName)
			if alloc.fatalErr != nil {
				return nil, 0, true
			}
			if stmt == nil || len(stmt.Operations()) == 0 {
				metrics.RecordSubJobPlacementDomainWork("winner_retry", "cache", 1)
				metrics.RecordSubJobPlacementCacheDecision("fallback", "winner_retry_failed")
				alloc.disablePlacementCacheRoot(cache)
				return nil, 0, false
			}
			winner = &placementTrial{worksheet: trialWorksheet}
		} else {
			stmt = framework.NewStatement(ssn)
			if err := stmt.RecoverOperations(winner.statement); err != nil {
				alloc.stopAfterTrialError(err)
				return nil, 0, true
			}
		}
		newAllocatedHyperNode := ssn.HyperNodes.GetLCAHyperNode(subJob.AllocatedHyperNode, winnerName)
		subJob.AllocatedHyperNode = newAllocatedHyperNode
		updateJobAllocatedHyperNodeFromSubJob(ssn, job, subJob, newAllocatedHyperNode)
		worksheet.ShallowCopyFrom(winner.worksheet)
		alloc.recorder.SaveSubJobDecision(subJob.Job, root.Name, subJob.UID, newAllocatedHyperNode)
		metrics.RecordSubJobPlacementDomainWork("cache_hit", "cache", 1)
		metrics.RecordSubJobPlacementCacheDecision("hit", "winner_succeeded")
		return stmt, winnerScore, true
	}
	// The original path owns complete failure diagnostics.
	metrics.RecordSubJobPlacementCacheDecision("fallback", "no_candidate")
	return nil, 0, false
}
