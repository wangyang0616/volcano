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
			configKeys[name]: `{"pod_name":"demo-worker-1","server_id":"pod-a","host_ip":"10.0.0.3","devices":[{"device_id":"2"},{"device_id":"3"}]}`,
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
			s := NewSource(fake.NewSimpleClientset(), func(node string) { require.Equal(t, "npu-03", node) })
			stop := make(chan struct{})
			defer close(stop)
			go s.Run(stop)
			require.True(t, cache.WaitForCacheSync(stop, s.informer.HasSynced))
			p := Provider{Source: s}
			stamp := now.Add(-time.Second)
			s.update(summary(name, now, stamp.UnixMilli(), "RestartBusiness"), false, false)
			require.Equal(t, stamp, p.Fault(pod, now))
			require.True(t, p.Fault(pod, now.Add(maxAge+time.Second)).IsZero())
			next := pod.DeepCopy()
			next.UID = "pod-b"
			require.Error(t, p.VerifyAllocation(next))
			next.Annotations[configKeys[name]] = strings.ReplaceAll(next.Annotations[configKeys[name]], "pod-a", "pod-b")
			start := metav1.NewTime(now.Add(time.Second))
			next.Status.StartTime = &start
			require.NoError(t, p.VerifyAllocation(next)) // no ClusterD clear required
			// A malformed list is not evidence that the previous fault closed.
			bad := summary(name, now.Add(5*time.Second), 0, "")
			bad.Data[bad.Name] = strings.Replace(bad.Data[bad.Name], "[]", "[{}]", 1)
			s.update(bad, false, false)
			later := now.Add(30 * time.Second)
			s.update(summary(name, later, later.Unix(), "RestartBusiness"), false, false)
			require.True(t, p.Fault(next, later).IsZero(), "new timestamp on a continuous fault must not evict B")
			s.update(summary(name, later.Add(time.Second), 0, ""), false, false)
			s.update(summary(name, later.Add(2*time.Second), later.Unix()+2, "RestartRequest"), false, false)
			require.Equal(t, later.Add(2*time.Second), p.Fault(next, later.Add(2*time.Second)))
			next.Annotations[realKey] = "Ascend910-3,Ascend910-3"
			require.Error(t, p.VerifyAllocation(next))
			require.True(t, p.Fault(next, later).IsZero())
		})
	}
}

func TestRecoveryFaultBaselineAndConflicts(t *testing.T) {
	now := time.Unix(1796176799, 0)
	s := NewSource(fake.NewSimpleClientset(), func(string) {})
	cm := summary(a3, now, now.Unix(), "SeparateNPU")
	s.update(cm, true, false)
	view := s.nodes["npu-03"]
	require.Empty(t, view.active)
	s.update(summary(a3, now.Add(time.Second), now.Unix()+1, "SeparateNPU"), false, false)
	require.Empty(t, view.active)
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
