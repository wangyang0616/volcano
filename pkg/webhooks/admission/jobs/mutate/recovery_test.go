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
	for _, mutate := range []func(*batch.Job){
		func(j *batch.Job) { j.Spec.Tasks[0].Template.Spec.Affinity = nil },
		func(j *batch.Job) { j.Spec.Tasks[0].Template.Spec.Containers[0].VolumeMounts[0].ReadOnly = false },
		func(j *batch.Job) { j.Spec.Plugins["svc"] = []string{"--publish-not-ready-addresses=false"} },
		func(j *batch.Job) {
			j.Spec.Tasks[0].Template.Annotations = map[string]string{"huawei.com/AscendReal": "Ascend910-2"}
		},
	} {
		bad := job.DeepCopy()
		mutate(bad)
		require.Error(t, p.Validate(bad, plan))
	}
}
