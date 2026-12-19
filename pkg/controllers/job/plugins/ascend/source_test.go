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

package ascend

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
)

func allocated(name v1.ResourceName, now time.Time) *v1.Pod {
	prefix := strings.TrimPrefix(string(name), "huawei.com/") + "-"
	start := metav1.NewTime(now.Add(-time.Minute))
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-worker-1", Namespace: "train", UID: "pod-a", Annotations: map[string]string{
			kubeKey: prefix + "3," + prefix + "2", realKey: prefix + "2," + prefix + "3",
			standardDevices[name].annotation: `{"pod_name":"demo-worker-1","server_id":"pod-a","host_ip":"10.0.0.3","devices":[{"device_id":"2"},{"device_id":"3"}]}`,
		}},
		Spec:   v1.PodSpec{NodeName: "npu-03", Containers: []v1.Container{{Resources: v1.ResourceRequirements{Limits: v1.ResourceList{name: resource.MustParse("2")}}}}},
		Status: v1.PodStatus{HostIP: "10.0.0.3", StartTime: &start},
	}
}

func summary(resource v1.ResourceName, now time.Time, when int64, handling string) *v1.ConfigMap {
	name := "cluster-info-device-0"
	card := strings.TrimPrefix(string(resource), "huawei.com/") + "-2"
	fault := fmt.Sprintf(`[{"fault_type":"CardUnhealthy","npu_name":"%s","fault_handling":"%s","fault_code":"DEAD","fault_time_and_level_map":{"DEAD":{"fault_time":%d}}}]`, card, handling, when)
	if handling == "" {
		card, fault = "", "[]"
	}
	key := nodePrefix + "npu-03"
	raw, _ := json.Marshal(map[string]report{key: {CmName: key, UpdateTime: now.Unix(), DeviceList: map[string]string{
		string(resource) + "-Unhealthy": card, string(resource) + "-Fault": fault,
	}}})
	return &v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "mindx-dl", Name: name, UID: "shard", Labels: map[string]string{"mx-consumer-volcano": "true"}}, Data: map[string]string{name: string(raw)}}
}

func TestRecoveryDeviceAttribution(t *testing.T) {
	for _, name := range []v1.ResourceName{a3, a5} {
		t.Run(string(name), func(t *testing.T) {
			now := time.Unix(1796176799, 0)
			pod := allocated(name, now)
			s, err := NewSource(fake.NewSimpleClientset(), func(node string) { require.Equal(t, "npu-03", node) })
			require.NoError(t, err)
			stop := make(chan struct{})
			defer close(stop)
			go s.Run(stop)
			require.True(t, cache.WaitForCacheSync(stop, s.registration.HasSynced))
			p := Provider{Source: s}
			stamp := now.Add(-time.Second)
			s.update(summary(name, now, stamp.UnixMilli(), "RestartBusiness"), false, false)
			at, err := p.Fault(pod, now)
			require.NoError(t, err)
			require.Equal(t, stamp, at)
			at, err = p.Fault(pod, now.Add(time.Hour))
			require.NoError(t, err)
			require.Equal(t, stamp, at)
			next := pod.DeepCopy()
			next.UID = "pod-b"
			require.Error(t, p.VerifyAllocation(next))
			next.Annotations[standardDevices[name].annotation] = strings.ReplaceAll(next.Annotations[standardDevices[name].annotation], "pod-a", "pod-b")
			start := metav1.NewTime(now.Add(time.Second))
			next.Status.StartTime = &start
			require.NoError(t, p.VerifyAllocation(next)) // no ClusterD clear required
			// A malformed list is not evidence that the previous fault closed.
			bad := summary(name, now.Add(5*time.Second), 0, "")
			bad.Data[bad.Name] = strings.Replace(bad.Data[bad.Name], "[]", "[{}]", 1)
			s.update(bad, false, false)
			later := now.Add(30 * time.Second)
			s.update(summary(name, later, later.Unix(), "RestartBusiness"), false, false)
			at, err = p.Fault(next, later)
			require.NoError(t, err)
			require.True(t, at.IsZero(), "new timestamp on a continuous fault must not evict B")
			s.update(summary(name, later.Add(time.Second), 0, ""), false, false)
			s.update(summary(name, later.Add(2*time.Second), later.Unix()+2, "RestartRequest"), false, false)
			at, err = p.Fault(next, later.Add(2*time.Second))
			require.NoError(t, err)
			require.Equal(t, later.Add(2*time.Second), at)
			next.Annotations[realKey] = "Ascend910-3,Ascend910-3"
			require.Error(t, p.VerifyAllocation(next))
			at, err = p.Fault(next, later)
			require.ErrorContains(t, err, "cannot verify allocation")
			require.True(t, at.IsZero())
		})
	}
}

func TestRecoveryFaultBaselineAndConflicts(t *testing.T) {
	now := time.Unix(1796176799, 0)
	s, err := NewSource(fake.NewSimpleClientset(), func(string) {})
	require.NoError(t, err)
	cm := summary(a3, now, now.Unix(), "SeparateNPU")
	s.update(cm, true, false)
	view := s.nodes["npu-03"]
	first := faultKey{a3, "Ascend910-2", "DEAD"}
	require.Equal(t, now, view.active[first])
	s.update(summary(a3, now.Add(time.Second), now.Unix()+1, "SeparateNPU"), false, false)
	require.Equal(t, now, view.active[first])
	s.update(summary(a3, now.Add(2*time.Second), 0, ""), false, false)
	for i, level := range []string{"RestartNPU", "NotHandleFault", "SubHealthFault", "Unknown"} {
		next := now.Add(time.Duration(i+3) * time.Second)
		s.update(summary(a3, next, next.Unix(), level), false, false)
		require.Empty(t, view.active)
	}
	later := now.Add(12 * time.Second)
	s.update(summary(a3, later, later.Unix(), "RestartBusiness"), false, false)
	require.Len(t, view.active, 1)
	other := summary(a3, later, 0, "")
	other.Name = "cluster-info-device-1"
	other.Data[other.Name] = other.Data[cm.Name]
	s.update(other, false, false)
	require.Empty(t, view.active)
	require.Len(t, view.open, 1)
	s.update(other, false, true)
	require.Len(t, view.active, 1)
	bad := cm.DeepCopy()
	bad.Data[cm.Name] = "bad JSON"
	s.update(bad, false, false)
	require.Empty(t, view.active)
	require.Len(t, view.open, 1)
}

func TestRecoveryRestartWithCurrentFault(t *testing.T) {
	now := time.Unix(1800000000, 0)
	cm := summary(a3, now, now.Add(-time.Second).Unix(), "RestartBusiness")
	s, err := NewSource(fake.NewSimpleClientset(cm), func(string) {})
	require.NoError(t, err)
	stop := make(chan struct{})
	defer close(stop)
	go s.Run(stop)
	require.True(t, cache.WaitForCacheSync(stop, s.registration.HasSynced))
	p := &Provider{Source: s}
	current := allocated(a3, now)
	at, err := p.Fault(current, now.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, now.Add(-time.Second), at)
	replacement := allocated(a3, now.Add(5*time.Minute))
	at, err = p.Fault(replacement, now.Add(time.Hour))
	require.NoError(t, err)
	require.True(t, at.IsZero())
}

func TestRecoveryTrainerAllocation(t *testing.T) {
	now := time.Unix(1800000000, 0)
	for _, name := range []v1.ResourceName{a3, a5} {
		pod := allocated(name, now)
		trainer := pod.Spec.Containers[0]
		trainer.Name = "trainer"
		pod.Spec.Containers = []v1.Container{{Name: "log"}, trainer, {Name: "metrics"}}
		pod.Status.Phase = v1.PodRunning
		pod.Status.ContainerStatuses = []v1.ContainerStatus{
			{Name: "metrics", State: v1.ContainerState{Terminated: &v1.ContainerStateTerminated{FinishedAt: metav1.NewTime(now.Add(-time.Minute))}}},
			{Name: "trainer", State: v1.ContainerState{Running: &v1.ContainerStateRunning{}}},
		}
		cm := summary(name, now, now.Unix(), "RestartBusiness")
		s, err := NewSource(fake.NewSimpleClientset(cm), func(string) {})
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go s.Run(ctx.Done())
		require.True(t, cache.WaitForCacheSync(ctx.Done(), s.registration.HasSynced))
		p := &Provider{Source: s}
		at, err := p.Fault(pod, now)
		require.NoError(t, err)
		require.Equal(t, now, at)
		pod.Status.ContainerStatuses[1].State = pod.Status.ContainerStatuses[0].State
		at, err = p.Fault(pod, now)
		require.NoError(t, err)
		require.True(t, at.IsZero(), "fault after trainer exit")
		pod.Spec.Containers[0].Resources = trainer.Resources
		require.Empty(t, p.TrainingContainer(pod))
		require.Error(t, p.VerifyAllocation(pod))
	}
}

func TestRecoveryResourceAliasValidation(t *testing.T) {
	for _, alias := range []string{"test-npu", "lab.example/", "lab.example/a/b", "kubernetes.io/npu", "requests.lab.example/npu", a5} {
		t.Setenv("ASCEND_910_RESOURCE_NAME", alias)
		_, err := NewSource(fake.NewSimpleClientset(), func(string) {})
		require.ErrorContains(t, err, "ASCEND_910_RESOURCE_NAME", alias)
	}
}

func TestRecoveryResourceAlias(t *testing.T) {
	const alias = "lab.example/test-npu"
	t.Setenv("ASCEND_910_RESOURCE_NAME", alias)
	now := time.Unix(1800000000, 0)
	pod := allocated(a3, now)
	limits := pod.Spec.Containers[0].Resources.Limits
	limits[alias] = limits[a3]
	delete(limits, a3)
	require.Error(t, (&Provider{}).VerifyAllocation(pod))

	// An alias changes only the limit. Alias-prefixed reports must not match,
	// even if they contain the correct Ascend910 physical device IDs.
	cm := summary(a3, now, now.Unix(), "SeparateNPU")
	cm.Data[cm.Name] = strings.ReplaceAll(cm.Data[cm.Name], a3, alias)
	s, err := NewSource(fake.NewSimpleClientset(cm), func(string) {})
	require.NoError(t, err)
	stop := make(chan struct{})
	defer close(stop)
	go s.Run(stop)
	require.True(t, cache.WaitForCacheSync(stop, s.registration.HasSynced))
	p := &Provider{Source: s}
	require.NoError(t, p.VerifyAllocation(pod))
	require.NoError(t, p.VerifyAllocation(allocated(a3, now)))
	require.NoError(t, p.VerifyAllocation(allocated(a5, now)))
	at, err := p.Fault(pod, now)
	require.ErrorContains(t, err, a3)
	require.True(t, at.IsZero())

	s.update(summary(a3, now.Add(time.Second), now.Unix(), "SeparateNPU"), false, false)
	at, err = p.Fault(pod, now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, now, at)
	require.Contains(t, limits, v1.ResourceName(alias))
	require.NotContains(t, limits, v1.ResourceName(a3))

	pod.Annotations[realKey] = "Chip-2,Chip-3"
	require.Error(t, p.VerifyAllocation(pod))
	pod.Annotations[realKey] = pod.Annotations[kubeKey]
	delete(pod.Annotations, standardDevices[a3].annotation)
	require.Error(t, p.VerifyAllocation(pod))
}

func TestRecoveryUncertainFaultEvidence(t *testing.T) {
	now := time.Unix(1800000000, 0)
	pod := allocated(a3, now)
	for _, what := range []string{"missing shard", "empty code", "skew", "conflict"} {
		t.Run(what, func(t *testing.T) {
			s, err := NewSource(fake.NewSimpleClientset(), func(string) {})
			require.NoError(t, err)
			stop := make(chan struct{})
			defer close(stop)
			go s.Run(stop)
			require.True(t, cache.WaitForCacheSync(stop, s.registration.HasSynced))
			p := &Provider{Source: s}
			cm := summary(a3, now, now.Unix(), "RestartBusiness")
			switch what {
			case "empty code":
				cm.Data[cm.Name] = strings.ReplaceAll(cm.Data[cm.Name], "DEAD", "")
				s.update(cm, false, false)
			case "skew":
				s.update(summary(a3, now, pod.Status.StartTime.Unix()+2, "RestartBusiness"), false, false)
			case "conflict":
				s.update(summary(a3, now, 0, ""), false, false)
				cm.Name = "cluster-info-device-1"
				cm.Data[cm.Name] = cm.Data["cluster-info-device-0"]
				s.update(cm, false, false)
			}
			at, err := p.Fault(pod, now)
			require.Error(t, err)
			require.True(t, at.IsZero())
		})
	}
}
