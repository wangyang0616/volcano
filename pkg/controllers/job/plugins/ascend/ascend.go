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

// Package ascend adapts VCJob recovery to MindCluster. It has no scheduling or deletion authority.
package ascend

import (
	"fmt"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	"volcano.sh/volcano/pkg/controllers/job/plugins/distributed-framework/hcclrank"
	plugins "volcano.sh/volcano/pkg/controllers/job/plugins/interface"
	"volcano.sh/volcano/pkg/controllers/job/recovery"
)

const (
	Name    = "ascend-recovery"
	taskID  = "MINDX_TASK_ID"
	realKey = "huawei.com/AscendReal"
	kubeKey = "huawei.com/kltDev"
	a3      = "huawei.com/Ascend910"
	a5      = "huawei.com/npu"
)

type plugin struct{}

func New(plugins.PluginClientset, []string) plugins.PluginInterface { return plugin{} }
func (plugin) Name() string                                         { return Name }
func (plugin) OnJobAdd(*batch.Job) error                            { return nil }
func (plugin) OnJobUpdate(*batch.Job) error                         { return nil }
func (plugin) OnJobDelete(*batch.Job) error                         { return nil }

func (plugin) OnPodCreate(pod *v1.Pod, job *batch.Job) error {
	if !recovery.Enabled(job) {
		return nil
	}
	plan, err := recovery.Resolve(job)
	if err != nil || !plan.Local() {
		return err
	}
	c, _, _ := trainingDevice(&pod.Spec, configuredA3Alias())
	if job.UID == "" || !metav1.IsControlledBy(pod, job) || c == nil {
		return fmt.Errorf("%s: invalid training container or job owner", Name)
	}
	found := false
	for _, env := range c.Env {
		if env.Name != taskID {
			continue
		}
		if found || env.ValueFrom != nil || env.Value != string(job.UID) {
			return fmt.Errorf("%s: conflicting %s", Name, taskID)
		}
		found = true
	}
	if !found {
		c.Env = append(c.Env, v1.EnvVar{Name: taskID, Value: string(job.UID)})
	}
	return nil
}

// Provider is shared by the Job workers. Plugin callbacks remain stateless.
type Provider struct {
	Client kubernetes.Interface
	Source *Source
}

func (*Provider) CanReplace(members map[string]*v1.Pod, targets []*v1.Pod) bool {
	// Device Plugin removes the node-local Job reset directory on Pod deletion.
	// Only a retained member on a target's node would lose its notification.
	retained := make(map[string]int)
	for _, pod := range members {
		retained[pod.Spec.NodeName]++
	}
	for _, pod := range targets {
		rank := pod.Annotations[batch.TaskIndex]
		if rank == "" || rank == "0" || rank != pod.Annotations[hcclrank.HCCLRankKey] {
			return false
		}
		retained[pod.Spec.NodeName]--
	}
	for _, pod := range targets {
		if node := pod.Spec.NodeName; node != "" && retained[node] > 0 {
			return false
		}
	}
	return true
}

// Device Plugin reports allocations per Pod. Only a single NPU consumer
// can be matched to that evidence, regardless of the order of the containers.
func trainingDevice(spec *v1.PodSpec, alias v1.ResourceName) (*v1.Container, v1.ResourceName, int64) {
	var trainer *v1.Container
	var name v1.ResourceName
	var count int64
	for _, c := range spec.InitContainers {
		for resource, q := range c.Resources.Limits {
			if _, ok := standardDevices[resource]; (ok || resource == alias) && !q.IsZero() {
				return nil, "", 0
			}
		}
	}
	for i := range spec.Containers {
		c := &spec.Containers[i]
		for resource, q := range c.Resources.Limits {
			if alias != "" && resource == alias {
				resource = a3
			}
			if _, ok := standardDevices[resource]; !ok || q.IsZero() {
				continue
			}
			n, exact := q.AsInt64()
			if !exact || n < 1 || trainer != nil {
				return nil, "", 0
			}
			trainer, name, count = c, resource, n
		}
	}
	return trainer, name, count
}

func (p *Provider) deviceResource(spec *v1.PodSpec) (*v1.Container, v1.ResourceName, int64) {
	var alias v1.ResourceName
	if p.Source != nil {
		alias = p.Source.a3Alias
	}
	return trainingDevice(spec, alias)
}

func (p *Provider) TrainingContainer(pod *v1.Pod) string {
	if c, _, _ := p.deviceResource(&pod.Spec); c != nil {
		return c.Name
	}
	return ""
}

// Validate checks the declared layout, never probes the image or changes affinity.
func (p *Provider) Validate(job *batch.Job, plan recovery.Plan) error {
	if len(job.Spec.Plugins[Name]) != 0 {
		return fmt.Errorf("%s takes no arguments", Name)
	}
	if !plan.Local() && !plan.Hardware {
		return nil
	}
	if len(job.Spec.Tasks) != 1 {
		return fmt.Errorf("%s requires one training task template", Name)
	}
	t := &job.Spec.Tasks[0]
	spec := &t.Template.Spec
	c, _, _ := p.deviceResource(spec)
	if c == nil {
		return fmt.Errorf("%s requires exactly one training container requesting one supported NPU resource type", Name)
	}
	// Only hardware attribution consumes Device Plugin evidence. Never
	// accept a copied allocation as proof of a new Pod's device identity.
	if plan.Hardware {
		reserved := []string{realKey, kubeKey}
		for _, names := range standardDevices {
			reserved = append(reserved, names.annotation)
		}
		for _, k := range reserved {
			if _, ok := t.Template.Annotations[k]; ok {
				return fmt.Errorf("spec.tasks[0].template.metadata.annotations[%s] is reserved", k)
			}
		}
	}
	if plan.Local() && !hasResetMount(job, spec, c) {
		return fmt.Errorf("local recovery requires the job's own read-only TaskD reset directory at /user/restore/reset/config")
	}
	return nil
}

func hasResetMount(job *batch.Job, spec *v1.PodSpec, c *v1.Container) bool {
	path := "/user/restore/reset/" + job.Namespace + ".reset-config-" + job.Name
	for _, volume := range spec.Volumes {
		if volume.HostPath == nil || volume.HostPath.Path != path {
			continue
		}
		for _, mount := range c.VolumeMounts {
			if mount.Name == volume.Name && mount.MountPath == "/user/restore/reset/config" && mount.ReadOnly && mount.SubPath == "" && mount.SubPathExpr == "" {
				return true
			}
		}
	}
	return false
}

// VerifyPod runs after every plugin has contributed, regardless of map order.
func (p *Provider) VerifyPod(job *batch.Job, pod *v1.Pod) error {
	if !recovery.Enabled(job) {
		return nil
	}
	plan, err := recovery.Resolve(job)
	if err != nil || !plan.Local() && !plan.Hardware {
		return err
	}
	c, _, _ := p.deviceResource(&pod.Spec)
	if c == nil {
		return fmt.Errorf("%s: cannot identify a unique NPU training container on %s", Name, pod.Name)
	}
	if !plan.Local() {
		return nil
	}
	idx := pod.Annotations[batch.TaskIndex]
	if idx == "" || pod.Annotations[hcclrank.HCCLRankKey] != idx {
		return fmt.Errorf("%s: invalid final rank for %s", Name, pod.Name)
	}
	count := 0
	for _, env := range c.Env {
		if env.Name == taskID {
			if env.ValueFrom != nil || env.Value != string(job.UID) {
				return fmt.Errorf("conflicting %s", taskID)
			}
			count++
		}
	}
	if count != 1 {
		return fmt.Errorf("%s: expected one %s", Name, taskID)
	}
	return nil
}
