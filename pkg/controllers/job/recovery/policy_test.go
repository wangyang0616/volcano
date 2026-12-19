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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	bus "volcano.sh/apis/pkg/apis/bus/v1alpha1"
)

func TestRecoveryPolicy(t *testing.T) {
	rule := batch.LifecyclePolicy{Event: bus.PodFaultDetectedEvent, Action: bus.RecoverAction, Recovery: &batch.RecoveryPolicy{Steps: []batch.RecoveryStep{{Scope: batch.RecoveryScopePod}, {Scope: batch.RecoveryScopeJob}}}}
	job := &batch.Job{Spec: batch.JobSpec{MaxRetry: 3, Tasks: []batch.TaskSpec{{Name: "worker", Replicas: 3}}, Policies: []batch.LifecyclePolicy{rule}}}
	p, err := Resolve(job)
	require.NoError(t, err)
	require.True(t, p.Hardware && p.Local() && p.Failure && p.Fallback && !p.NotApplicable && p.Timeout == 0)
	job.Spec.Policies[0].Recovery.Steps[0].FallbackOn = []batch.RecoveryFallbackReason{batch.RecoveryTimeout}
	p, err = Resolve(job)
	require.NoError(t, err)
	require.Equal(t, 600*time.Second, p.Timeout)
	require.False(t, p.Failure)
	task := &job.Spec.Tasks[0]
	task.Policies = []batch.LifecyclePolicy{{Event: bus.PodFailedEvent, Action: bus.RecoverAction, Recovery: &batch.RecoveryPolicy{Steps: []batch.RecoveryStep{{Scope: batch.RecoveryScopeJob}}}}}
	_, err = Resolve(job)
	require.ErrorContains(t, err, "conflict")
	task.Policies[0].Recovery = rule.Recovery.DeepCopy()
	job.Spec.Policies = append(job.Spec.Policies, batch.LifecyclePolicy{Event: bus.PodFailedEvent, Action: bus.RestartJobAction})
	_, err = Resolve(job)
	require.NoError(t, err)
	require.Equal(t, bus.RecoverAction, Match(job, task, bus.PodFailedEvent, 1).Action)
	task.Policies = nil
	require.Equal(t, bus.RestartJobAction, Match(job, task, bus.PodFailedEvent, 1).Action)
	for _, limit := range []int32{1, 2} {
		job.Spec.MaxRetry = limit
		_, err = Resolve(job)
		require.NoError(t, err)
	}
	job.Spec.MaxRetry = batch.UnlimitedRetries
	_, err = Resolve(job)
	require.NoError(t, err)
	job.Spec.MaxRetry = -2
	_, err = Resolve(job)
	require.ErrorContains(t, err, "maxRetry")
	job.Spec.Policies = []batch.LifecyclePolicy{{Event: bus.AnyEvent, Action: bus.RestartJobAction}}
	require.Nil(t, Match(job, task, bus.PodFaultDetectedEvent, 0))
}

func TestRecoveryInvalidRules(t *testing.T) {
	for name, mutate := range map[string]func(*batch.LifecyclePolicy){
		"wildcard":         func(p *batch.LifecyclePolicy) { p.Event = bus.AnyEvent },
		"mixed events":     func(p *batch.LifecyclePolicy) { p.Events = []bus.Event{bus.PodFailedEvent} },
		"exit code":        func(p *batch.LifecyclePolicy) { p.ExitCode = ptr.To(int32(1)) },
		"no steps":         func(p *batch.LifecyclePolicy) { p.Recovery.Steps = nil },
		"duplicate":        func(p *batch.LifecyclePolicy) { p.Recovery.Steps[1].Scope = batch.RecoveryScopePod },
		"wrong order":      func(p *batch.LifecyclePolicy) { s := p.Recovery.Steps; s[0], s[1] = s[1], s[0] },
		"empty fallback":   func(p *batch.LifecyclePolicy) { p.Recovery.Steps[0].FallbackOn = []batch.RecoveryFallbackReason{} },
		"implicit timeout": func(p *batch.LifecyclePolicy) { p.Recovery.Steps[0].TimeoutSeconds = ptr.To(int32(1)) },
		"terminal fallback": func(p *batch.LifecyclePolicy) {
			p.Recovery.Steps[1].FallbackOn = []batch.RecoveryFallbackReason{batch.RecoveryFailure}
		},
		"wrong action": func(p *batch.LifecyclePolicy) { p.Action = bus.RestartJobAction },
	} {
		t.Run(name, func(t *testing.T) {
			rule := batch.LifecyclePolicy{Event: bus.PodFaultDetectedEvent, Action: bus.RecoverAction, Recovery: &batch.RecoveryPolicy{Steps: []batch.RecoveryStep{{Scope: batch.RecoveryScopePod}, {Scope: batch.RecoveryScopeJob}}}}
			mutate(&rule)
			require.Error(t, ValidatePolicy(rule))
		})
	}
}

func TestRecoveryPartitionPolicy(t *testing.T) {
	const pod, part, job = batch.RecoveryScopePod, batch.RecoveryScopePartition, batch.RecoveryScopeJob
	rule := func(scopes ...batch.RecoveryScope) batch.LifecyclePolicy {
		p := batch.LifecyclePolicy{Action: bus.RecoverAction, Event: bus.PodFailedEvent, Recovery: &batch.RecoveryPolicy{}}
		for _, scope := range scopes {
			p.Recovery.Steps = append(p.Recovery.Steps, batch.RecoveryStep{Scope: scope})
		}
		return p
	}
	for _, p := range []batch.LifecyclePolicy{rule(pod), rule(part), rule(job), rule(pod, job), rule(part, job)} {
		require.NoError(t, ValidatePolicy(p))
	}
	for _, p := range []batch.LifecyclePolicy{rule(pod, part), rule(part, pod), rule(job, part), rule(part, part), rule(pod, part, job), rule("Unknown")} {
		require.Error(t, ValidatePolicy(p))
	}
	j := &batch.Job{Spec: batch.JobSpec{MaxRetry: 3, Tasks: []batch.TaskSpec{{Name: "worker", Replicas: 8}}, Policies: []batch.LifecyclePolicy{rule(part, job)}}}
	task := &j.Spec.Tasks[0]
	for _, invalid := range []*batch.PartitionPolicySpec{nil, {}, {TotalPartitions: 3, PartitionSize: 2}, {TotalPartitions: 2, PartitionSize: -1}} {
		task.PartitionPolicy = invalid
		_, err := Resolve(j)
		require.ErrorContains(t, err, "partitionPolicy")
	}
	task.PartitionPolicy = &batch.PartitionPolicySpec{TotalPartitions: 4, PartitionSize: 2}
	plan, err := Resolve(j)
	require.NoError(t, err)
	require.True(t, plan.Local() && plan.Fallback && plan.Failure && !plan.NotApplicable)
	require.Equal(t, part, plan.First)
	task.Policies = []batch.LifecyclePolicy{rule(pod)}
	plan, err = Resolve(j)
	require.NoError(t, err)
	require.Equal(t, pod, plan.First)
	j.Spec.Policies[0].Event = bus.PodFaultDetectedEvent
	_, err = Resolve(j)
	require.ErrorContains(t, err, "conflict")
}
