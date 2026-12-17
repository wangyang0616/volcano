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

package validate

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/validation/field"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	featuregatetesting "k8s.io/component-base/featuregate/testing"

	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	bus "volcano.sh/apis/pkg/apis/bus/v1alpha1"
	"volcano.sh/volcano/pkg/features"
)

func TestRecoveryGateAndPolicies(t *testing.T) {
	path := field.NewPath("spec", "tasks").Index(0).Child("policies")
	policies := []batch.LifecyclePolicy{{Events: []bus.Event{bus.PodFaultDetectedEvent, bus.PodFailedEvent}, Action: bus.RecoverAction, Recovery: &batch.RecoveryPolicy{Steps: []batch.RecoveryStep{{Scope: batch.RecoveryScopeJob}}}}}
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.JobRecovery, false)
	require.ErrorContains(t, validatePolicies(policies, path), "JobRecovery is disabled")
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.JobRecovery, true)
	require.NoError(t, validatePolicies(policies, path))
	policies = append(policies, batch.LifecyclePolicy{Event: bus.PodFailedEvent, Action: bus.RestartJobAction})
	require.ErrorContains(t, validatePolicies(policies, path), "duplicate")
	policies[0].Events = []bus.Event{bus.PodFaultDetectedEvent}
	require.NoError(t, validatePolicies(policies, path))
	policies[0].Recovery = nil
	require.ErrorContains(t, validatePolicies(policies, path), "spec.tasks[0].policies[0]")
}
