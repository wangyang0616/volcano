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

// Package recovery contains the vendor-independent VCJob recovery policy.
package recovery

import (
	"fmt"
	"slices"
	"time"

	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	bus "volcano.sh/apis/pkg/apis/bus/v1alpha1"
)

// UsesRecovery also recognizes malformed rules so they cannot bypass validation.
func UsesRecovery(p batch.LifecyclePolicy) bool {
	return p.Action == bus.RecoverAction || p.Recovery != nil || p.Event == bus.PodFaultDetectedEvent || slices.Contains(p.Events, bus.PodFaultDetectedEvent)
}

// Enabled does not infer recovery from resource names.
func Enabled(job *batch.Job) bool {
	if job.Status.Recovery != nil || slices.ContainsFunc(job.Spec.Policies, UsesRecovery) {
		return true
	}
	for _, t := range job.Spec.Tasks {
		if slices.ContainsFunc(t.Policies, UsesRecovery) {
			return true
		}
	}
	return false
}

// ValidatePolicy checks only API constraints. Workload compatibility is checked by the worker.
func ValidatePolicy(p batch.LifecyclePolicy) error {
	if !UsesRecovery(p) {
		return nil
	}
	if p.Action != bus.RecoverAction || p.Recovery == nil || p.ExitCode != nil {
		return fmt.Errorf("Recover requires recovery and an explicit event, without exitCode")
	}
	if (p.Event != "") == (len(p.Events) > 0) {
		return fmt.Errorf("specify exactly one of event or events")
	}
	if p.Timeout != nil && p.Timeout.Duration < 0 {
		return fmt.Errorf("timeout must be non-negative")
	}
	events := p.Events
	if p.Event != "" {
		events = []bus.Event{p.Event}
	}
	for i, e := range events {
		if e != bus.PodFailedEvent && e != bus.PodFaultDetectedEvent || slices.Contains(events[:i], e) {
			return fmt.Errorf("invalid or duplicate recovery event %q", e)
		}
	}
	steps := p.Recovery.Steps
	if len(steps) < 1 || len(steps) > 2 {
		return fmt.Errorf("recovery.steps must contain one or two steps")
	}
	for i, s := range steps {
		if !(i == 0 && IsLocal(s.Scope)) && !(i == len(steps)-1 && s.Scope == batch.RecoveryScopeJob) {
			return fmt.Errorf("recovery.steps[%d].scope must be Pod or Partition first, or Job last", i)
		}
		if i == len(steps)-1 && (s.FallbackOn != nil || s.TimeoutSeconds != nil) {
			return fmt.Errorf("recovery.steps[%d] is final and cannot fall back", i)
		}
		if s.FallbackOn != nil && len(s.FallbackOn) == 0 {
			return fmt.Errorf("recovery.steps[%d].fallbackOn cannot be empty", i)
		}
		for k, r := range s.FallbackOn {
			if (r != batch.RecoveryNotApplicable && r != batch.RecoveryFailure && r != batch.RecoveryTimeout) || slices.Contains(s.FallbackOn[:k], r) {
				return fmt.Errorf("recovery.steps[%d].fallbackOn: invalid or duplicate reason %q", i, r)
			}
		}
		if s.TimeoutSeconds != nil && (*s.TimeoutSeconds <= 0 || !slices.Contains(s.FallbackOn, batch.RecoveryTimeout)) {
			return fmt.Errorf("recovery.steps[%d].timeoutSeconds requires Timeout and a positive value", i)
		}
	}
	return nil
}

// Plan is resolved from the immutable spec, never stored in status.
type Plan struct {
	First                  batch.RecoveryScope
	Fallback               bool
	Failure, NotApplicable bool
	Timeout                time.Duration
	Hardware               bool
}

// IsLocal reports whether a step replaces members within the original PodGroup.
func IsLocal(scope batch.RecoveryScope) bool {
	return scope == batch.RecoveryScopePod || scope == batch.RecoveryScopePartition
}

func (p Plan) Local() bool { return IsLocal(p.First) }

func planFor(p batch.LifecyclePolicy) Plan {
	steps := p.Recovery.Steps
	s := steps[0]
	plan := Plan{First: s.Scope, Fallback: len(steps) == 2}
	if plan.Fallback {
		plan.Failure = s.FallbackOn == nil || slices.Contains(s.FallbackOn, batch.RecoveryFailure)
		plan.NotApplicable = slices.Contains(s.FallbackOn, batch.RecoveryNotApplicable)
		if slices.Contains(s.FallbackOn, batch.RecoveryTimeout) {
			plan.Timeout = 600 * time.Second
			if s.TimeoutSeconds != nil {
				plan.Timeout = time.Duration(*s.TimeoutSeconds) * time.Second
			}
		}
	}
	return plan
}

// Match follows task precedence and preserves declaration order. A wildcard
// must never authorize a hardware event. Exit-code rules only match failures.
func Match(job *batch.Job, task *batch.TaskSpec, event bus.Event, exitCode int32) *batch.LifecyclePolicy {
	for _, rules := range [][]batch.LifecyclePolicy{task.Policies, job.Spec.Policies} {
		for i := range rules {
			p := &rules[i]
			if p.ExitCode != nil {
				if event == bus.PodFailedEvent && exitCode != 0 && *p.ExitCode == exitCode {
					return p
				}
				continue
			}
			if p.Event == event || slices.Contains(p.Events, event) || (event != bus.PodFaultDetectedEvent && (p.Event == bus.AnyEvent || slices.Contains(p.Events, bus.AnyEvent))) {
				return p
			}
		}
	}
	return nil
}

// JobOnly reports whether all effective Recover rules rebuild the whole group.
// Plugin defaulting runs before retry defaults and validation, so it only needs
// to match the rules, not resolve a complete execution plan.
func JobOnly(job *batch.Job) bool {
	found := false
	for i := range job.Spec.Tasks {
		for _, event := range []bus.Event{bus.PodFailedEvent, bus.PodFaultDetectedEvent} {
			p := Match(job, &job.Spec.Tasks[i], event, 0)
			if p == nil || p.Action != bus.RecoverAction {
				continue
			}
			if p.Recovery == nil || len(p.Recovery.Steps) != 1 || p.Recovery.Steps[0].Scope != batch.RecoveryScopeJob {
				return false
			}
			found = true
		}
	}
	return found
}

// Resolve validates the effective rules for a single fixed-size training group.
func Resolve(job *batch.Job) (Plan, error) {
	var plan Plan
	if len(job.Spec.Tasks) != 1 || job.Spec.Tasks[0].Replicas < 1 {
		return plan, fmt.Errorf("recovery requires one task template with one or more replicas")
	}
	task := &job.Spec.Tasks[0]
	for _, rules := range [][]batch.LifecyclePolicy{task.Policies, job.Spec.Policies} {
		for i, p := range rules {
			if err := ValidatePolicy(p); err != nil {
				return plan, fmt.Errorf("policies[%d]: %w", i, err)
			}
		}
	}
	for _, event := range []bus.Event{bus.PodFailedEvent, bus.PodFaultDetectedEvent} {
		p := Match(job, task, event, 0)
		if p == nil || p.Action != bus.RecoverAction {
			continue
		}
		next := planFor(*p)
		if plan.First != "" && plan != next {
			return plan, fmt.Errorf("effective recovery steps for task %q conflict", task.Name)
		}
		plan = next
		plan.Hardware = event == bus.PodFaultDetectedEvent
	}
	if plan.First == "" {
		return plan, fmt.Errorf("no effective Recover policy")
	}
	if plan.First == batch.RecoveryScopePartition {
		pp := task.PartitionPolicy
		if pp == nil || pp.PartitionSize <= 0 || pp.TotalPartitions <= 0 ||
			int64(pp.PartitionSize)*int64(pp.TotalPartitions) != int64(task.Replicas) {
			return plan, fmt.Errorf("Partition recovery requires task %q partitionPolicy with positive partitionSize * totalPartitions equal to replicas", task.Name)
		}
	}
	// Available attempts are checked when an action is committed. A Job
	// can start even if it cannot afford every possible fallback.
	if job.Spec.MaxRetry < batch.UnlimitedRetries {
		return plan, fmt.Errorf("spec.maxRetry must be non-negative or -1 for unlimited retries")
	}
	return plan, nil
}
