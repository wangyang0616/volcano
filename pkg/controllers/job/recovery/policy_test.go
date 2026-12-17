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
	job.Spec.MaxRetry = 2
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
