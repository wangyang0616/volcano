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
	"flag"
	"fmt"
	"io"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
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
	if job.UID == "" || !metav1.IsControlledBy(pod, job) || len(pod.Spec.Containers) != 1 {
		return fmt.Errorf("%s: invalid training container or job owner", Name)
	}
	c := &pod.Spec.Containers[0]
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

func (*Provider) CanReplace(pod *v1.Pod) bool {
	rank := pod.Annotations[batch.TaskIndex]
	return rank != "" && rank != "0" && rank == pod.Annotations[hcclrank.HCCLRankKey]
}

// deviceResource resolves only the Kubernetes limit. All downstream checks
// use the canonical resource, including when matching ClusterD reports.
func (p *Provider) deviceResource(c v1.Container) (v1.ResourceName, int64) {
	var name v1.ResourceName
	var count int64
	for resource, q := range c.Resources.Limits {
		if p.Source != nil && p.Source.a3Alias != "" && resource == p.Source.a3Alias {
			resource = a3
		}
		if _, ok := standardDevices[resource]; !ok {
			continue
		}
		n, exact := q.AsInt64()
		if !exact || n < 1 || name != "" {
			return "", 0
		}
		name, count = resource, n
	}
	return name, count
}

func checkPlugins(job *batch.Job, local bool) error {
	if len(job.Spec.Plugins[Name]) != 0 {
		return fmt.Errorf("%s takes no arguments", Name)
	}
	for _, name := range []string{"svc", "hcclrank"} {
		args, ok := job.Spec.Plugins[name]
		if !ok {
			return fmt.Errorf("%s requires spec.plugins.%s", Name, name)
		}
		flags := flag.NewFlagSet(name, flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		var publish bool
		var worker, master string
		if name == "svc" {
			flags.BoolVar(&publish, "publish-not-ready-addresses", false, "")
			flags.Bool("disable-network-policy", false, "")
			flags.Bool("inject-hosts-env", true, "")
		} else {
			flags.StringVar(&worker, "worker", "worker", "")
			flags.StringVar(&master, "master", "master", "")
		}
		if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
			return fmt.Errorf("invalid spec.plugins.%s arguments", name)
		}
		if name == "svc" && local && !publish {
			return fmt.Errorf("local recovery requires svc --publish-not-ready-addresses=true")
		}
		if name == "hcclrank" && (worker != "worker" || master == worker) {
			return fmt.Errorf("invalid hcclrank worker mapping")
		}
	}
	return nil
}

// Validate checks the declared layout, never probes the image or changes affinity.
func (p *Provider) Validate(job *batch.Job, plan recovery.Plan) error {
	if len(job.Spec.Tasks) != 1 {
		return fmt.Errorf("%s requires one training task", Name)
	}
	if err := checkPlugins(job, plan.Local()); err != nil {
		return err
	}
	t := &job.Spec.Tasks[0]
	spec := &t.Template.Spec
	if t.Name != "worker" || len(spec.Containers) != 1 || spec.RestartPolicy != v1.RestartPolicyNever || spec.NodeName != "" || t.DependsOn != nil {
		return fmt.Errorf("%s requires a fixed worker task with one container, restartPolicy Never and no prebinding or dependencies", Name)
	}
	if n, _ := p.deviceResource(spec.Containers[0]); n == "" {
		return fmt.Errorf("%s requires one supported whole-device resource", Name)
	}
	reserved := []string{realKey, kubeKey, hcclrank.HCCLRankKey}
	for _, names := range standardDevices {
		reserved = append(reserved, names.annotation)
	}
	for _, k := range reserved {
		if _, ok := t.Template.Annotations[k]; ok {
			return fmt.Errorf("spec.tasks[0].template.metadata.annotations[%s] is reserved", k)
		}
	}
	if spec.Hostname != "" || spec.Subdomain != "" && spec.Subdomain != job.Name {
		return fmt.Errorf("worker hostname or subdomain conflicts with svc")
	}
	for _, env := range spec.Containers[0].Env {
		if env.Name == "ASCEND_VISIBLE_DEVICES" && env.ValueFrom != nil && env.ValueFrom.FieldRef != nil {
			return fmt.Errorf("ASCEND_VISIBLE_DEVICES must not select preassigned cards")
		}
		if env.Name == hcclrank.EnvRank && env.Value != "" && t.Replicas > 1 {
			return fmt.Errorf("static RANK conflicts with hcclrank")
		}
		if plan.Local() && env.Name == taskID && (env.ValueFrom != nil || env.Value != string(job.UID)) {
			return fmt.Errorf("conflicting %s", taskID)
		}
	}
	if !plan.Local() {
		return nil
	}
	if t.Replicas < 2 || job.Spec.MinAvailable != t.Replicas || t.MinAvailable == nil || *t.MinAvailable != t.Replicas {
		return fmt.Errorf("local recovery requires at least two workers and full job/task minAvailable")
	}
	if !hasResetMount(job, spec) {
		return fmt.Errorf("local recovery requires the job's own read-only TaskD reset directory at /user/restore/reset/config")
	}
	if !spreadByHost(job, t) {
		return fmt.Errorf("local recovery requires worker podAntiAffinity by hostname")
	}
	return nil
}

func hasResetMount(job *batch.Job, spec *v1.PodSpec) bool {
	path := "/user/restore/reset/" + job.Namespace + ".reset-config-" + job.Name
	for _, volume := range spec.Volumes {
		if volume.HostPath == nil || volume.HostPath.Path != path {
			continue
		}
		for _, mount := range spec.Containers[0].VolumeMounts {
			if mount.Name == volume.Name && mount.MountPath == "/user/restore/reset/config" && mount.ReadOnly && mount.SubPath == "" && mount.SubPathExpr == "" {
				return true
			}
		}
	}
	return false
}

// VerifyPod runs after every plugin has contributed, regardless of map order.
func (*Provider) VerifyPod(job *batch.Job, pod *v1.Pod) error {
	if !recovery.Enabled(job) {
		return nil
	}
	idx := pod.Annotations[batch.TaskIndex]
	if idx == "" || pod.Annotations[hcclrank.HCCLRankKey] != idx || pod.Spec.Hostname != pod.Name || pod.Spec.Subdomain != job.Name || len(pod.Spec.Containers) != 1 {
		return fmt.Errorf("%s: invalid final rank or service identity for %s", Name, pod.Name)
	}
	plan, err := recovery.Resolve(job)
	if err != nil || !plan.Local() {
		return err
	}
	count := 0
	for _, env := range pod.Spec.Containers[0].Env {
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

func spreadByHost(job *batch.Job, t *batch.TaskSpec) bool {
	a := t.Template.Spec.Affinity
	if a == nil || a.PodAntiAffinity == nil {
		return false
	}
	for _, term := range a.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution {
		if term.TopologyKey != v1.LabelHostname || term.LabelSelector == nil || len(term.Namespaces) != 0 || term.NamespaceSelector != nil || len(term.MismatchLabelKeys) != 0 || len(term.MatchLabelKeys) != 0 {
			continue
		}
		selector, err := metav1.LabelSelectorAsSelector(term.LabelSelector)
		if err != nil {
			continue
		}
		actual := labels.Set{}
		for k, v := range t.Template.Labels {
			actual[k] = v
		}
		actual[batch.JobNameKey] = job.Name
		actual[batch.TaskSpecKey] = t.Name
		// The index differs between replicas. A selector that happens to
		// match the template but excludes a worker is not a hard spread.
		if _, ok := term.LabelSelector.MatchLabels[batch.TaskIndex]; ok {
			continue
		}
		valid := true
		for _, expr := range term.LabelSelector.MatchExpressions {
			if expr.Key == batch.TaskIndex {
				valid = false
			}
		}
		if valid && selector.Matches(actual) {
			return true
		}
	}
	return false
}
