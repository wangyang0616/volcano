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

package mutate

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	"volcano.sh/volcano/pkg/controllers/job/plugins/ascend"
	"volcano.sh/volcano/pkg/controllers/job/recovery"
)

func TestRecoveryPluginDefaults(t *testing.T) {
	for _, args := range [][]string{nil, {"--disable-network-policy=true"}, {"--publish-not-ready-addresses=false"}, {"-publish-not-ready-addresses"}} {
		job := &batch.Job{Spec: batch.JobSpec{Plugins: map[string][]string{"ascend-recovery": {}}}}
		if args != nil {
			job.Spec.Plugins["svc"] = args
			job.Spec.Plugins["hcclrank"] = []string{"--worker=worker"}
		}
		before := job.DeepCopy()
		patch := patchDefaultPlugins(job)
		require.Equal(t, before, job)
		plugins := patch.Value.(map[string][]string)
		require.Contains(t, plugins, "hcclrank")
		require.Len(t, plugins, 3)
		if args == nil || args[0] == "--disable-network-policy=true" {
			require.Equal(t, append(args, "--publish-not-ready-addresses=true"), plugins["svc"])
		} else {
			require.Equal(t, args, plugins["svc"])
		}
		if args != nil {
			require.Equal(t, []string{"--worker=worker"}, plugins["hcclrank"])
		}
		job.Spec.Plugins = plugins
		require.Equal(t, plugins, patchDefaultPlugins(job).Value)
	}
}

func TestRecoveryExample(t *testing.T) {
	raw, err := os.ReadFile("../../../../../example/job-recovery/ascend.yaml")
	require.NoError(t, err)
	var job batch.Job
	require.NoError(t, yaml.UnmarshalStrict(raw, &job))
	job.Spec.Plugins = patchDefaultPlugins(&job).Value.(map[string][]string)
	plan, err := recovery.Resolve(&job)
	require.NoError(t, err)
	require.True(t, plan.Local() && plan.Hardware && plan.Failure && plan.NotApplicable)
	p := &ascend.Provider{}
	require.NoError(t, p.Validate(&job, plan))
	// These settings affect deployment and connectivity, not device identity.
	custom := job.DeepCopy()
	custom.Spec.Plugins["svc"] = []string{"--publish-not-ready-addresses=false"}
	spec := &custom.Spec.Tasks[0].Template.Spec
	spec.RestartPolicy, spec.NodeName, spec.Subdomain = v1.RestartPolicyOnFailure, "npu-1", "custom"
	require.NoError(t, p.Validate(custom, plan))
	for _, mutate := range []func(*batch.Job){
		func(j *batch.Job) { j.Spec.Tasks[0].Template.Spec.Containers[0].VolumeMounts[0].ReadOnly = false },
		func(j *batch.Job) {
			spec := &j.Spec.Tasks[0].Template.Spec
			spec.Containers = append(spec.Containers, v1.Container{Name: "second", Resources: spec.Containers[0].Resources})
		},
		func(j *batch.Job) {
			j.Spec.Tasks[0].Template.Annotations = map[string]string{"huawei.com/AscendReal": "Ascend910-2"}
		},
	} {
		bad := job.DeepCopy()
		mutate(bad)
		require.Error(t, p.Validate(bad, plan))
	}
}

func TestRecoveryJobOnlyDefaults(t *testing.T) {
	raw, err := os.ReadFile("../../../../../example/job-recovery/ascend.yaml")
	require.NoError(t, err)
	var job batch.Job
	require.NoError(t, yaml.UnmarshalStrict(raw, &job))
	// The task overrides both events before the admission retry default.
	task := &job.Spec.Tasks[0]
	task.Policies = []batch.LifecyclePolicy{*job.Spec.Policies[0].DeepCopy()}
	task.Policies[0].Recovery.Steps = task.Policies[0].Recovery.Steps[1:]
	job.Spec.MaxRetry = 0
	require.Equal(t, job.Spec.Plugins, patchDefaultPlugins(&job).Value)
	job.Spec.Plugins["svc"] = []string{"--publish-not-ready-addresses=false"}
	job.Spec.Plugins["hcclrank"] = []string{"--worker=custom"}
	require.Equal(t, job.Spec.Plugins, patchDefaultPlugins(&job).Value)
	task.Policies[0].Recovery = nil
	require.NotPanics(t, func() { patchDefaultPlugins(&job) })
}

func TestRecoveryTaskNames(t *testing.T) {
	raw, err := os.ReadFile("../../../../../example/job-recovery/ascend.yaml")
	require.NoError(t, err)
	for _, tc := range []struct {
		task       string
		args, want []string
	}{
		{"worker", nil, []string{}},
		{"master", nil, []string{}},
		{"trainer", nil, []string{"--worker=trainer"}},
		{"train-group", []string{}, []string{"--worker=train-group"}},
		{"rank-0", []string{"--worker", "rank-0"}, []string{"--worker", "rank-0"}},
		{"leader", []string{"--master=leader"}, []string{"--master=leader"}},
		{"", nil, []string{"--worker=default0"}},
	} {
		t.Run(tc.task, func(t *testing.T) {
			var job batch.Job
			require.NoError(t, yaml.UnmarshalStrict(raw, &job))
			job.Spec.Tasks[0].Name = tc.task
			if tc.args != nil {
				job.Spec.Plugins["hcclrank"] = tc.args
			}
			mutateSpec(job.Spec.Tasks, "/spec/tasks", &job)
			job.Spec.Plugins = patchDefaultPlugins(&job).Value.(map[string][]string)
			require.Equal(t, tc.want, job.Spec.Plugins["hcclrank"])
			require.Equal(t, job.Spec.Plugins, patchDefaultPlugins(&job).Value)
			plan, err := recovery.Resolve(&job)
			require.NoError(t, err)
			require.NoError(t, (&ascend.Provider{}).Validate(&job, plan))
		})
	}
}
