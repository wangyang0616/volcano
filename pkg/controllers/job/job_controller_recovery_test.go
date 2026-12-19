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

package job

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"

	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	bus "volcano.sh/apis/pkg/apis/bus/v1alpha1"
	scheduling "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	vcfake "volcano.sh/apis/pkg/client/clientset/versioned/fake"
	batchlister "volcano.sh/apis/pkg/client/listers/batch/v1alpha1"
	"volcano.sh/volcano/pkg/controllers/apis"
	jobcache "volcano.sh/volcano/pkg/controllers/cache"
	"volcano.sh/volcano/pkg/controllers/job/plugins/ascend"
	"volcano.sh/volcano/pkg/controllers/job/recovery"
)

type recoveryTest struct {
	t    *testing.T
	ctx  context.Context
	cc   *jobcontroller
	now  time.Time
	kube *fake.Clientset
	vc   *vcfake.Clientset
}

func newRecoveryTest(t *testing.T, steps ...batch.RecoveryStep) *recoveryTest {
	t.Helper()
	return newRecoveryTestWithLayout(t, nil, steps...)
}

func newRecoveryTestWithLayout(t *testing.T, layout *batch.PartitionPolicySpec, steps ...batch.RecoveryStep) *recoveryTest {
	t.Helper()
	replicas := int32(3)
	if layout != nil {
		replicas = layout.TotalPartitions * layout.PartitionSize
	}
	task := batch.TaskSpec{Name: "worker", Replicas: replicas, MinAvailable: &replicas, PartitionPolicy: layout}
	task.Template.Spec = v1.PodSpec{
		RestartPolicy: v1.RestartPolicyNever,
		Volumes:       []v1.Volume{{Name: "reset", VolumeSource: v1.VolumeSource{HostPath: &v1.HostPathVolumeSource{Path: "/user/restore/reset/train.reset-config-demo"}}}},
		Containers: []v1.Container{{Name: "trainer", Image: "trainer", Resources: v1.ResourceRequirements{Limits: v1.ResourceList{"huawei.com/Ascend910": resource.MustParse("1")}},
			VolumeMounts: []v1.VolumeMount{{Name: "reset", MountPath: "/user/restore/reset/config", ReadOnly: true}}}},
	}
	job := &batch.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "train", Name: "demo", UID: "job"},
		Spec: batch.JobSpec{Tasks: []batch.TaskSpec{task}, MaxRetry: 4, MinAvailable: replicas, Plugins: map[string][]string{ascend.Name: {}, "svc": {"--publish-not-ready-addresses=true"}, "hcclrank": {}},
			Policies: []batch.LifecyclePolicy{{Event: bus.PodFailedEvent, Action: bus.RecoverAction, Recovery: &batch.RecoveryPolicy{Steps: steps}}}},
		Status: batch.JobStatus{State: batch.JobState{Phase: batch.Running}}}
	kube := fake.NewSimpleClientset()
	cc := &jobcontroller{kubeClient: kube, recoveryProviders: map[string]recovery.Provider{ascend.Name: &ascend.Provider{Client: kube}}}
	return startTestGroup(t, job, cc, kube)
}

func startTestGroup(t *testing.T, job *batch.Job, cc *jobcontroller, kube *fake.Clientset) *recoveryTest {
	t.Helper()
	task := &job.Spec.Tasks[0]
	pg := cc.newPodGroup(job)
	pg.UID = "group"
	pg.Status.Phase = scheduling.PodGroupRunning
	vc := vcfake.NewSimpleClientset(job, pg)
	cc.vcClient = vc
	h := &recoveryTest{t: t, ctx: context.Background(), cc: cc, now: time.Unix(1800000000, 0), kube: kube, vc: vc}
	h.step() // initialize the provider before the first group
	for i := 0; i < int(task.Replicas); i++ {
		ts := task.DeepCopy()
		ts.Template.Name = task.Name
		p := createJobPod(job, &ts.Template, i, false, pg, ts)
		require.NoError(t, cc.pluginOnPodCreate(job, p))
		p.UID = types.UID(fmt.Sprint("old-", i))
		p.Spec.NodeName = fmt.Sprint("n", i)
		p.Status.Phase = v1.PodRunning
		p.Status.HostIP = fmt.Sprint("10.0.0.", i+1)
		node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: p.Spec.NodeName, UID: types.UID(p.Spec.NodeName)}, Status: v1.NodeStatus{
			Conditions: []v1.NodeCondition{{Type: v1.NodeReady, Status: v1.ConditionTrue}}, Addresses: []v1.NodeAddress{{Type: v1.NodeInternalIP, Address: p.Status.HostIP}}}}
		_, err := kube.CoreV1().Nodes().Create(h.ctx, node, metav1.CreateOptions{})
		require.NoError(t, err)
		_, err = kube.CoreV1().Pods("train").Create(h.ctx, p, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	// Model the UIDs normally assigned by the API server.
	kube.PrependReactor("create", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		p := a.(clienttesting.CreateAction).GetObject().(*v1.Pod)
		p.UID = types.UID("new-" + p.Name + "-" + p.Annotations[batch.JobRetryCountKey])
		return false, nil, nil
	})
	vc.PrependReactor("create", "podgroups", func(a clienttesting.Action) (bool, runtime.Object, error) {
		p := a.(clienttesting.CreateAction).GetObject().(*scheduling.PodGroup)
		p.UID = "next"
		p.Status.Phase = scheduling.PodGroupRunning
		return false, nil, nil
	})
	return h
}

func (h *recoveryTest) job() *batch.Job {
	j, err := h.vc.BatchV1alpha1().Jobs("train").Get(h.ctx, "demo", metav1.GetOptions{})
	require.NoError(h.t, err)
	return j
}
func (h *recoveryTest) pod(i int) *v1.Pod {
	p, err := h.kube.CoreV1().Pods("train").Get(h.ctx, MakePodName("demo", "worker", i), metav1.GetOptions{})
	require.NoError(h.t, err)
	return p
}
func (h *recoveryTest) phase(i int, phase v1.PodPhase) {
	p := h.pod(i)
	p.Status.Phase = phase
	if phase == v1.PodRunning {
		p.Spec.NodeName = fmt.Sprint("n", i)
		p.Status.HostIP = fmt.Sprint("10.0.0.", i+1)
	}
	if phase == v1.PodFailed {
		p.Status.ContainerStatuses = []v1.ContainerStatus{{Name: "trainer", State: v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ExitCode: 1, FinishedAt: metav1.NewTime(h.now)}}}}
	}
	_, err := h.kube.CoreV1().Pods("train").Update(h.ctx, p, metav1.UpdateOptions{})
	require.NoError(h.t, err)
}
func (h *recoveryTest) step() recoveryResult {
	h.t.Helper()
	result, err := h.cc.reconcileRecovery(h.ctx, h.job(), apis.Request{Event: bus.OutOfSyncEvent}, h.now)
	require.NoError(h.t, err)
	return result
}
func (h *recoveryTest) reset() string {
	cm, err := h.kube.CoreV1().ConfigMaps("train").Get(h.ctx, "reset-config-demo", metav1.GetOptions{})
	require.NoError(h.t, err)
	return cm.Data["reset.json"]
}

func TestRecoveryUnlimitedRetries(t *testing.T) {
	h := newRecoveryTest(t, batch.RecoveryStep{Scope: batch.RecoveryScopePod}, batch.RecoveryStep{Scope: batch.RecoveryScopeJob})
	j := h.job()
	j.Spec.MaxRetry = batch.UnlimitedRetries
	_, err := h.vc.BatchV1alpha1().Jobs("train").Update(h.ctx, j, metav1.UpdateOptions{})
	require.NoError(t, err)
	for attempt := 1; attempt <= 5; attempt++ {
		h.phase(1, v1.PodFailed)
		h.step() // commit
		require.Equal(t, int32(attempt), h.job().Status.RetryCount)
		require.Equal(t, batch.RecoveryScopePod, h.job().Status.Recovery.Scope)
		h.step() // delete
		h.step() // replace
		h.phase(1, v1.PodRunning)
		h.step()
		require.Nil(t, h.job().Status.Recovery)
	}
	require.Contains(t, h.reset(), `"RetryTime":5`)
}

func TestRecoverySidecarSignals(t *testing.T) {
	h := newRecoveryTest(t, batch.RecoveryStep{Scope: batch.RecoveryScopePod}, batch.RecoveryStep{Scope: batch.RecoveryScopeJob})
	job := h.job()
	index := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, index.Add(job))
	h.cc.jobLister = batchlister.NewJobLister(index)
	p := h.pod(1)
	// A platform webhook added the helper ahead of the original trainer.
	p.Spec.Containers = append([]v1.Container{{Name: "log"}}, p.Spec.Containers...)
	exit := func(code int32) v1.ContainerState {
		return v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ExitCode: code, FinishedAt: metav1.NewTime(h.now)}}
	}
	running := v1.ContainerState{Running: &v1.ContainerStateRunning{}}
	p.Status.ContainerStatuses = []v1.ContainerStatus{
		{Name: "log", State: exit(13)}, {Name: "trainer", State: running, LastTerminationState: exit(42)},
	}
	update := func() {
		_, err := h.kube.CoreV1().Pods("train").Update(h.ctx, p, metav1.UpdateOptions{})
		require.NoError(t, err)
		h.step()
	}
	update()
	require.Nil(t, h.job().Status.Recovery)
	p.Status.Phase = v1.PodFailed
	p.Status.ContainerStatuses[1].State = exit(0)
	update()
	require.Nil(t, h.job().Status.Recovery)
	p.Status.ContainerStatuses[1].State = exit(42)
	require.Equal(t, int32(42), h.cc.podExitCode(job.Name, p))
	require.Equal(t, int32(13), h.cc.podExitCode("ordinary", p))
	p.Status.Phase = v1.PodRunning
	p.Status.ContainerStatuses[0].State = running
	p.Spec.RestartPolicy = v1.RestartPolicyOnFailure
	update()
	require.Nil(t, h.job().Status.Recovery)
	p.Spec.RestartPolicy = v1.RestartPolicyNever
	update()
	require.Equal(t, batch.RecoveryScopePod, h.job().Status.Recovery.Scope)
	h.step()
	h.step()
	h.phase(1, v1.PodRunning)
	p = h.pod(1)
	p.Spec.Containers = append(p.Spec.Containers, v1.Container{Name: "log"})
	p.Status.ContainerStatuses = []v1.ContainerStatus{{Name: "log", State: running}, {Name: "trainer", State: v1.ContainerState{Waiting: &v1.ContainerStateWaiting{}}}}
	update()
	require.NotNil(t, h.job().Status.Recovery, "a running helper cannot complete recovery")
	p.Status.ContainerStatuses[1].State = exit(1)
	update()
	require.Equal(t, batch.RecoveryScopeJob, h.job().Status.Recovery.Scope)
}

func TestRecoveryBudgetAtFailure(t *testing.T) {
	for _, limit := range []int32{1, 2} {
		h := newRecoveryTest(t, batch.RecoveryStep{Scope: batch.RecoveryScopePod, FallbackOn: []batch.RecoveryFallbackReason{batch.RecoveryNotApplicable}}, batch.RecoveryStep{Scope: batch.RecoveryScopeJob})
		j := h.job()
		j.Spec.MaxRetry = limit
		_, err := h.vc.BatchV1alpha1().Jobs(j.Namespace).Update(h.ctx, j, metav1.UpdateOptions{})
		require.NoError(t, err)
		h.step()
		h.phase(1, v1.PodFailed)
		_, err = h.cc.reconcileRecovery(h.ctx, h.job(), apis.Request{}, h.now)
		if limit == 1 {
			require.ErrorContains(t, err, "RetryLimitReached")
			require.Nil(t, h.job().Status.Recovery)
			require.Zero(t, h.job().Status.RetryCount)
		} else {
			require.NoError(t, err)
			require.Equal(t, batch.RecoveryScopeJob, h.job().Status.Recovery.Scope)
			require.Equal(t, int32(1), h.job().Status.RetryCount)
		}
	}
}

func TestRecoveryInitContainerFailure(t *testing.T) {
	h := newRecoveryTest(t, batch.RecoveryStep{Scope: batch.RecoveryScopePod})
	p := h.pod(1)
	p.Spec.InitContainers = []v1.Container{{Name: "prepare", Image: "prepare"}}
	p.Status.Phase = v1.PodFailed
	p.Status.InitContainerStatuses = []v1.ContainerStatus{{Name: "prepare", State: v1.ContainerState{
		Terminated: &v1.ContainerStateTerminated{ExitCode: 1},
	}}}
	_, err := h.kube.CoreV1().Pods("train").Update(h.ctx, p, metav1.UpdateOptions{})
	require.NoError(t, err)
	h.step()
	require.Nil(t, h.job().Status.Recovery)
	require.Zero(t, h.job().Status.RetryCount)
	require.Equal(t, p.UID, h.pod(1).UID)
}

func TestRecoveryLocalReplay(t *testing.T) {
	h := newRecoveryTest(t, batch.RecoveryStep{Scope: batch.RecoveryScopePod})
	h.phase(2, v1.PodFailed)
	h.phase(1, v1.PodFailed)
	require.True(t, h.step().handled)
	j := h.job()
	require.Equal(t, int32(1), j.Status.RetryCount)
	require.Zero(t, j.Status.Version)
	require.Equal(t, []batch.RecoveryTarget{{Name: "demo-worker-1", UID: "old-1"}, {Name: "demo-worker-2", UID: "old-2"}}, j.Status.Recovery.Targets)
	require.Equal(t, types.UID("old-1"), h.pod(1).UID)
	h.step() // delete only the frozen UIDs
	h.step() // create replacements
	h.step() // pending
	require.Contains(t, h.reset(), `"RetryTime":0`)
	require.Equal(t, "1", h.pod(1).Annotations["hccl/rankIndex"])
	require.Equal(t, types.UID("old-0"), h.pod(0).UID)
	h.phase(1, v1.PodRunning)
	h.phase(2, v1.PodRunning)
	h.step()
	h.step()
	require.Nil(t, h.job().Status.Recovery)
	require.Contains(t, h.reset(), `"RetryTime":1`)
	result, err := h.cc.reconcileRecovery(h.ctx, h.job(), apis.Request{Event: bus.PodFailedEvent, PodName: "demo-worker-1", PodUID: "old-1"}, h.now)
	require.NoError(t, err)
	require.True(t, result.handled)
	require.Equal(t, int32(1), h.job().Status.RetryCount)
	var deletes int
	for _, a := range h.kube.Actions() {
		if a.Matches("delete", "pods") {
			deletes++
			d := a.(clienttesting.DeleteAction)
			require.NotNil(t, d.GetDeleteOptions().Preconditions)
			require.Contains(t, []types.UID{"old-1", "old-2"}, *d.GetDeleteOptions().Preconditions.UID)
		}
	}
	require.Equal(t, 2, deletes)
}

func TestRecoveryRebuildGroup(t *testing.T) {
	for _, local := range []bool{false, true} {
		t.Run(fmt.Sprint("local=", local), func(t *testing.T) {
			steps := []batch.RecoveryStep{{Scope: batch.RecoveryScopeJob}}
			if local {
				steps = append([]batch.RecoveryStep{{Scope: batch.RecoveryScopePod, FallbackOn: []batch.RecoveryFallbackReason{batch.RecoveryNotApplicable}}}, steps...)
			}
			h := newRecoveryTest(t, steps...)
			h.phase(0, v1.PodFailed)
			h.step()
			require.Equal(t, batch.RecoveryScopeJob, h.job().Status.Recovery.Scope)
			require.Equal(t, int32(1), h.job().Status.Version)
			for i := 0; i < 4; i++ {
				h.step()
			}
			for i := 0; i < 3; i++ {
				require.Equal(t, "1", h.pod(i).Annotations[batch.JobVersion])
				h.phase(i, v1.PodRunning)
			}
			h.step()
			require.Nil(t, h.job().Status.Recovery)
			require.Equal(t, int32(1), h.job().Status.RetryCount)
			if local {
				require.Contains(t, h.reset(), `"RetryTime":0`)
			} else {
				cms, err := h.kube.CoreV1().ConfigMaps("train").List(h.ctx, metav1.ListOptions{})
				require.NoError(t, err)
				require.Empty(t, cms.Items)
			}
		})
	}
}

func TestRecoveryFallbackAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name           string
		failure, allow bool
	}{{"pending timeout", false, false}, {"explicit failure", true, true}, {"failure cannot use timeout", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			reasons := []batch.RecoveryFallbackReason{batch.RecoveryTimeout}
			if tc.allow {
				reasons = append(reasons, batch.RecoveryFailure)
			}
			h := newRecoveryTest(t, batch.RecoveryStep{Scope: batch.RecoveryScopePod, FallbackOn: reasons, TimeoutSeconds: ptr.To(int32(20))}, batch.RecoveryStep{Scope: batch.RecoveryScopeJob})
			h.phase(1, v1.PodFailed)
			h.step()
			h.step()
			h.step()
			h.now = h.now.Add(19 * time.Second)
			h.step()
			require.Equal(t, batch.RecoveryScopePod, h.job().Status.Recovery.Scope)
			if tc.failure {
				h.phase(1, v1.PodFailed)
			}
			h.now = h.now.Add(time.Second)
			_, err := h.cc.reconcileRecovery(h.ctx, h.job(), apis.Request{}, h.now)
			if tc.failure && !tc.allow {
				require.ErrorContains(t, err, "without authorized")
				require.Equal(t, int32(1), h.job().Status.RetryCount)
				require.Equal(t, batch.RecoveryScopePod, h.job().Status.Recovery.Scope)
				return
			}
			require.NoError(t, err)
			j := h.job()
			require.Equal(t, int32(2), j.Status.RetryCount)
			require.Equal(t, int32(1), j.Status.Version)
			require.Equal(t, &batch.RecoveryStatus{Scope: batch.RecoveryScopeJob, PodGroupUID: "group"}, j.Status.Recovery)
		})
	}
}

// Embedding the original provider also exercises registration without
// teaching the common policy code any vendor fault formats.
type timedFault struct {
	recovery.Provider
	start time.Time
}

func (p *timedFault) Fault(pod *v1.Pod, _ time.Time) (time.Time, error) {
	if pod.UID == "old-1" {
		return p.start, nil
	}
	return time.Time{}, nil
}

func TestRecoveryFailureBeforeHardware(t *testing.T) {
	for _, hardware := range []bool{true, false} {
		t.Run(fmt.Sprint("hardware=", hardware), func(t *testing.T) {
			h := newRecoveryTest(t, batch.RecoveryStep{Scope: batch.RecoveryScopePod})
			j := h.job()
			j.Spec.Policies[0].Event = bus.PodFaultDetectedEvent
			j.Spec.Policies = append(j.Spec.Policies, batch.LifecyclePolicy{Event: bus.PodFailedEvent, Action: bus.RestartJobAction})
			_, err := h.vc.BatchV1alpha1().Jobs("train").Update(h.ctx, j, metav1.UpdateOptions{})
			require.NoError(t, err)
			h.phase(1, v1.PodFailed)
			require.Equal(t, correlationWindow, h.step().after)
			require.Nil(t, h.job().Status.Recovery)
			if hardware {
				h.now = h.now.Add(time.Second)
				h.cc.recoveryProviders[ascend.Name] = &timedFault{h.cc.recoveryProviders[ascend.Name], h.now}
				require.True(t, h.step().handled)
				require.Equal(t, batch.RecoveryScopePod, h.job().Status.Recovery.Scope)
			} else {
				h.now = h.now.Add(correlationWindow)
				require.True(t, h.step().restart)
				require.Nil(t, h.job().Status.Recovery)
			}
		})
	}
}

// Exercise the informer, node index, real workqueue, policy resolution and
// provider together. The old ClusterD record stays in place throughout.
func TestRecoveryClusterDWorker(t *testing.T) {
	t.Run("watch", func(t *testing.T) { testRecoveryClusterDWorker(t, false) })
	t.Run("restart", func(t *testing.T) { testRecoveryClusterDWorker(t, true) })
}

func testRecoveryClusterDWorker(t *testing.T, restart bool) {
	h := newRecoveryTest(t, batch.RecoveryStep{Scope: batch.RecoveryScopePod})
	cc := h.cc
	j := h.job()
	j.ResourceVersion = "1"
	j.Spec.Policies[0].Events = []bus.Event{bus.PodFaultDetectedEvent, bus.PodFailedEvent}
	j.Spec.Policies[0].Event = ""
	j, err := h.vc.BatchV1alpha1().Jobs("train").Update(h.ctx, j, metav1.UpdateOptions{})
	require.NoError(t, err)
	cc.cache = jobcache.New()
	require.NoError(t, cc.cache.Add(j))
	cc.recorder = record.NewFakeRecorder(10)
	cc.workers = 1
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[any]())
	defer queue.ShutDown()
	cc.queueList = []workqueue.TypedRateLimitingInterface[any]{queue}
	cc.podInformer = informers.NewSharedInformerFactory(h.kube, 0).Core().V1().Pods()
	jobs := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, jobs.Add(j))
	cc.jobLister = batchlister.NewJobLister(jobs)
	require.NoError(t, cc.initRecovery())
	h.now = time.Now().Truncate(time.Second)
	if restart {
		// No new watch event will arrive for this unchanged hour-old report.
		h.now = h.now.Add(-time.Hour)
	}
	assign := func(i int, at time.Time) {
		p := h.pod(i)
		p.Annotations["huawei.com/kltDev"] = "Ascend910-2"
		p.Annotations["huawei.com/AscendReal"] = "Ascend910-2"
		p.Status.HostIP = fmt.Sprint("10.0.0.", i+1)
		start := metav1.NewTime(at)
		p.Status.StartTime = &start
		p.Annotations["ascend.kubectl.kubernetes.io/ascend-910-configuration"] = fmt.Sprintf(`{"server_id":"%s","host_ip":"%s","pod_name":"%s","devices":[{"device_id":"2"}]}`, p.UID, p.Status.HostIP, p.Name)
		_, err := h.kube.CoreV1().Pods("train").Update(h.ctx, p, metav1.UpdateOptions{})
		require.NoError(t, err)
		require.NoError(t, cc.podInformer.Informer().GetStore().Update(p))
	}
	for i := 0; i < 3; i++ {
		assign(i, h.now.Add(-time.Minute))
	}
	stop := make(chan struct{})
	defer close(stop)
	if !restart {
		go cc.runFaultSource(stop)
		require.Eventually(t, func() bool {
			for _, a := range h.kube.Actions() {
				if a.Matches("watch", "configmaps") {
					return true
				}
			}
			return false
		}, 3*time.Second, 10*time.Millisecond)
	}
	payload := fmt.Sprintf(`{"mindx-dl-deviceinfo-n1":{"CmName":"mindx-dl-deviceinfo-n1","UpdateTime":%d,"DeviceList":{"huawei.com/Ascend910-Unhealthy":"Ascend910-2","huawei.com/Ascend910-Fault":"[{\"fault_type\":\"CardUnhealthy\",\"npu_name\":\"Ascend910-2\",\"fault_handling\":\"RestartBusiness\",\"fault_code\":\"DEAD\",\"fault_time_and_level_map\":{\"DEAD\":{\"fault_time\":%d}}}]"}}}`, h.now.Unix(), h.now.Add(-time.Second).UnixMilli())
	cm := &v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cluster-info-device-0", Namespace: "mindx-dl", UID: "shard-uid", Labels: map[string]string{"mx-consumer-volcano": "true"}}, Data: map[string]string{"cluster-info-device-0": payload}}
	_, err = h.kube.CoreV1().ConfigMaps(cm.Namespace).Create(h.ctx, cm, metav1.CreateOptions{})
	require.NoError(t, err)
	if restart {
		go cc.runFaultSource(stop)
	}
	require.Eventually(t, func() bool { return queue.Len() > 0 }, 3*time.Second, 10*time.Millisecond)
	require.True(t, cc.processNextReq(0))
	require.NotNil(t, h.job().Status.Recovery)
	require.Equal(t, []batch.RecoveryTarget{{Name: "demo-worker-1", UID: "old-1"}}, h.job().Status.Recovery.Targets)
	h.step()
	h.step()
	h.phase(1, v1.PodRunning)
	assign(1, h.now)
	h.step()
	require.Nil(t, h.job().Status.Recovery)
	require.False(t, h.step().handled)
	require.Equal(t, int32(1), h.job().Status.RetryCount)
	require.Contains(t, h.reset(), `"RetryTime":1`)
}

func TestRecoveryBlockedBeforeSideEffects(t *testing.T) {
	for _, test := range []string{"rank zero", "budget", "wrong group", "unreachable", "CAS conflict"} {
		t.Run(test, func(t *testing.T) {
			h := newRecoveryTest(t, batch.RecoveryStep{Scope: batch.RecoveryScopePod})
			i := 1
			if test == "rank zero" {
				i = 0
			}
			h.phase(i, v1.PodFailed)
			switch test {
			case "budget":
				j := h.job()
				j.Status.RetryCount = j.Spec.MaxRetry - 1
				_, err := h.vc.BatchV1alpha1().Jobs("train").UpdateStatus(h.ctx, j, metav1.UpdateOptions{})
				require.NoError(t, err)
			case "wrong group":
				pg, err := h.vc.SchedulingV1beta1().PodGroups("train").Get(h.ctx, "demo-job", metav1.GetOptions{})
				require.NoError(t, err)
				pg.OwnerReferences[0].UID = "other"
				_, err = h.vc.SchedulingV1beta1().PodGroups("train").Update(h.ctx, pg, metav1.UpdateOptions{})
				require.NoError(t, err)
			case "unreachable":
				h.step()
				h.phase(i, v1.PodRunning)
				require.NoError(t, h.kube.CoreV1().Nodes().Delete(h.ctx, "n1", metav1.DeleteOptions{}))
			case "CAS conflict":
				h.vc.PrependReactor("update", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, fmt.Errorf("status conflict")
				})
			}
			before := h.job().Status.RetryCount
			_, err := h.cc.reconcileRecovery(h.ctx, h.job(), apis.Request{}, h.now)
			require.Error(t, err)
			require.Equal(t, before, h.job().Status.RetryCount)
			require.Equal(t, types.UID(fmt.Sprint("old-", i)), h.pod(i).UID)
			require.Contains(t, h.reset(), `"RetryTime":0`)
		})
	}
}

func TestRecoveryCleanup(t *testing.T) {
	h := newRecoveryTest(t, batch.RecoveryStep{Scope: batch.RecoveryScopePod})
	cms := h.kube.CoreV1().ConfigMaps("train")
	original, err := cms.Get(h.ctx, "reset-config-demo", metav1.GetOptions{})
	require.NoError(t, err)
	original.UID = "reset-a"
	original.ResourceVersion = "9"
	_, err = cms.Update(h.ctx, original, metav1.UpdateOptions{})
	require.NoError(t, err)
	job := h.job()
	job.Status.State.Phase = batch.Completed
	p := h.cc.recoveryProviders[ascend.Name]
	other := job.DeepCopy()
	other.UID = "other"
	require.NoError(t, p.Cleanup(h.ctx, other))
	require.Contains(t, h.reset(), `"RetryTime":0`)
	require.NoError(t, p.Cleanup(h.ctx, job))
	require.NoError(t, p.Cleanup(h.ctx, job))
	list, err := cms.List(h.ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, list.Items)
}

// Simulate a status update reaching storage while its response is lost.
func TestRecoveryLostCommitResponse(t *testing.T) {
	h := newRecoveryTest(t, batch.RecoveryStep{Scope: batch.RecoveryScopePod})
	h.phase(1, v1.PodFailed)
	lost := true
	h.vc.PrependReactor("update", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if !lost || a.GetSubresource() != "status" {
			return false, nil, nil
		}
		lost = false
		updated := a.(clienttesting.UpdateAction).GetObject()
		if err := h.vc.Tracker().Update(a.GetResource(), updated, a.GetNamespace()); err != nil {
			return true, nil, err
		}
		return true, nil, context.DeadlineExceeded
	})
	_, err := h.cc.reconcileRecovery(h.ctx, h.job(), apis.Request{}, h.now)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, types.UID("old-1"), h.pod(1).UID)
	require.Equal(t, int32(1), h.job().Status.RetryCount)
	h.step()
	h.step()
	h.phase(1, v1.PodRunning)
	h.step()
	require.Nil(t, h.job().Status.Recovery)
	require.Equal(t, int32(1), h.job().Status.RetryCount)
	require.Contains(t, h.reset(), `"RetryTime":1`)
}

type failDuringNotification struct {
	recovery.Provider
	fail func()
}

func (p *failDuringNotification) Notify(ctx context.Context, job *batch.Job) error {
	if err := p.Provider.Notify(ctx, job); err != nil {
		return err
	}
	p.fail()
	return nil
}

func TestRecoveryConcurrentFailure(t *testing.T) {
	h := newRecoveryTest(t, batch.RecoveryStep{Scope: batch.RecoveryScopePod}, batch.RecoveryStep{Scope: batch.RecoveryScopeJob})
	h.phase(1, v1.PodFailed)
	h.step()
	h.step()
	h.step()
	h.phase(1, v1.PodRunning)
	h.cc.recoveryProviders[ascend.Name] = &failDuringNotification{h.cc.recoveryProviders[ascend.Name], func() { h.phase(2, v1.PodFailed) }}
	h.step()
	require.NotNil(t, h.job().Status.Recovery)
	require.Equal(t, batch.RecoveryScopePod, h.job().Status.Recovery.Scope)
	h.step()
	j := h.job()
	require.Equal(t, batch.RecoveryScopeJob, j.Status.Recovery.Scope)
	require.Equal(t, int32(2), j.Status.RetryCount)
	require.Equal(t, int32(1), j.Status.Version)
	require.Contains(t, h.reset(), `"RetryTime":1`)
}

func TestRecoveryUncertainMembershipIsNotFallback(t *testing.T) {
	for _, scenario := range []string{"missing member", "noncanonical rank", "missing label during job cleanup"} {
		t.Run(scenario, func(t *testing.T) {
			h := newRecoveryTest(t, batch.RecoveryStep{Scope: batch.RecoveryScopePod, FallbackOn: []batch.RecoveryFallbackReason{batch.RecoveryNotApplicable}}, batch.RecoveryStep{Scope: batch.RecoveryScopeJob})
			pods := h.kube.CoreV1().Pods("train")
			switch scenario {
			case "missing member":
				h.phase(1, v1.PodFailed)
				require.NoError(t, pods.Delete(h.ctx, h.pod(2).Name, metav1.DeleteOptions{}))
			case "noncanonical rank":
				h.phase(0, v1.PodFailed)
				p := h.pod(0)
				p.Annotations[batch.TaskIndex] = "00"
				p.Annotations["hccl/rankIndex"] = "00"
				_, err := pods.Update(h.ctx, p, metav1.UpdateOptions{})
				require.NoError(t, err)
			case "missing label during job cleanup":
				h.phase(0, v1.PodFailed)
				h.step()
				p := h.pod(0)
				delete(p.Labels, batch.JobNameKey)
				_, err := pods.Update(h.ctx, p, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			before := h.job().Status
			_, err := h.cc.reconcileRecovery(h.ctx, h.job(), apis.Request{}, h.now)
			require.Error(t, err)
			require.Equal(t, before, h.job().Status)
			require.Equal(t, types.UID("old-1"), h.pod(1).UID)
		})
	}
}

func TestRecoveryOldDeletesAndCommands(t *testing.T) {
	h := newRecoveryTest(t, batch.RecoveryStep{Scope: batch.RecoveryScopePod})
	job := h.job()
	h.cc.cache = jobcache.New()
	require.NoError(t, h.cc.cache.Add(job))
	current := h.pod(1)
	require.NoError(t, h.cc.cache.AddPod(current))
	stale := current.DeepCopy()
	stale.UID = "obsolete"
	require.NoError(t, h.cc.cache.DeletePod(stale))
	require.True(t, h.cc.cache.HasPod(current))
	require.False(t, h.cc.cache.HasPod(stale))
	info, err := h.cc.cache.Get("train/demo")
	require.NoError(t, err)
	for _, action := range []bus.Action{bus.AbortJobAction, bus.TerminateJobAction} {
		req := apis.Request{JobUid: "previous-job", Event: bus.CommandIssuedEvent, Action: action}
		require.True(t, h.cc.handleRecovery(info, req, applyPolicies(job, &req)))
		req.JobUid = job.UID
		require.False(t, h.cc.handleRecovery(info, req, applyPolicies(job, &req)))
	}
}

func TestRecoveryInvalidAllocationBeforeNotification(t *testing.T) {
	h := newRecoveryTest(t, batch.RecoveryStep{Scope: batch.RecoveryScopePod})
	job := h.job()
	rule := &job.Spec.Policies[0]
	rule.Event = ""
	rule.Events = []bus.Event{bus.PodFailedEvent, bus.PodFaultDetectedEvent}
	_, err := h.vc.BatchV1alpha1().Jobs("train").Update(h.ctx, job, metav1.UpdateOptions{})
	require.NoError(t, err)
	h.phase(1, v1.PodFailed)
	h.step()
	h.step()
	h.step()
	h.phase(1, v1.PodRunning)
	_, err = h.cc.reconcileRecovery(h.ctx, h.job(), apis.Request{}, h.now)
	require.ErrorContains(t, err, "cannot verify allocation")
	require.Contains(t, h.reset(), `"RetryTime":0`)
	require.NotNil(t, h.job().Status.Recovery)
}

// peerProvider models a vendor whose workers are interchangeable and
// whose fault reports identify the affected allocation by Pod UID.
type peerProvider struct {
	jobOnly bool
	failed  types.UID
}

func (p *peerProvider) Validate(_ *batch.Job, plan recovery.Plan) error {
	if p.jobOnly && plan.Local() {
		return fmt.Errorf("provider supports only Job recovery")
	}
	return nil
}

func (p *peerProvider) Fault(pod *v1.Pod, now time.Time) (time.Time, error) {
	if pod.UID == p.failed {
		return now, nil
	}
	return time.Time{}, nil
}

func (*peerProvider) VerifyPod(*batch.Job, *v1.Pod) error           { return nil }
func (*peerProvider) TrainingContainer(*v1.Pod) string              { return "" }
func (*peerProvider) CanReplace(map[string]*v1.Pod, []*v1.Pod) bool { return true }
func (*peerProvider) VerifyAllocation(*v1.Pod) error                { return nil }
func (*peerProvider) Initialize(context.Context, *batch.Job) error  { return nil }
func (*peerProvider) Notify(context.Context, *batch.Job) error      { return nil }
func (*peerProvider) Cleanup(context.Context, *batch.Job) error     { return nil }

func TestRecoveryPeerProvider(t *testing.T) {
	for _, mode := range []string{"job-only", "peer", "escalate"} {
		t.Run(mode, func(t *testing.T) {
			provider := &peerProvider{jobOnly: mode == "job-only"}
			kube := fake.NewSimpleClientset()
			// Use a stock plugin as the binding in this test's private provider map.
			cc := &jobcontroller{kubeClient: kube, recoveryProviders: map[string]recovery.Provider{"env": provider}}
			rule := batch.LifecyclePolicy{Event: bus.PodFaultDetectedEvent, Action: bus.RecoverAction, Recovery: &batch.RecoveryPolicy{
				Steps: []batch.RecoveryStep{{Scope: batch.RecoveryScopePod}, {Scope: batch.RecoveryScopeJob}},
			}}
			if provider.jobOnly {
				rule.Event = bus.PodFailedEvent
				rule.Recovery.Steps = rule.Recovery.Steps[1:]
			}
			task := batch.TaskSpec{Name: "worker", Replicas: 3}
			task.Template.Spec.Containers = []v1.Container{{Name: "trainer", Image: "trainer"}}
			job := &batch.Job{
				ObjectMeta: metav1.ObjectMeta{Namespace: "train", Name: "demo", UID: "peer-job"},
				Spec:       batch.JobSpec{MaxRetry: 4, MinAvailable: 3, Tasks: []batch.TaskSpec{task}, Plugins: map[string][]string{"env": {}}, Policies: []batch.LifecyclePolicy{rule}},
				Status:     batch.JobStatus{State: batch.JobState{Phase: batch.Running}},
			}
			h := startTestGroup(t, job, cc, kube)
			if provider.jobOnly {
				invalid := job.DeepCopy()
				invalid.Spec.Policies[0].Recovery.Steps[0].Scope = batch.RecoveryScopePod
				_, err := cc.reconcileRecovery(h.ctx, invalid, apis.Request{}, h.now)
				require.ErrorContains(t, err, "provider supports only Job")
				h.phase(0, v1.PodFailed)
				h.step()
			} else {
				provider.failed = h.pod(0).UID
				h.step()
				require.Equal(t, batch.RecoveryScopePod, h.job().Status.Recovery.Scope)
				h.step()
				h.step()
				require.NotEqual(t, provider.failed, h.pod(0).UID)
				require.Equal(t, types.UID("old-1"), h.pod(1).UID)
				if mode == "peer" {
					h.phase(0, v1.PodRunning)
					h.step()
					h.step() // old occurrence is still visible
					require.Nil(t, h.job().Status.Recovery)
					require.Equal(t, int32(1), h.job().Status.RetryCount)
					provider.failed = h.pod(0).UID // new allocation, same slot
					h.step()
					active := h.job().Status.Recovery
					require.NotNil(t, active)
					require.Equal(t, []batch.RecoveryTarget{{Name: "demo-worker-0", UID: provider.failed}}, active.Targets)
					require.Equal(t, int32(2), h.job().Status.RetryCount)
				} else {
					h.phase(0, v1.PodFailed)
					h.step()
					require.Equal(t, int32(2), h.job().Status.RetryCount)
				}
			}
			if mode != "peer" {
				require.Equal(t, batch.RecoveryScopeJob, h.job().Status.Recovery.Scope)
				for range 4 {
					h.step()
				}
				for i := range 3 {
					h.phase(i, v1.PodRunning)
				}
				h.step()
				require.Nil(t, h.job().Status.Recovery)
				require.Equal(t, int32(1), h.job().Status.Version)
			}
			for _, a := range kube.Actions() {
				require.NotEqual(t, "configmaps", a.GetResource().Resource)
			}
			require.NotContains(t, h.pod(0).Annotations, "hccl/rankIndex")
		})
	}
}

func TestRecoveryPluginWithoutRules(t *testing.T) {
	h := newRecoveryTest(t, batch.RecoveryStep{Scope: batch.RecoveryScopeJob})
	job := h.job()
	job.Spec.Policies = []batch.LifecyclePolicy{{Event: bus.PodFailedEvent, Action: bus.RestartJobAction}}
	job.Status.State.Phase = batch.Pending
	h.cc.recorder = record.NewFakeRecorder(5)
	h.cc.workers = 1
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[any]())
	defer queue.ShutDown()
	h.cc.queueList = []workqueue.TypedRateLimitingInterface[any]{queue}
	info := &apis.JobInfo{Job: job}
	for _, action := range []bus.Action{bus.SyncJobAction, bus.RestartJobAction} {
		require.False(t, h.cc.handleRecovery(info, apis.Request{}, &delayAction{action: action}))
	}
	task := job.Spec.Tasks[0].DeepCopy()
	task.Name = "other"
	task.Template.Name = task.Name
	pod := createJobPod(job, &task.Template, 0, false, h.cc.newPodGroup(job), task)
	require.NoError(t, h.cc.pluginOnPodCreate(job, pod))
	for _, env := range pod.Spec.Containers[0].Env {
		require.NotEqual(t, "MINDX_TASK_ID", env.Name)
	}
	require.NoError(t, h.cc.recoveryProviders[ascend.Name].Cleanup(h.ctx, job))
}

func TestRecoveryLossDuringReplacement(t *testing.T) {
	for _, what := range []string{"retained Pod", "PodGroup", "lost label", "foreign group", "no fallback"} {
		t.Run(what, func(t *testing.T) {
			steps := []batch.RecoveryStep{{Scope: batch.RecoveryScopePod}}
			if what != "no fallback" {
				steps = append(steps, batch.RecoveryStep{Scope: batch.RecoveryScopeJob})
			}
			h := newRecoveryTest(t, steps...)
			h.phase(1, v1.PodFailed)
			h.step()
			h.step()
			h.step()
			pods := h.kube.CoreV1().Pods("train")
			groups := h.vc.SchedulingV1beta1().PodGroups("train")
			switch what {
			case "retained Pod":
				require.NoError(t, pods.Delete(h.ctx, h.pod(2).Name, metav1.DeleteOptions{}))
			case "PodGroup", "no fallback":
				require.NoError(t, groups.Delete(h.ctx, "demo-job", metav1.DeleteOptions{}))
			case "lost label":
				p := h.pod(2)
				delete(p.Labels, batch.JobNameKey)
				_, err := pods.Update(h.ctx, p, metav1.UpdateOptions{})
				require.NoError(t, err)
			case "foreign group":
				pg, err := groups.Get(h.ctx, "demo-job", metav1.GetOptions{})
				require.NoError(t, err)
				pg.UID = "different"
				_, err = groups.Update(h.ctx, pg, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			if what == "lost label" || what == "foreign group" || what == "no fallback" {
				_, err := h.cc.reconcileRecovery(h.ctx, h.job(), apis.Request{}, h.now)
				require.Error(t, err)
				require.Equal(t, batch.RecoveryScopePod, h.job().Status.Recovery.Scope)
				return
			}
			h.step()
			require.Equal(t, &batch.RecoveryStatus{Scope: batch.RecoveryScopeJob, PodGroupUID: "group"}, h.job().Status.Recovery)
			require.Equal(t, types.UID("old-0"), h.pod(0).UID)
			for range 4 {
				h.step()
			}
			for i := range 3 {
				h.phase(i, v1.PodRunning)
			}
			h.step()
			require.Nil(t, h.job().Status.Recovery)
			require.Equal(t, int32(2), h.job().Status.RetryCount)
		})
	}
}

func TestRecoveryCompletionTimeout(t *testing.T) {
	for _, what := range []string{"allocation", "notification", "lost response", "no timeout", "foreign reset"} {
		t.Run(what, func(t *testing.T) {
			step := batch.RecoveryStep{Scope: batch.RecoveryScopePod}
			if what != "no timeout" {
				step.TimeoutSeconds = ptr.To(int32(10))
				step.FallbackOn = []batch.RecoveryFallbackReason{batch.RecoveryTimeout}
			}
			h := newRecoveryTest(t, step, batch.RecoveryStep{Scope: batch.RecoveryScopeJob})
			if what == "allocation" {
				j := h.job()
				j.Spec.Policies[0].Event = ""
				j.Spec.Policies[0].Events = []bus.Event{bus.PodFailedEvent, bus.PodFaultDetectedEvent}
				_, err := h.vc.BatchV1alpha1().Jobs("train").Update(h.ctx, j, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			h.phase(1, v1.PodFailed)
			h.step()
			h.step()
			h.step()
			h.phase(1, v1.PodRunning)
			if what == "foreign reset" {
				cms := h.kube.CoreV1().ConfigMaps("train")
				cm, err := cms.Get(h.ctx, "reset-config-demo", metav1.GetOptions{})
				require.NoError(t, err)
				cm.OwnerReferences[0].UID = "other"
				_, err = cms.Update(h.ctx, cm, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			h.kube.PrependReactor("update", "configmaps", func(a clienttesting.Action) (bool, runtime.Object, error) {
				if what == "lost response" {
					require.NoError(t, h.kube.Tracker().Update(a.GetResource(), a.(clienttesting.UpdateAction).GetObject(), a.GetNamespace()))
					return true, nil, context.DeadlineExceeded
				}
				return true, nil, fmt.Errorf("notification failed")
			})
			_, err := h.cc.reconcileRecovery(h.ctx, h.job(), apis.Request{}, h.now)
			require.Error(t, err)
			require.Equal(t, batch.RecoveryScopePod, h.job().Status.Recovery.Scope)
			h.now = h.now.Add(10 * time.Minute)
			_, err = h.cc.reconcileRecovery(h.ctx, h.job(), apis.Request{}, h.now)
			switch what {
			case "no timeout", "foreign reset":
				require.Error(t, err)
				require.Equal(t, batch.RecoveryScopePod, h.job().Status.Recovery.Scope)
			case "lost response":
				require.NoError(t, err)
				require.Nil(t, h.job().Status.Recovery)
				require.Contains(t, h.reset(), `"RetryTime":1`)
			default:
				require.NoError(t, err)
				require.Equal(t, batch.RecoveryScopeJob, h.job().Status.Recovery.Scope)
				require.Equal(t, int32(2), h.job().Status.RetryCount)
			}
		})
	}
}

func TestRecoveryOrdinaryRestartReset(t *testing.T) {
	h := newRecoveryTest(t, batch.RecoveryStep{Scope: batch.RecoveryScopePod})
	h.phase(1, v1.PodFailed)
	h.step()
	h.step()
	h.step()
	h.phase(1, v1.PodRunning)
	h.step()
	require.Contains(t, h.reset(), `"RetryTime":1`)
	j := h.job()
	j.Status.Version++
	j.Status.RetryCount++
	j.Status.State.Phase = batch.Restarting
	_, err := h.vc.BatchV1alpha1().Jobs("train").UpdateStatus(h.ctx, j, metav1.UpdateOptions{})
	require.NoError(t, err)
	pods := h.kube.CoreV1().Pods("train")
	for i := range 3 {
		p := h.pod(i)
		when := metav1.NewTime(h.now)
		p.DeletionTimestamp = &when
		_, err = pods.Update(h.ctx, p, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	require.NoError(t, pods.Delete(h.ctx, h.pod(1).Name, metav1.DeleteOptions{}))
	require.True(t, h.step().handled, "normal sync must not create any new worker while old workers remain")
	require.Contains(t, h.reset(), `"RetryTime":1`)
	for _, i := range []int{0, 2} {
		require.NoError(t, pods.Delete(h.ctx, h.pod(i).Name, metav1.DeleteOptions{}))
	}
	require.False(t, h.step().handled)
	require.Contains(t, h.reset(), `"RetryTime":0`)
}

func TestRecoveryAttributionPendingPreservesPolicy(t *testing.T) {
	h := newRecoveryTest(t, batch.RecoveryStep{Scope: batch.RecoveryScopePod})
	j := h.job()
	j.Spec.Policies[0].Event = bus.PodFaultDetectedEvent
	j.Spec.Policies = append(j.Spec.Policies, batch.LifecyclePolicy{Event: bus.PodFailedEvent, Action: bus.RestartJobAction})
	_, err := h.vc.BatchV1alpha1().Jobs("train").Update(h.ctx, j, metav1.UpdateOptions{})
	require.NoError(t, err)
	rec := record.NewFakeRecorder(10)
	h.cc.recorder = rec
	h.phase(1, v1.PodFailed)
	require.Equal(t, correlationWindow, h.step().after)
	require.Len(t, rec.Events, 1)
	require.Contains(t, <-rec.Events, "AttributionPending")
	h.now = h.now.Add(correlationWindow)
	require.True(t, h.step().restart)
	require.Nil(t, h.job().Status.Recovery)
}

func TestRecoveryCustomResourceTemplate(t *testing.T) {
	h := newRecoveryTest(t, batch.RecoveryStep{Scope: batch.RecoveryScopePod})
	job := h.job()
	plan, err := recovery.Resolve(job)
	require.NoError(t, err)
	tpl := &job.Spec.Tasks[0].Template
	tpl.Spec.Containers[0].Resources.Limits = v1.ResourceList{"lab.example/test-npu": resource.MustParse("1")}
	require.Error(t, h.cc.recoveryProviders[ascend.Name].Validate(job, plan))
	t.Setenv("ASCEND_910_RESOURCE_NAME", "lab.example/test-npu")
	source, err := ascend.NewSource(h.kube, func(string) {})
	require.NoError(t, err)
	p := &ascend.Provider{Source: source}
	require.NoError(t, p.Validate(job, plan))
	limits := tpl.Spec.Containers[0].Resources.Limits
	limits["huawei.com/Ascend910"] = resource.MustParse("1")
	require.Error(t, p.Validate(job, plan), "alias and canonical limit cannot be combined")
	delete(limits, "huawei.com/Ascend910")
	tpl.Annotations = map[string]string{"ascend.kubectl.kubernetes.io/ascend-910-configuration": "untrusted"}
	require.NoError(t, p.Validate(job, plan))
	plan.Hardware = true
	require.ErrorContains(t, p.Validate(job, plan), "reserved")
}

func TestRecoverySharedResetDirectory(t *testing.T) {
	for _, tc := range []struct {
		name     string
		scope    batch.RecoveryScope
		peer     int
		fallback bool
		want     batch.RecoveryScope
	}{
		{"retained peer", batch.RecoveryScopePod, 2, false, ""},
		{"authorized fallback", batch.RecoveryScopePod, 2, true, batch.RecoveryScopeJob},
		{"peer outside partition", batch.RecoveryScopePartition, 1, false, ""},
		{"whole node replaced", batch.RecoveryScopePartition, 2, false, batch.RecoveryScopePartition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := []batch.RecoveryStep{{Scope: tc.scope}}
			if tc.fallback {
				steps[0].FallbackOn = []batch.RecoveryFallbackReason{batch.RecoveryNotApplicable}
				steps = append(steps, batch.RecoveryStep{Scope: batch.RecoveryScopeJob})
			}
			h := newRecoveryTestWithLayout(t, &batch.PartitionPolicySpec{TotalPartitions: 2, PartitionSize: 2}, steps...)
			p, peer := h.pod(3), h.pod(tc.peer)
			p.Spec.NodeName, p.Status.HostIP = peer.Spec.NodeName, peer.Status.HostIP
			_, err := h.kube.CoreV1().Pods("train").Update(h.ctx, p, metav1.UpdateOptions{})
			require.NoError(t, err)
			h.phase(3, v1.PodFailed)
			_, err = h.cc.reconcileRecovery(h.ctx, h.job(), apis.Request{}, h.now)
			status := h.job().Status
			if tc.want == "" {
				require.ErrorContains(t, err, "NotApplicable")
				require.Nil(t, status.Recovery)
				require.Zero(t, status.RetryCount)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, status.Recovery.Scope)
				require.Equal(t, int32(1), status.RetryCount)
			}
			require.Equal(t, peer.UID, h.pod(tc.peer).UID)
			require.Equal(t, p.UID, h.pod(3).UID)
		})
	}
}

func TestRecoveryPartitionTargets(t *testing.T) {
	for _, tc := range []struct {
		name         string
		scope        batch.RecoveryScope
		size         int32
		failed, want []int
	}{
		{"one fault", batch.RecoveryScopePartition, 2, []int{3}, []int{2, 3}},
		{"same partition", batch.RecoveryScopePartition, 2, []int{3, 2}, []int{2, 3}},
		{"multiple partitions", batch.RecoveryScopePartition, 2, []int{6, 3}, []int{2, 3, 6, 7}},
		{"singleton", batch.RecoveryScopePartition, 1, []int{3}, []int{3}},
		{"Pod on partitioned task", batch.RecoveryScopePod, 2, []int{3}, []int{3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			layout := &batch.PartitionPolicySpec{TotalPartitions: 8 / tc.size, PartitionSize: tc.size}
			h := newRecoveryTestWithLayout(t, layout, batch.RecoveryStep{Scope: tc.scope})
			for _, i := range tc.failed {
				h.phase(i, v1.PodFailed)
			}
			var expected []batch.RecoveryTarget
			for _, i := range tc.want {
				p := h.pod(i)
				expected = append(expected, batch.RecoveryTarget{Name: p.Name, UID: p.UID})
			}
			h.step()
			require.Equal(t, &batch.RecoveryStatus{Scope: tc.scope, PodGroupUID: "group", Targets: expected}, h.job().Status.Recovery)
			h.step() // delete
			h.step() // recreate
			for i := range 8 {
				p := h.pod(i)
				require.Equal(t, fmt.Sprint(i/int(tc.size)), p.Labels[batch.TaskPartitionID])
				old := types.UID(fmt.Sprint("old-", i))
				if slices.Contains(tc.want, i) {
					require.NotEqual(t, old, p.UID)
					// Even a fully bound partition must wait for the other targets.
					h.step()
					require.Contains(t, h.reset(), `"RetryTime":0`)
					h.phase(i, v1.PodRunning)
				} else {
					require.Equal(t, old, p.UID)
				}
			}
			h.step()
			h.step()
			j := h.job()
			require.Nil(t, j.Status.Recovery)
			require.Equal(t, int32(1), j.Status.RetryCount)
			require.Zero(t, j.Status.Version)
			require.Contains(t, h.reset(), `"RetryTime":1`)
			writes := 0
			for _, action := range h.kube.Actions() {
				if action.Matches("update", "configmaps") {
					writes++
				}
			}
			require.Equal(t, 1, writes)
		})
	}
}

func TestRecoveryPartitionAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name        string
		failed      []int
		allow, last bool
	}{
		{"healthy Manager in target", []int{1}, false, false},
		{"no partial commit across partitions", []int{1, 3}, true, false},
		{"all partitions", []int{1, 3, 5, 7}, true, false},
		{"last attempt", []int{3}, true, true},
		{"last attempt without permission", []int{3}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step := batch.RecoveryStep{Scope: batch.RecoveryScopePartition}
			if tc.allow {
				step.FallbackOn = []batch.RecoveryFallbackReason{batch.RecoveryNotApplicable}
			}
			h := newRecoveryTestWithLayout(t, &batch.PartitionPolicySpec{TotalPartitions: 4, PartitionSize: 2}, step, batch.RecoveryStep{Scope: batch.RecoveryScopeJob})
			if tc.last {
				j := h.job()
				j.Status.RetryCount = j.Spec.MaxRetry - 2
				_, err := h.vc.BatchV1alpha1().Jobs("train").UpdateStatus(h.ctx, j, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			for _, i := range tc.failed {
				h.phase(i, v1.PodFailed)
			}
			before := h.job().Status.RetryCount
			_, err := h.cc.reconcileRecovery(h.ctx, h.job(), apis.Request{}, h.now)
			j := h.job()
			if tc.allow {
				require.NoError(t, err)
				require.Equal(t, &batch.RecoveryStatus{Scope: batch.RecoveryScopeJob, PodGroupUID: "group"}, j.Status.Recovery)
				require.Equal(t, before+1, j.Status.RetryCount)
				require.Equal(t, int32(1), j.Status.Version)
			} else {
				require.ErrorContains(t, err, "NotApplicable")
				require.Nil(t, j.Status.Recovery)
				require.Equal(t, before, j.Status.RetryCount)
			}
			for i := range 8 {
				require.Equal(t, types.UID(fmt.Sprint("old-", i)), h.pod(i).UID)
			}
			require.Contains(t, h.reset(), `"RetryTime":0`)
		})
	}
}

func TestRecoveryPartitionEvidence(t *testing.T) {
	for _, what := range []string{"missing label", "wrong partition", "missing member", "partial status", "scope mismatch", "replacement label"} {
		t.Run(what, func(t *testing.T) {
			h := newRecoveryTestWithLayout(t, &batch.PartitionPolicySpec{TotalPartitions: 4, PartitionSize: 2},
				batch.RecoveryStep{Scope: batch.RecoveryScopePartition, FallbackOn: []batch.RecoveryFallbackReason{batch.RecoveryNotApplicable, batch.RecoveryFailure}},
				batch.RecoveryStep{Scope: batch.RecoveryScopeJob})
			h.phase(3, v1.PodFailed)
			pods := h.kube.CoreV1().Pods("train")
			switch what {
			case "partial status", "scope mismatch":
				h.step()
				j := h.job()
				if what == "partial status" {
					j.Status.Recovery.Targets = j.Status.Recovery.Targets[1:]
				} else {
					j.Status.Recovery.Scope = batch.RecoveryScopePod
				}
				_, err := h.vc.BatchV1alpha1().Jobs("train").UpdateStatus(h.ctx, j, metav1.UpdateOptions{})
				require.NoError(t, err)
			case "missing member":
				require.NoError(t, pods.Delete(h.ctx, h.pod(2).Name, metav1.DeleteOptions{}))
			default:
				if what == "replacement label" {
					h.step()
					h.step()
					h.step()
					h.phase(2, v1.PodRunning)
					h.phase(3, v1.PodRunning)
				}
				p := h.pod(2)
				if what == "missing label" {
					delete(p.Labels, batch.TaskPartitionID)
				} else {
					p.Labels[batch.TaskPartitionID] = "0"
				}
				_, err := pods.Update(h.ctx, p, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			before := h.job().Status
			h.kube.ClearActions()
			_, err := h.cc.reconcileRecovery(h.ctx, h.job(), apis.Request{}, h.now)
			require.Error(t, err)
			require.Equal(t, before, h.job().Status)
			for _, a := range h.kube.Actions() {
				require.False(t, a.Matches("delete", "pods"))
			}
			require.Contains(t, h.reset(), `"RetryTime":0`)
		})
	}
}

func TestRecoveryPartitionReplay(t *testing.T) {
	h := newRecoveryTestWithLayout(t, &batch.PartitionPolicySpec{TotalPartitions: 4, PartitionSize: 2},
		batch.RecoveryStep{Scope: batch.RecoveryScopePartition, FallbackOn: []batch.RecoveryFallbackReason{batch.RecoveryTimeout}, TimeoutSeconds: ptr.To(int32(60))},
		batch.RecoveryStep{Scope: batch.RecoveryScopeJob})
	h.phase(3, v1.PodFailed)
	h.step()
	intent := h.job().Status.Recovery
	require.Equal(t, []batch.RecoveryTarget{{Name: "demo-worker-2", UID: "old-2"}, {Name: "demo-worker-3", UID: "old-3"}}, intent.Targets)
	// A new leader sees the first delete already committed.
	require.NoError(t, h.kube.CoreV1().Pods("train").Delete(h.ctx, h.pod(2).Name, metav1.DeleteOptions{}))
	h.cc = &jobcontroller{kubeClient: h.kube, vcClient: h.vc, recoveryProviders: h.cc.recoveryProviders}
	h.now = h.now.Add(10 * time.Second)
	h.step()
	// Lose the first create response after persistence.
	lost := false
	h.kube.PrependReactor("create", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if lost {
			return false, nil, nil
		}
		lost = true
		p := a.(clienttesting.CreateAction).GetObject().(*v1.Pod)
		p.UID = "first-replacement"
		require.NoError(t, h.kube.Tracker().Create(a.GetResource(), p, a.GetNamespace()))
		return true, nil, context.DeadlineExceeded
	})
	_, err := h.cc.reconcileRecovery(h.ctx, h.job(), apis.Request{}, h.now)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	h.step()
	require.Equal(t, intent, h.job().Status.Recovery)
	require.Equal(t, types.UID("first-replacement"), h.pod(2).UID)
	h.phase(2, v1.PodRunning)
	h.step()
	require.Contains(t, h.reset(), `"RetryTime":0`)
	h.phase(3, v1.PodRunning)
	h.step()
	require.Nil(t, h.job().Status.Recovery)
	require.Equal(t, int32(1), h.job().Status.RetryCount)
	require.Contains(t, h.reset(), `"RetryTime":1`)
	// A later failure in the same slot must target the replacement UIDs.
	h.phase(3, v1.PodFailed)
	h.step()
	require.Equal(t, types.UID("first-replacement"), h.job().Status.Recovery.Targets[0].UID)
	require.Equal(t, int32(2), h.job().Status.RetryCount)
}

func TestRecoveryPartitionNewFailure(t *testing.T) {
	for _, authorize := range []bool{true, false} {
		t.Run(fmt.Sprint("failure=", authorize), func(t *testing.T) {
			step := batch.RecoveryStep{Scope: batch.RecoveryScopePartition}
			if !authorize {
				step.FallbackOn = []batch.RecoveryFallbackReason{batch.RecoveryTimeout}
				step.TimeoutSeconds = ptr.To(int32(5))
			}
			h := newRecoveryTestWithLayout(t, &batch.PartitionPolicySpec{TotalPartitions: 4, PartitionSize: 2}, step, batch.RecoveryStep{Scope: batch.RecoveryScopeJob})
			h.phase(3, v1.PodFailed)
			h.step()
			intent := h.job().Status.Recovery
			h.phase(6, v1.PodFailed)
			h.now = h.now.Add(10 * time.Second)
			_, err := h.cc.reconcileRecovery(h.ctx, h.job(), apis.Request{}, h.now)
			j := h.job()
			if authorize {
				require.NoError(t, err)
				require.Equal(t, &batch.RecoveryStatus{Scope: batch.RecoveryScopeJob, PodGroupUID: "group"}, j.Status.Recovery)
				require.Equal(t, int32(2), j.Status.RetryCount)
			} else {
				require.ErrorContains(t, err, "without authorized")
				require.Equal(t, intent, j.Status.Recovery)
				require.Equal(t, int32(1), j.Status.RetryCount)
			}
		})
	}
}

func TestRecoveryPartitionPeerProvider(t *testing.T) {
	provider := &peerProvider{failed: "old-1"}
	kube := fake.NewSimpleClientset()
	cc := &jobcontroller{kubeClient: kube, recoveryProviders: map[string]recovery.Provider{"env": provider}}
	task := batch.TaskSpec{Name: "worker", Replicas: 4, PartitionPolicy: &batch.PartitionPolicySpec{PartitionSize: 2, TotalPartitions: 2}}
	task.Template.Spec.Containers = []v1.Container{{Name: "trainer", Image: "trainer"}}
	rule := batch.LifecyclePolicy{Event: bus.PodFaultDetectedEvent, Action: bus.RecoverAction, Recovery: &batch.RecoveryPolicy{Steps: []batch.RecoveryStep{{Scope: batch.RecoveryScopePartition}}}}
	job := &batch.Job{ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "train", UID: "peer-job"},
		Spec:   batch.JobSpec{MaxRetry: 2, MinAvailable: 4, Tasks: []batch.TaskSpec{task}, Plugins: map[string][]string{"env": {}}, Policies: []batch.LifecyclePolicy{rule}},
		Status: batch.JobStatus{State: batch.JobState{Phase: batch.Running}}}
	h := startTestGroup(t, job, cc, kube)
	h.step()
	require.Equal(t, []batch.RecoveryTarget{{Name: "demo-worker-0", UID: "old-0"}, {Name: "demo-worker-1", UID: "old-1"}}, h.job().Status.Recovery.Targets)
	h.step()
	h.step()
	h.phase(0, v1.PodRunning)
	h.phase(1, v1.PodRunning)
	h.step()
	require.Nil(t, h.job().Status.Recovery)
	require.Equal(t, types.UID("old-2"), h.pod(2).UID)
	for _, a := range kube.Actions() {
		require.NotEqual(t, "configmaps", a.GetResource().Resource)
	}
}
