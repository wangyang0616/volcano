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

package job

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	scheduling "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/controllers/job/recovery"
)

// recoveryGroup is a single reconciliation's live snapshot, never persisted.
type recoveryGroup struct {
	job      *batch.Job
	pods     map[string]*v1.Pod
	plan     recovery.Plan
	provider recovery.Provider
	now      time.Time
	warned   bool // at most one attribution warning per Job snapshot
}

func (g *recoveryGroup) current(p *v1.Pod) bool {
	return p.Annotations[batch.JobVersion] == strconv.Itoa(int(g.job.Status.Version))
}

func (g *recoveryGroup) add(p *v1.Pod) error {
	t := &g.job.Spec.Tasks[0]
	i, err := strconv.Atoi(p.Annotations[batch.TaskIndex])
	if err != nil || i < 0 || i >= int(t.Replicas) || strconv.Itoa(i) != p.Annotations[batch.TaskIndex] ||
		p.Labels[batch.JobNameKey] != g.job.Name || p.Name != MakePodName(g.job.Name, t.Name, i) || p.UID == "" ||
		p.Annotations[batch.TaskSpecKey] != t.Name || p.Annotations[batch.JobNameKey] != g.job.Name ||
		p.Annotations[scheduling.KubeGroupNameAnnotationKey] != g.job.Name+"-"+string(g.job.UID) {
		return fmt.Errorf("inconsistent training identity on Pod %s", p.Name)
	}
	if g.plan.First == batch.RecoveryScopePartition {
		// Match createJobPod's logical partition, including on replacement Pods.
		want := strconv.Itoa(i / int(t.PartitionPolicy.PartitionSize))
		if p.Labels[batch.TaskPartitionID] != want || p.Labels[batch.TaskSpecKey] != t.Name {
			return fmt.Errorf("inconsistent partition identity on Pod %s: expected task %s partition %s", p.Name, t.Name, want)
		}
	}
	version, err := strconv.ParseInt(p.Annotations[batch.JobVersion], 10, 32)
	if err != nil || version < 0 || version > int64(g.job.Status.Version) || strconv.FormatInt(version, 10) != p.Annotations[batch.JobVersion] {
		return fmt.Errorf("invalid job version on %s", p.Name)
	}
	if err := g.provider.VerifyPod(g.job, p); err != nil {
		return err
	}
	g.pods[p.Name] = p
	return nil
}

// Expand only once, before committing the action. add verified each partition
// label against its logical index. Replays use the frozen member UIDs.
func (g *recoveryGroup) partitionTargets(sources []batch.RecoveryTarget) ([]batch.RecoveryTarget, error) {
	partitions := make(map[string]bool)
	for _, source := range sources {
		p := g.pods[source.Name]
		if p == nil || p.UID != source.UID {
			return nil, fmt.Errorf("unverified recovery source %s", source.Name)
		}
		partitions[p.Labels[batch.TaskPartitionID]] = true
	}
	var targets []batch.RecoveryTarget
	for _, p := range g.pods {
		if partitions[p.Labels[batch.TaskPartitionID]] {
			targets = append(targets, batch.RecoveryTarget{Name: p.Name, UID: p.UID})
		}
	}
	return targets, nil
}

func (cc *jobcontroller) recoveryPodGroup(ctx context.Context, job *batch.Job) (*scheduling.PodGroup, error) {
	pg, err := cc.vcClient.SchedulingV1beta1().PodGroups(job.Namespace).Get(ctx, cc.generateRelatedPodGroupName(job), metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if pg.UID == "" || !metav1.IsControlledBy(pg, job) {
		return nil, fmt.Errorf("unexpected PodGroup owner or UID for %s", pg.Name)
	}
	return pg, nil
}

func (cc *jobcontroller) saveRecovery(ctx context.Context, job *batch.Job) error {
	saved, err := cc.vcClient.BatchV1alpha1().Jobs(job.Namespace).UpdateStatus(ctx, job, metav1.UpdateOptions{})
	if err != nil {
		return err
	}
	if cc.recorder != nil {
		if active := saved.Status.Recovery; active != nil {
			cc.recorder.Eventf(saved, v1.EventTypeNormal, "RecoveryStarted", "Committed %s recovery at version %d, retry %d", active.Scope, saved.Status.Version, saved.Status.RetryCount)
		} else {
			cc.recorder.Eventf(saved, v1.EventTypeNormal, "RecoveryCompleted", "Members running at version %d, retry %d", saved.Status.Version, saved.Status.RetryCount)
		}
	}
	if cc.cache != nil {
		return cc.cache.Update(saved)
	}
	return nil
}

// A status CAS is the commit point. No Pod, PodGroup or notification is
// changed in this pass, including when the API response is lost.
func (cc *jobcontroller) commitRecovery(ctx context.Context, g *recoveryGroup, pg *scheduling.PodGroup, targets []batch.RecoveryTarget) error {
	job := g.job.DeepCopy()
	unlimited := job.Spec.MaxRetry == batch.UnlimitedRetries
	remaining := job.Spec.MaxRetry - 1 - job.Status.RetryCount
	if !unlimited && remaining <= 0 {
		return fmt.Errorf("RetryLimitReached: no recovery attempts remain")
	}
	action := &batch.RecoveryStatus{Scope: batch.RecoveryScopeJob}
	if job.Status.Recovery != nil {
		// The original group may have disappeared during local recovery.
		// Never adopt a replacement UID as the group to delete.
		action.PodGroupUID = job.Status.Recovery.PodGroupUID
	} else {
		if pg == nil || pg.DeletionTimestamp != nil {
			return fmt.Errorf("PodGroup is missing or terminating")
		}
		action.PodGroupUID = pg.UID
	}
	if job.Status.Recovery == nil && g.plan.Local() {
		// Missing or terminating members are uncertain evidence. They do not
		// authorize widening a local action to the entire group.
		if len(g.pods) != int(job.Spec.Tasks[0].Replicas) {
			return fmt.Errorf("cannot verify all members of the training group")
		}
		for _, p := range g.pods {
			if !g.current(p) || p.DeletionTimestamp != nil {
				return fmt.Errorf("unstable training member %s", p.Name)
			}
		}
		if g.plan.First == batch.RecoveryScopePartition {
			var err error
			targets, err = g.partitionTargets(targets)
			if err != nil {
				return err
			}
		}
		canReplace := len(targets) > 0 && len(targets) < len(g.pods) && (!g.plan.Fallback || unlimited || remaining >= 2)
		pods := make([]*v1.Pod, 0, len(targets))
		for _, target := range targets {
			p := g.pods[target.Name]
			if p == nil || p.UID != target.UID {
				return fmt.Errorf("unverified recovery target %s", target.Name)
			}
			pods = append(pods, p)
		}
		if canReplace && g.provider.CanReplace(g.pods, pods) {
			slices.SortFunc(targets, func(a, b batch.RecoveryTarget) int { return strings.Compare(a.Name, b.Name) })
			action.Scope = g.plan.First
			action.Targets = targets
			if g.plan.Timeout > 0 {
				t := metav1.NewTime(g.now)
				action.StartedAt = &t
			}
		} else if !g.plan.NotApplicable {
			return fmt.Errorf("NotApplicable: %s recovery unavailable and Job fallback not authorized", g.plan.First)
		}
	}
	if action.Scope == batch.RecoveryScopeJob {
		job.Status.Version++
	}
	job.Status.RetryCount++
	job.Status.Recovery = action
	return cc.saveRecovery(ctx, job)
}

func (cc *jobcontroller) checkNode(ctx context.Context, p *v1.Pod, hardware bool) error {
	if p.Spec.NodeName == "" {
		return nil
	}
	n, err := cc.kubeClient.CoreV1().Nodes().Get(ctx, p.Spec.NodeName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if n.DeletionTimestamp != nil || p.Status.StartTime != nil && n.CreationTimestamp.After(p.Status.StartTime.Time) {
		return fmt.Errorf("node identity changed for %s", p.Name)
	}
	if hardware && !slices.ContainsFunc(n.Status.Addresses, func(a v1.NodeAddress) bool { return a.Type == v1.NodeInternalIP && a.Address == p.Status.HostIP }) {
		return fmt.Errorf("node address mismatch for %s", p.Name)
	}
	for _, c := range n.Status.Conditions {
		if c.Type == v1.NodeReady && c.Status == v1.ConditionTrue {
			return nil
		}
	}
	return fmt.Errorf("waiting for a reachable node or external isolation of %s", n.Name)
}

func deleteUID(uid types.UID) metav1.DeleteOptions {
	return metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}
}

func (cc *jobcontroller) removeMembers(ctx context.Context, pods []*v1.Pod) error {
	for _, p := range pods {
		if p.DeletionTimestamp == nil && p.Status.Phase != v1.PodFailed && p.Status.Phase != v1.PodSucceeded {
			if err := cc.checkNode(ctx, p, false); err != nil {
				return err
			}
		}
	}
	for _, p := range pods {
		if p.DeletionTimestamp != nil {
			continue
		}
		err := cc.kubeClient.CoreV1().Pods(p.Namespace).Delete(ctx, p.Name, deleteUID(p.UID))
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

func (cc *jobcontroller) continueRecovery(ctx context.Context, g *recoveryGroup, pg *scheduling.PodGroup) error {
	job := g.job
	a := job.Status.Recovery
	if a.PodGroupUID == "" || job.Status.RetryCount <= 0 {
		return fmt.Errorf("incomplete recovery status")
	}
	if a.Scope == batch.RecoveryScopeJob {
		if job.Status.Version <= 0 || len(a.Targets) > 0 || a.StartedAt != nil {
			return fmt.Errorf("inconsistent Job recovery status")
		}
		return cc.rebuildGroup(ctx, g, pg)
	}
	if !g.plan.Local() || a.Scope != g.plan.First || (pg != nil && pg.UID != a.PodGroupUID) ||
		len(a.Targets) == 0 || len(a.Targets) >= int(job.Spec.Tasks[0].Replicas) || (a.StartedAt != nil) != (g.plan.Timeout > 0) {
		return fmt.Errorf("inconsistent local recovery status or PodGroup")
	}
	return cc.reconcileMembers(ctx, g, pg)
}

func (cc *jobcontroller) rebuildGroup(ctx context.Context, g *recoveryGroup, pg *scheduling.PodGroup) error {
	job := g.job
	a := job.Status.Recovery
	var old []*v1.Pod
	for _, p := range g.pods {
		if !g.current(p) {
			if p.Annotations[batch.JobVersion] != strconv.Itoa(int(job.Status.Version-1)) {
				return fmt.Errorf("unexpected old version on %s", p.Name)
			}
			old = append(old, p)
		}
	}
	groups := cc.vcClient.SchedulingV1beta1().PodGroups(job.Namespace)
	if pg == nil || pg.UID == a.PodGroupUID {
		if len(old) != len(g.pods) {
			return fmt.Errorf("new members appeared before PodGroup replacement")
		}
		if len(old) > 0 {
			return cc.removeMembers(ctx, old)
		}
		if pg != nil {
			if pg.DeletionTimestamp != nil {
				return nil
			}
			return groups.Delete(ctx, pg.Name, deleteUID(pg.UID))
		}
		if g.plan.Local() {
			if err := g.provider.Initialize(ctx, job); err != nil {
				return err
			}
		}
		next := cc.newPodGroup(job)
		next.Annotations = maps.Clone(job.Annotations)
		if next.Annotations == nil {
			next.Annotations = map[string]string{}
		}
		next.Annotations[recovery.ActionAnnotation] = recovery.ActionKey(job)
		_, err := groups.Create(ctx, next, metav1.CreateOptions{})
		return err
	}
	if len(old) > 0 {
		return fmt.Errorf("old members still present after PodGroup replacement")
	}
	if pg.Annotations[recovery.ActionAnnotation] != recovery.ActionKey(job) || pg.DeletionTimestamp != nil {
		return fmt.Errorf("unexpected replacement PodGroup")
	}
	if pg.Status.Phase == "" || pg.Status.Phase == scheduling.PodGroupPending {
		return nil
	}
	return cc.reconcileMembers(ctx, g, pg)
}

func (cc *jobcontroller) reconcileMembers(ctx context.Context, g *recoveryGroup, pg *scheduling.PodGroup) error {
	job := g.job
	a := job.Status.Recovery
	local := recovery.IsLocal(a.Scope)
	targets := map[string]types.UID{}
	for _, t := range a.Targets {
		if t.UID == "" || targets[t.Name] != "" {
			return fmt.Errorf("invalid recovery target %s", t.Name)
		}
		targets[t.Name] = t.UID
	}
	task := &job.Spec.Tasks[0]
	var old []*v1.Pod
	var missing []int
	var failed string
	if local && (pg == nil || pg.DeletionTimestamp != nil) {
		failed = "lost original PodGroup"
	}
	bound, running := true, true
	var partitionTarget bool
	for i := 0; i < int(task.Replicas); i++ {
		name := MakePodName(job.Name, task.Name, i)
		uid, target := targets[name]
		if a.Scope == batch.RecoveryScopePartition {
			if i%int(task.PartitionPolicy.PartitionSize) == 0 {
				partitionTarget = target
			} else if target != partitionTarget {
				return fmt.Errorf("incomplete partition in recovery targets at %s", name)
			}
		}
		delete(targets, name)
		p := g.pods[name]
		if p == nil {
			if local && !target {
				// A missing label is not proof of deletion.
				_, err := cc.kubeClient.CoreV1().Pods(job.Namespace).Get(ctx, name, metav1.GetOptions{})
				if !apierrors.IsNotFound(err) {
					if err != nil {
						return err
					}
					return fmt.Errorf("cannot verify retained member %s", name)
				}
				failed = "lost retained member " + name
				continue
			}
			missing = append(missing, i)
			continue
		}
		if !g.current(p) {
			return fmt.Errorf("unexpected generation of member %s", name)
		}
		if target && p.UID == uid {
			old = append(old, p)
			continue
		}
		if (!local || target) && p.Annotations[batch.JobRetryCountKey] != strconv.Itoa(int(job.Status.RetryCount)) {
			return fmt.Errorf("unexpected replacement for %s", name)
		}
		if p.DeletionTimestamp != nil {
			return fmt.Errorf("member %s is terminating", name)
		}
		memberFailed, memberRunning, _ := memberState(p, g.provider)
		if memberFailed {
			failed = name
		}
		if !cc.recoveryFault(g, p).IsZero() {
			if err := cc.checkNode(ctx, p, true); err != nil {
				return err
			}
			failed = name
		}
		if p.Spec.NodeName == "" {
			bound = false
		}
		if !memberRunning {
			running = false
		}
	}
	if len(targets) > 0 {
		return fmt.Errorf("unknown recovery targets")
	}
	if len(old) > 0 && !g.provider.CanReplace(g.pods, old) {
		return fmt.Errorf("recovery targets no longer replaceable")
	}
	if failed != "" {
		if local && g.plan.Failure {
			return cc.commitRecovery(ctx, g, pg, nil)
		}
		return fmt.Errorf("recovery failed on %s without authorized failure fallback", failed)
	}
	if len(old) > 0 {
		// Never race a terminating or unreachable old writer with a new group.
		return cc.removeMembers(ctx, old)
	}
	expired := local && a.StartedAt != nil && !g.now.Before(a.StartedAt.Add(g.plan.Timeout))
	if expired && (len(missing) > 0 || !bound || !running) {
		return cc.commitRecovery(ctx, g, pg, nil)
	}
	if len(missing) > 0 {
		for _, i := range missing {
			t := task.DeepCopy()
			t.Template.Name = t.Name
			p := createJobPod(job, &t.Template, i, false, pg, t)
			if err := cc.pluginOnPodCreate(job, p); err != nil {
				return err
			}
			_, err := cc.kubeClient.CoreV1().Pods(job.Namespace).Create(ctx, p, metav1.CreateOptions{})
			if err != nil {
				return err
			} // re-read identities on AlreadyExists or an unknown result
		}
		return nil
	}
	if !bound {
		return nil
	}
	// A running member must have consistent allocation evidence before
	// notifying TaskD. A just-bound member may still be waiting for Allocate.
	if g.plan.Hardware {
		for _, p := range g.pods {
			if p.Status.Phase == v1.PodRunning {
				if err := g.provider.VerifyAllocation(p); err != nil {
					if expired {
						return cc.commitRecovery(ctx, g, pg, nil)
					}
					return err
				}
			}
		}
	}
	if local {
		if err := g.provider.Notify(ctx, job); err != nil {
			if expired && errors.Is(err, recovery.ErrNotificationPending) {
				return cc.commitRecovery(ctx, g, pg, nil)
			}
			return err
		}
	}
	if !running {
		return nil
	}
	// Notification and Pod status are independent writes. Re-read before the
	// completion CAS so that a failure observed during notification is not lost.
	members, err := cc.kubeClient.CoreV1().Pods(job.Namespace).List(ctx, metav1.ListOptions{LabelSelector: labels.Set{batch.JobNameKey: job.Name}.AsSelector().String()})
	if err != nil {
		return err
	}
	verified := 0
	for i := range members.Items {
		p := &members.Items[i]
		before := g.pods[p.Name]
		if before == nil {
			continue
		}
		if p.UID != before.UID || p.ResourceVersion != before.ResourceVersion || p.DeletionTimestamp != nil || p.Status.Phase != v1.PodRunning || !metav1.IsControlledBy(p, job) || !cc.recoveryFault(g, p).IsZero() {
			return nil
		}
		verified++
	}
	if verified != len(g.pods) {
		return nil
	}
	done := job.DeepCopy()
	done.Status.Recovery = nil
	return cc.saveRecovery(ctx, done)
}
