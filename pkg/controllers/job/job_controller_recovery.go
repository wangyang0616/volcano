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
	"fmt"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"

	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	bus "volcano.sh/apis/pkg/apis/bus/v1alpha1"
	scheduling "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/controllers/apis"
	jobcache "volcano.sh/volcano/pkg/controllers/cache"
	jobhelpers "volcano.sh/volcano/pkg/controllers/job/helpers"
	"volcano.sh/volcano/pkg/controllers/job/plugins/ascend"
	"volcano.sh/volcano/pkg/controllers/job/recovery"
)

const recoveryNodeIndex = "recoveryNode"

func (cc *jobcontroller) initRecovery() error {
	index := cc.podInformer.Informer().GetIndexer()
	if err := cc.podInformer.Informer().AddIndexers(cache.Indexers{recoveryNodeIndex: func(obj any) ([]string, error) {
		pod := obj.(*v1.Pod)
		if pod.Spec.NodeName == "" || pod.Labels[batch.JobNameKey] == "" {
			return nil, nil
		}
		return []string{pod.Spec.NodeName}, nil
	}}); err != nil {
		return err
	}
	source, err := ascend.NewSource(cc.kubeClient, func(node string) {
		objects, err := index.ByIndex(recoveryNodeIndex, node)
		if err != nil {
			klog.ErrorS(err, "Failed to find recovery jobs")
			return
		}
		for _, obj := range objects {
			pod := obj.(*v1.Pod)
			job, err := cc.jobLister.Jobs(pod.Namespace).Get(pod.Labels[batch.JobNameKey])
			if err != nil || !metav1.IsControlledBy(pod, job) {
				continue
			}
			if _, ok := job.Spec.Plugins[ascend.Name]; ok && recovery.Enabled(job) {
				cc.wakeRecovery(job, 0)
			}
		}
	})
	if err != nil {
		return err
	}
	cc.runFaultSource = source.Run
	cc.recoveryProviders = map[string]recovery.Provider{ascend.Name: &ascend.Provider{Client: cc.kubeClient, Source: source}}
	return nil
}

func (cc *jobcontroller) wakeRecovery(job *batch.Job, after time.Duration) {
	req := apis.Request{Namespace: job.Namespace, JobName: job.Name, JobUid: job.UID, JobVersion: job.Status.Version, Event: bus.OutOfSyncEvent}
	cc.getWorkerQueue(jobcache.JobKeyByReq(&req)).AddAfter(req, after)
}

// handleRecovery runs on the existing per-Job worker before either delayed
// policies or ordinary sync can replace a failed member. Returning false hands
// control back to the normal lifecycle state machine.
func (cc *jobcontroller) handleRecovery(info *apis.JobInfo, req apis.Request, act *delayAction) bool {
	job := info.Job
	// Recover and PodFaultDetected cannot be issued as bus commands.
	if req.Action == bus.RecoverAction || req.Event == bus.PodFaultDetectedEvent {
		return true
	}
	if !recovery.Enabled(job) {
		return false
	}
	if req.JobUid != "" && req.JobUid != job.UID {
		return true
	}
	if job.DeletionTimestamp != nil || req.PodUID == "" && (act.action == bus.TerminateJobAction || act.action == bus.AbortJobAction) {
		return false
	}
	switch job.Status.State.Phase {
	case "", batch.Pending, batch.Running, batch.Restarting:
	default:
		return false
	}
	if req.PodUID != "" && req.JobVersion != job.Status.Version {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	result, err := cc.reconcileRecovery(ctx, job, req, time.Now())
	if err != nil {
		klog.ErrorS(err, "Recovery paused", "job", klog.KObj(job))
		cc.recorder.Event(job, v1.EventTypeWarning, "RecoveryBlocked", err.Error())
		// Do not route a recovery error through handleJobError, which may kill
		// the whole Job after queue retries are exhausted.
		delay := 15 * time.Second
		if action := job.Status.Recovery; action != nil && action.StartedAt != nil {
			delay = 2 * time.Second
		}
		cc.wakeRecovery(job, delay)
		return true
	}
	if result.restart {
		act.action, act.delay = bus.RestartJobAction, 0
		return false
	}
	if result.after > 0 {
		cc.wakeRecovery(job, result.after)
	}
	return result.handled || act.action == bus.RecoverAction
}

type recoveryResult struct {
	handled, restart bool
	after            time.Duration
}

func retryRecovery(after time.Duration) recoveryResult {
	return recoveryResult{handled: true, after: after}
}

func (cc *jobcontroller) providerFor(job *batch.Job) (recovery.Provider, error) {
	var provider recovery.Provider
	for name := range job.Spec.Plugins {
		if p := cc.recoveryProviders[name]; p != nil {
			if provider != nil {
				return nil, fmt.Errorf("multiple recovery providers")
			}
			provider = p
		}
	}
	if provider == nil {
		return nil, fmt.Errorf("JobRecovery requires the feature gate and one recovery provider")
	}
	return provider, nil
}

func (cc *jobcontroller) reconcileRecovery(ctx context.Context, cached *batch.Job, req apis.Request, now time.Time) (recoveryResult, error) {
	var normal recoveryResult
	provider, err := cc.providerFor(cached)
	if err != nil {
		return normal, err
	}
	plan, err := recovery.Resolve(cached)
	if err != nil {
		return normal, err
	}
	if err := provider.Validate(cached, plan); err != nil {
		return normal, err
	}
	job, err := cc.vcClient.BatchV1alpha1().Jobs(cached.Namespace).Get(ctx, cached.Name, metav1.GetOptions{})
	if err != nil {
		return normal, err
	}
	if job.UID != cached.UID || job.ResourceVersion != cached.ResourceVersion || job.DeletionTimestamp != nil {
		return retryRecovery(time.Second), nil
	}
	if cc.queueLister != nil {
		queue, err := cc.getJobForwardingQueue(job)
		if err != nil {
			return normal, err
		}
		if queue != nil && len(queue.Spec.ExtendClusters) > 0 {
			return normal, fmt.Errorf("recovery cannot manage a forwarded job")
		}
	}
	opts := metav1.ListOptions{LabelSelector: labels.Set{batch.JobNameKey: job.Name}.AsSelector().String()}
	var pg *scheduling.PodGroup
	if a := job.Status.Recovery; a != nil {
		pg, err = cc.recoveryPodGroup(ctx, job)
		if err != nil && !apierrors.IsNotFound(err) {
			return normal, err
		}
		// A mutable label cannot prove that all old writers have exited.
		// Check owner UIDs without a selector only during group teardown,
		// never while waiting for the replacement group to schedule.
		if a.Scope == batch.RecoveryScopeJob && (pg == nil || pg.UID == a.PodGroupUID) {
			opts.LabelSelector = ""
		}
	}
	list, err := cc.kubeClient.CoreV1().Pods(job.Namespace).List(ctx, opts)
	if err != nil {
		return normal, err
	}
	group := &recoveryGroup{job: job, provider: provider, plan: plan, now: now, pods: map[string]*v1.Pod{}}
	for i := range list.Items {
		pod := &list.Items[i]
		if !metav1.IsControlledBy(pod, job) {
			// A foreign object must never be treated as a vacant slot.
			if pod.Annotations[batch.JobNameKey] == job.Name {
				return normal, fmt.Errorf("foreign Pod %s claims job %s", pod.Name, job.Name)
			}
			continue
		}
		if err := group.add(pod); err != nil {
			return normal, err
		}
	}
	if job.Status.Recovery != nil {
		return retryRecovery(2 * time.Second), cc.continueRecovery(ctx, group, pg)
	}
	if !group.matches(req) {
		return recoveryResult{handled: true}, nil
	}
	// Normal RestartJob can enter sync with only part of the old group gone.
	// Don't let syncJob fill vacant slots before the last old Manager exits.
	if plan.Local() && (len(group.pods) == 0 || job.Status.State.Phase == batch.Restarting) {
		if job.Spec.MaxRetry != batch.UnlimitedRetries && job.Status.RetryCount >= job.Spec.MaxRetry {
			return normal, nil
		}
		for _, p := range group.pods {
			if !group.current(p) {
				return retryRecovery(2 * time.Second), nil
			}
		}
		if err := provider.Initialize(ctx, job); err != nil {
			return normal, err
		}
	}
	if job.Status.State.Phase == batch.Restarting || len(group.pods) == 0 {
		return normal, nil
	}
	return cc.selectRecovery(ctx, group)
}

// A delayed policy is still tied to the original Pod, even after a
// replacement of the same name has started.
func (g *recoveryGroup) matches(req apis.Request) bool {
	if req.PodUID == "" {
		return true
	}
	p := g.pods[req.PodName]
	if p == nil {
		return req.Event == bus.PodEvictedEvent
	}
	if p.UID != req.PodUID || !g.current(p) {
		return false
	}
	switch req.Event {
	case bus.PodFailedEvent:
		return p.Status.Phase == v1.PodFailed
	case bus.PodPendingEvent:
		return req.Action == "" || p.Status.Phase == v1.PodPending
	}
	return true
}

const correlationWindow = 10 * time.Second

// Match exit-code policies against the same container used for recovery.
// Preserve the first-status convention for Jobs without a designated trainer.
func (cc *jobcontroller) podExitCode(jobName string, pod *v1.Pod) int32 {
	var provider recovery.Provider
	if len(pod.Spec.Containers) > 1 && len(cc.recoveryProviders) > 0 && cc.jobLister != nil {
		job, err := cc.jobLister.Jobs(pod.Namespace).Get(jobName)
		if err == nil && metav1.IsControlledBy(pod, job) && recovery.Enabled(job) {
			provider, _ = cc.providerFor(job)
		}
	}
	_, _, t := memberState(pod, provider)
	if t != nil {
		return t.ExitCode
	}
	return 0
}

// A running sidecar can keep the Pod Running after the trainer has exited.
// Use only its current state, never a previous attempt from LastTerminationState.
func memberState(pod *v1.Pod, provider recovery.Provider) (failed, running bool, terminated *v1.ContainerStateTerminated) {
	failed, running = pod.Status.Phase == v1.PodFailed, pod.Status.Phase == v1.PodRunning
	if len(pod.Spec.Containers) > 1 && provider != nil {
		if name := provider.TrainingContainer(pod); name != "" {
			status, _ := podutil.GetContainerStatus(pod.Status.ContainerStatuses, name)
			t := status.State.Terminated
			if t != nil && (failed || running && pod.Spec.RestartPolicy == v1.RestartPolicyNever) {
				failed = t.ExitCode != 0
			}
			return failed, running && status.State.Running != nil, t
		}
	}
	// No designated trainer. Preserve the ordinary PodFailed exit-code convention.
	if len(pod.Status.ContainerStatuses) > 0 {
		terminated = pod.Status.ContainerStatuses[0].State.Terminated
	}
	return failed, running, terminated
}

func (cc *jobcontroller) failure(pod *v1.Pod, t *v1.ContainerStateTerminated, now time.Time) (int32, time.Time) {
	var code int32
	if t != nil {
		code = t.ExitCode
		if !t.FinishedAt.IsZero() {
			return code, t.FinishedAt.Time
		}
	}
	first, _ := cc.failedSince.LoadOrStore(pod.UID, now)
	return code, first.(time.Time)
}

func (cc *jobcontroller) attributionPending(g *recoveryGroup, pod *v1.Pod, err error) {
	if cc.recorder != nil && !g.warned {
		g.warned = true
		cc.recorder.Eventf(g.job, v1.EventTypeWarning, "AttributionPending", "%s: %v", pod.Name, err)
	}
}

// Uncertain hardware evidence must not suppress PodFailed or extend its delay.
func (cc *jobcontroller) recoveryFault(g *recoveryGroup, pod *v1.Pod) time.Time {
	if !g.plan.Hardware {
		return time.Time{}
	}
	at, err := g.provider.Fault(pod, g.now)
	if err != nil {
		cc.attributionPending(g, pod, err)
		return time.Time{}
	}
	return at
}

// Hardware wins only for the same member. A mixed ordinary restart waits
// from the original failure, never from the last workqueue delivery.
func (cc *jobcontroller) selectRecovery(ctx context.Context, g *recoveryGroup) (recoveryResult, error) {
	job := g.job
	task := &job.Spec.Tasks[0]
	var wait time.Duration
	var restart bool
	var targets []batch.RecoveryTarget
	for _, pod := range g.pods {
		if pod.DeletionTimestamp != nil || !g.current(pod) || jobhelpers.IsOutOfSyncPod(pod) || pod.Status.Phase == v1.PodSucceeded {
			continue
		}
		var rule *batch.LifecyclePolicy
		var at time.Time
		if failed, _, terminated := memberState(pod, g.provider); failed {
			if len(pod.Status.InitContainerStatuses) > 0 && len(pod.Status.ContainerStatuses) == 0 {
				continue
			}
			code, finished := cc.failure(pod, terminated, g.now)
			rule = recovery.Match(job, task, bus.PodFailedEvent, code)
			// A trainer exit in a Running Pod only applies to explicit Recover
			// rules. Leave ordinary lifecycle events and hardware detection intact.
			if pod.Status.Phase != v1.PodFailed && rule != nil && rule.Action != bus.RecoverAction {
				rule = nil
			} else if rule != nil && (rule.ExitCode != nil || rule.Action != bus.RestartJobAction && rule.Action != bus.RecoverAction) {
				continue
			}
			at = finished
		}
		if fault := cc.recoveryFault(g, pod); !fault.IsZero() {
			if err := cc.checkNode(ctx, pod, true); err != nil {
				cc.attributionPending(g, pod, err)
			} else {
				rule = recovery.Match(job, task, bus.PodFaultDetectedEvent, 0)
				at = fault
			}
		}
		if rule == nil || at.IsZero() {
			continue
		}
		var delay time.Duration
		if rule.Timeout != nil {
			delay = rule.Timeout.Duration
		}
		if rule.Action == bus.RestartJobAction {
			if !g.plan.Hardware {
				continue
			}
			delay = max(delay, correlationWindow)
		}
		if remaining := at.Add(delay).Sub(g.now); remaining > 0 {
			if wait == 0 || remaining < wait {
				wait = remaining
			}
		} else if rule.Action == bus.RestartJobAction {
			restart = true
		} else {
			targets = append(targets, batch.RecoveryTarget{Name: pod.Name, UID: pod.UID})
		}
	}
	if restart {
		return recoveryResult{restart: true}, nil
	}
	if len(targets) > 0 {
		pg, err := cc.recoveryPodGroup(ctx, job)
		if err != nil {
			return recoveryResult{}, err
		}
		return retryRecovery(time.Second), cc.commitRecovery(ctx, g, pg, targets)
	}
	if wait > 0 {
		return retryRecovery(wait), nil
	}
	return recoveryResult{}, nil
}
