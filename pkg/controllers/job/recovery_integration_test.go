//go:build recovery_integration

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
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	admission "k8s.io/api/admissionregistration/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	cfgapi "k8s.io/client-go/tools/clientcmd/api"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	bus "volcano.sh/apis/pkg/apis/bus/v1alpha1"
	scheduling "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	vcclient "volcano.sh/apis/pkg/client/clientset/versioned"
	vcinformers "volcano.sh/apis/pkg/client/informers/externalversions"
	"volcano.sh/volcano/cmd/webhook-manager/app/options"
	"volcano.sh/volcano/pkg/controllers/framework"
	"volcano.sh/volcano/pkg/features"
	_ "volcano.sh/volcano/pkg/webhooks/admission/jobs/mutate"
	_ "volcano.sh/volcano/pkg/webhooks/admission/jobs/validate"
	"volcano.sh/volcano/pkg/webhooks/router"
)

const a3ResourceAlias = "lab.example/test-npu"

// Use a private API server, real Job webhooks, controller informers and
// scheduler. Only kubelet and vendor reports are simulated by this test.
func TestRecoveryControlPlane(t *testing.T) {
	t.Setenv("ASCEND_910_RESOURCE_NAME", a3ResourceAlias)
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.JobRecovery, true)
	ctx, cancel := context.WithCancel(context.Background())
	cluster := envtest.Environment{UseExistingCluster: ptr.To(false), CRDDirectoryPaths: []string{"../../../config/crd/volcano/bases"}, ErrorIfCRDPathMissing: true}
	cfg, err := cluster.Start()
	require.NoError(t, err)
	defer func() { require.NoError(t, cluster.Stop()) }()
	defer cancel()
	cfg.QPS, cfg.Burst = 100, 200
	kube := kubernetes.NewForConfigOrDie(cfg)
	vc := vcclient.NewForConfigOrDie(cfg)
	for _, ns := range []string{"train", "mindx-dl"} {
		_, err = kube.CoreV1().Namespaces().Create(ctx, &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	queue, err := vc.SchedulingV1beta1().Queues().Create(ctx, &scheduling.Queue{ObjectMeta: metav1.ObjectMeta{Name: "default"}, Spec: scheduling.QueueSpec{Weight: 1}}, metav1.CreateOptions{})
	require.NoError(t, err)
	queue.Status.State = scheduling.QueueStateOpen
	_, err = vc.SchedulingV1beta1().Queues().UpdateStatus(ctx, queue, metav1.UpdateOptions{})
	require.NoError(t, err)
	for i := 1; i <= 4; i++ {
		name := fmt.Sprintf("worker-%d", i)
		n, err := kube.CoreV1().Nodes().Create(ctx, &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{v1.LabelHostname: name}}}, metav1.CreateOptions{})
		require.NoError(t, err)
		cap := v1.ResourceList{v1.ResourceCPU: resource.MustParse("8"), v1.ResourceMemory: resource.MustParse("16Gi"), v1.ResourcePods: resource.MustParse("100"), "huawei.com/Ascend910": resource.MustParse("8"), "huawei.com/npu": resource.MustParse("8")}
		cap[a3ResourceAlias] = resource.MustParse("8")
		n.Status = v1.NodeStatus{Conditions: []v1.NodeCondition{{Type: v1.NodeReady, Status: v1.ConditionTrue}}, Capacity: cap, Allocatable: cap, Addresses: []v1.NodeAddress{{Type: v1.NodeInternalIP, Address: fmt.Sprintf("10.2.0.%d", i)}}}
		n, err = kube.CoreV1().Nodes().UpdateStatus(ctx, n, metav1.UpdateOptions{})
		require.NoError(t, err)
		// envtest has no node lifecycle controller to remove the initial NotReady taint.
		n.Spec.Taints = nil
		_, err = kube.CoreV1().Nodes().Update(ctx, n, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	cc := &jobcontroller{}
	vf := vcinformers.NewSharedInformerFactory(vc, 0)
	require.NoError(t, cc.Initialize(&framework.ControllerOption{VolcanoClient: vc, KubeClient: kube, SharedInformerFactory: informers.NewSharedInformerFactory(kube, 0), VCSharedInformerFactory: vf, WorkerNum: 2, MaxRequeueNum: 5}))
	go cc.Run(ctx.Done())
	defer func() {
		for _, q := range cc.queueList {
			q.ShutDown()
		}
		cc.commandQueue.ShutDown()
		cc.errTasks.ShutDown()
	}()
	stopWebhooks := startRecoveryAdmissions(t, ctx, cc)
	defer stopWebhooks()
	stopScheduler := startRecoveryScheduler(t, cfg)
	defer stopScheduler()
	runRecoveryScenarios(t, ctx, kube, vc, false)
}

// TestRecoveryKind must only be run through the isolated Kind test runner.
func TestRecoveryKind(t *testing.T) {
	path := os.Getenv("KUBECONFIG")
	name := os.Getenv("CLUSTER_NAME")
	require.True(t, strings.HasPrefix(name, "vc-recovery-"))
	raw, err := clientcmd.LoadFromFile(path)
	require.NoError(t, err)
	require.Equal(t, "kind-"+name, raw.CurrentContext)
	cfg, err := clientcmd.BuildConfigFromFlags("", path)
	require.NoError(t, err)
	api, err := url.Parse(cfg.Host)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", api.Hostname())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kube := kubernetes.NewForConfigOrDie(cfg)
	vc := vcclient.NewForConfigOrDie(cfg)
	require.Eventually(t, func() bool {
		nodes, err := kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		if err != nil {
			return false
		}
		count := 0
		for _, node := range nodes.Items {
			a, b := node.Status.Allocatable["huawei.com/Ascend910"], node.Status.Allocatable["huawei.com/npu"]
			if a.Value() == 8 && b.Value() == 8 {
				count++
			}
		}
		return count == 4
	}, 60*time.Second, time.Second)
	runRecoveryScenarios(t, ctx, kube, vc, true)
}

func runRecoveryScenarios(t *testing.T, ctx context.Context, kube kubernetes.Interface, vc vcclient.Interface, kind bool) {
	var sample batch.Job
	raw, err := os.ReadFile("../../../example/job-recovery/ascend.yaml")
	require.NoError(t, err)
	require.NoError(t, yaml.UnmarshalStrict(raw, &sample))
	sample.Spec.Tasks[0].Template.Spec.TerminationGracePeriodSeconds = ptr.To(int64(0))
	jobs := vc.BatchV1alpha1().Jobs("train")
	// Wait for the API server's webhook configuration informer.
	require.Eventually(t, func() bool {
		dry, err := jobs.Create(ctx, sample.DeepCopy(), metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		if err != nil {
			t.Log(err)
			return false
		}
		_, ok := dry.Spec.Plugins["svc"]
		return ok
	}, 10*time.Second, 300*time.Millisecond)
	invalid := sample.DeepCopy()
	invalid.Spec.Policies[0].Recovery = nil
	_, err = jobs.Create(ctx, invalid, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	require.ErrorContains(t, err, "Recover")
	invalid = sample.DeepCopy()
	invalid.Spec.MaxRetry = -2
	_, err = jobs.Create(ctx, invalid, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	require.ErrorContains(t, err, "maxRetry")
	scenarios := []string{
		"local", "group", "fallback", "ordinary", "plugin-only", "failure", "timeout", "a3", "a5", "mixed", "group-card", "double",
		"partition-local", "partition-card", "partition-fallback", "partition-failure", "partition-timeout",
	}
	if !kind { // The Kind device plugin advertises only the two standard names.
		scenarios = append(scenarios, "a3-alias")
	}
	for _, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
			// Each case uses its own namespace and Job-specific reset path.
			job := sample.DeepCopy()
			// Exercise inferred roles, including a defaulted task name, on real creates.
			switch scenario {
			case "local":
				job.Spec.Tasks[0].Name = "trainer"
			case "partition-local":
				job.Spec.Tasks[0].Name = "train-group"
				job.Spec.Plugins["hcclrank"] = []string{}
			case "group":
				job.Spec.Tasks[0].Name = "master"
			case "a3-alias":
				job.Spec.Tasks[0].Name = ""
			}
			mode, partition := strings.CutPrefix(scenario, "partition-")
			if partition {
				task := &job.Spec.Tasks[0]
				job.Spec.MinAvailable, task.Replicas, task.MinAvailable = 4, 4, ptr.To(int32(4))
				task.PartitionPolicy = &batch.PartitionPolicySpec{TotalPartitions: 2, PartitionSize: 2, MinPartitions: 2}
				job.Spec.Policies[0].Recovery.Steps[0].Scope = batch.RecoveryScopePartition
			}
			if kind {
				configureCPUTrainer(job, mode)
			}
			task := &job.Spec.Tasks[0]
			switch scenario {
			case "local":
				job.Spec.MinAvailable = 2
				c := task.Template.Spec.Containers[0]
				task.Template.Spec.InitContainers = []v1.Container{{Name: "prepare", Image: c.Image, ImagePullPolicy: c.ImagePullPolicy, Command: []string{"sh", "-c", "exit 0"}}}
			case "mixed":
				task.MinAvailable = ptr.To(int32(2))
				job.Spec.MaxRetry = batch.UnlimitedRetries
			case "double", "partition-card":
				// A pending replacement must still delay reset after the gang minimum is met.
				job.Spec.MinAvailable, task.MinAvailable = 2, ptr.To(int32(2))
				if partition {
					task.PartitionPolicy.MinPartitions = 1
				}
			case "plugin-only", "partition-timeout":
				job.Spec.MaxRetry = batch.UnlimitedRetries
			}
			job.Namespace = scenario
			_, err := kube.CoreV1().Namespaces().Create(ctx, &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: scenario}}, metav1.CreateOptions{})
			require.NoError(t, err)
			job.Spec.Tasks[0].Template.Spec.Volumes[0].HostPath.Path = "/user/restore/reset/" + scenario + ".reset-config-demo"
			policy := &job.Spec.Policies[0]
			policy.Events = nil
			policy.Event = bus.PodFailedEvent
			groupOnly := scenario == "group" || scenario == "group-card"
			if groupOnly {
				policy.Recovery.Steps = policy.Recovery.Steps[1:]
				spec := &task.Template.Spec
				spec.Subdomain = "existing"
				spec.Volumes, spec.Containers[0].VolumeMounts = nil, nil
				if scenario == "group" {
					spec.Containers[0].Resources.Limits = nil
				} else {
					spec.RestartPolicy = v1.RestartPolicyOnFailure
				}
			}
			hardware := scenario == "a3" || scenario == "a5" || scenario == "mixed" || scenario == "group-card" || scenario == "double" || scenario == "partition-card"
			if scenario == "a3-alias" {
				hardware = true
				job.Spec.Tasks[0].Template.Spec.Containers[0].Resources.Limits = v1.ResourceList{a3ResourceAlias: resource.MustParse("8")}
			}
			local := mode == "local" || hardware && !groupOnly
			if hardware {
				policy.Event = bus.PodFaultDetectedEvent
			}
			if scenario == "a5" {
				job.Spec.Plugins["svc"] = []string{"--publish-not-ready-addresses=true"}
				job.Spec.Tasks[0].Name = "accelerator"
				job.Spec.Plugins["hcclrank"] = []string{"--worker=accelerator"}
				job.Spec.Tasks[0].Template.Spec.Containers[0].Resources.Limits = v1.ResourceList{"huawei.com/npu": resource.MustParse("8")}
			}
			if mode == "timeout" {
				policy.Recovery.Steps[0].TimeoutSeconds = ptr.To(int32(4))
			}
			if scenario == "ordinary" || scenario == "mixed" {
				policy.Event = bus.PodFaultDetectedEvent
				job.Spec.Policies = append(job.Spec.Policies, batch.LifecyclePolicy{Event: bus.PodFailedEvent, Action: bus.RestartJobAction})
			}
			if scenario == "plugin-only" {
				job.Spec.Policies = []batch.LifecyclePolicy{{Event: bus.PodFailedEvent, Action: bus.RestartJobAction}}
			}
			sidecars := scenario == "local" || scenario == "partition-card" || scenario == "group-card" || scenario == "a3-alias"
			if sidecars {
				c := task.Template.Spec.Containers[0]
				log := v1.Container{Name: "log", Image: c.Image, ImagePullPolicy: c.ImagePullPolicy, Command: []string{"sh", "-c", "sleep 600"}}
				monitor := log
				monitor.Name = "monitor"
				task.Template.Spec.Containers = []v1.Container{log, c, monitor}
			}
			jobs := vc.BatchV1alpha1().Jobs(scenario)
			wantLimit := job.Spec.MaxRetry
			job, err = jobs.Create(ctx, job, metav1.CreateOptions{})
			require.NoError(t, err)
			require.Equal(t, wantLimit, job.Spec.MaxRetry)
			if groupOnly {
				require.NotContains(t, job.Spec.Plugins, "svc")
				require.NotContains(t, job.Spec.Plugins, "hcclrank")
			} else {
				require.Equal(t, []string{"--publish-not-ready-addresses=true"}, job.Spec.Plugins["svc"])
				require.Contains(t, job.Spec.Plugins, "hcclrank")
			}
			taskName := job.Spec.Tasks[0].Name
			podName := func(i int) string { return MakePodName(job.Name, taskName, i) }
			pods := kube.CoreV1().Pods(scenario)
			pgName := job.Name + "-" + string(job.UID)
			getPG := func() types.UID {
				pg, err := vc.SchedulingV1beta1().PodGroups(scenario).Get(ctx, pgName, metav1.GetOptions{})
				require.NoError(t, err)
				require.Equal(t, job.Spec.MinAvailable, pg.Spec.MinMember)
				require.Equal(t, *job.Spec.Tasks[0].MinAvailable, pg.Spec.MinTaskMember[taskName])
				return pg.UID
			}
			// Simulate kubelet status updates only after actual scheduler binding.
			waitFor := func(retry int32) map[string]*v1.Pod {
				t.Helper()
				found := map[string]*v1.Pod{}
				require.Eventually(t, func() bool {
					list, err := pods.List(ctx, metav1.ListOptions{})
					if err != nil {
						return false
					}
					current := map[string]*v1.Pod{}
					for i := range list.Items {
						p := &list.Items[i]
						if p.Spec.NodeName == "" || p.DeletionTimestamp != nil || p.Status.Phase == v1.PodFailed {
							continue
						}
						if kind {
							if c := testTrainer(p); p.Status.Phase != v1.PodRunning || c == nil || !c.Ready {
								continue
							}
							if hardware && p.Annotations["huawei.com/AscendReal"] == "" {
								if _, err := assignTestDevices(ctx, kube, p, scenario, true); err != nil {
									t.Log(err)
								}
								continue
							}
						} else if p.Status.Phase != v1.PodRunning {
							if mode == "timeout" && p.Annotations[batch.JobRetryCountKey] == "1" {
								continue
							}
							if hardware {
								p, err = assignTestDevices(ctx, kube, p, scenario, false)
								if err != nil {
									t.Log(err)
									continue
								}
							}
							p.Status.Phase = v1.PodRunning
							p.Status.StartTime = ptr.To(metav1.Now())
							p.Status.ContainerStatuses = []v1.ContainerStatus{{Name: "trainer", Image: "example.invalid/trainer:taskd", ImageID: "test", ContainerID: "test://" + string(p.UID), Ready: true, State: v1.ContainerState{Running: &v1.ContainerStateRunning{StartedAt: metav1.Now()}}}}
							if sidecars {
								for _, name := range []string{"monitor", "log"} {
									c := p.Status.ContainerStatuses[0]
									c.Name = name
									p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, c)
								}
							}
							if mode == "failure" && p.Annotations[batch.JobRetryCountKey] == "1" {
								setTestFailure(p)
							}
							if p, err = pods.UpdateStatus(ctx, p, metav1.UpdateOptions{}); err != nil {
								continue
							}
						}
						current[p.Name] = p
					}
					cur, err := jobs.Get(ctx, job.Name, metav1.GetOptions{})
					if err != nil || len(current) != int(job.Spec.Tasks[0].Replicas) || cur.Status.Recovery != nil || cur.Status.RetryCount != retry || cur.Status.State.Phase != batch.Running {
						return false
					}
					found = current
					return true
				}, 40*time.Second, 200*time.Millisecond)
				for i := 0; i < int(job.Spec.Tasks[0].Replicas); i++ {
					p := found[podName(i)]
					require.NotNil(t, p)
					if scenario == "local" {
						require.Len(t, p.Spec.InitContainers, 1)
						require.Equal(t, "prepare", p.Spec.InitContainers[0].Name)
					}
					require.Equal(t, taskName, p.Annotations[batch.TaskSpecKey])
					if sidecars {
						require.Len(t, p.Spec.Containers, 3)
						for _, c := range p.Spec.Containers {
							hasID := false
							for _, env := range c.Env {
								if env.Name == "MINDX_TASK_ID" {
									hasID = true
									require.Equal(t, string(job.UID), env.Value)
								}
							}
							require.Equal(t, !groupOnly && c.Name == "trainer", hasID)
						}
					}
					if groupOnly {
						require.NotContains(t, p.Annotations, "hccl/rankIndex")
						require.Equal(t, "existing", p.Spec.Subdomain)
						continue
					}
					require.Equal(t, fmt.Sprint(i), p.Annotations["hccl/rankIndex"])
					require.Equal(t, podName(i), p.Spec.Hostname)
					require.Equal(t, job.Name, p.Spec.Subdomain)
				}
				return found
			}
			original := waitFor(0)
			initialPG := getPG()
			target := podName(1)
			if scenario == "fallback" {
				target = podName(0)
			} else if partition && mode != "fallback" {
				// Worker 1 shares its partition with the healthy Manager.
				target = podName(3)
			}
			bad := original[target]
			faulted := []*v1.Pod{bad}
			if scenario == "double" {
				faulted = append(faulted, original[podName(2)])
			}
			// Device health, the occurrence timestamp and publication of the
			// ClusterD summary are separate signals. Wait for the kubelet's
			// capacity update before starting the failure correlation window.
			var occurrence time.Time
			if hardware {
				for _, p := range faulted {
					time.Sleep(time.Until(p.Status.StartTime.Add(6 * time.Second)))
					t.Cleanup(func() { setCardHealth(t, ctx, kube, p, scenario, kind, true) })
					setCardHealth(t, ctx, kube, p, scenario, kind, false)
				}
				occurrence = time.Now()
			}
			if !hardware || scenario == "mixed" {
				if kind {
					_, err := execInPod(ctx, bad, "touch", "/tmp/fail")
					require.NoError(t, err)
					if scenario == "mixed" {
						require.Eventually(t, func() bool {
							p, e := pods.Get(ctx, bad.Name, metav1.GetOptions{})
							return e == nil && p.UID == bad.UID && p.Status.Phase == v1.PodFailed
						}, 12*time.Second, 100*time.Millisecond)
					}
				} else {
					setTestFailure(bad)
					_, err = pods.UpdateStatus(ctx, bad, metav1.UpdateOptions{})
					require.NoError(t, err)
				}
			}
			var shard *v1.ConfigMap
			if hardware {
				if scenario == "mixed" {
					time.Sleep(400 * time.Millisecond)
					waiting, err := jobs.Get(ctx, job.Name, metav1.GetOptions{})
					require.NoError(t, err)
					require.Zero(t, waiting.Status.RetryCount)
				}
				shard = reportCardFault(t, ctx, kube, faulted, scenario, occurrence)
				if scenario == "double" || partition {
					// Leave one replacement pending until capacity is restored.
					expected := faulted
					if partition {
						expected = []*v1.Pod{original[podName(2)], bad}
					}
					require.Eventually(t, func() bool {
						cur, e := jobs.Get(ctx, job.Name, metav1.GetOptions{})
						if e != nil || cur.Status.Recovery == nil || cur.Status.Recovery.Scope != policy.Recovery.Steps[0].Scope || len(cur.Status.Recovery.Targets) != 2 || cur.Status.RetryCount != 1 {
							return false
						}
						pending := false
						for i, old := range expected {
							p, err := pods.Get(ctx, old.Name, metav1.GetOptions{})
							if err != nil || p.UID == old.UID || cur.Status.Recovery.Targets[i].UID != old.UID {
								return false
							}
							pending = pending || p.Spec.NodeName == ""
						}
						return pending
					}, 25*time.Second, 200*time.Millisecond)
					cm, err := kube.CoreV1().ConfigMaps(scenario).Get(ctx, "reset-config-demo", metav1.GetOptions{})
					require.NoError(t, err)
					require.Contains(t, cm.Data["reset.json"], `"RetryTime":0`)
					setCardHealth(t, ctx, kube, faulted[len(faulted)-1], scenario, kind, true)
				}
			}
			retry := int32(1)
			if mode == "failure" || mode == "timeout" {
				retry = 2
			}
			next := waitFor(retry)
			if hardware {
				if !partition {
					require.NotEqual(t, bad.Spec.NodeName, next[target].Spec.NodeName)
				}
				// Replay the unchanged fault after replacement. No clear is sent.
				shard.Annotations = map[string]string{"test-replay": "true"}
				_, err = kube.CoreV1().ConfigMaps("mindx-dl").Update(ctx, shard, metav1.UpdateOptions{})
				require.NoError(t, err)
				require.Never(t, func() bool {
					live, e := jobs.Get(ctx, job.Name, metav1.GetOptions{})
					return e != nil || live.Status.Recovery != nil || live.Status.RetryCount != retry
				}, time.Second, 100*time.Millisecond)
			}
			cur, err := jobs.Get(ctx, job.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, job.UID, cur.UID)
			for name, p := range original {
				if scenario == "a3-alias" {
					require.Contains(t, next[name].Spec.Containers[1].Resources.Limits, v1.ResourceName(a3ResourceAlias))
				}
				if partition {
					require.NotEmpty(t, p.Labels[batch.TaskPartitionID])
					require.Equal(t, p.Labels[batch.TaskPartitionID], next[name].Labels[batch.TaskPartitionID])
				}
				if local && name != target && !((scenario == "double" || partition) && name == podName(2)) {
					require.Equal(t, p.UID, next[name].UID)
					require.Equal(t, testTrainer(p).ContainerID, testTrainer(next[name]).ContainerID)
					require.Equal(t, testTrainer(p).RestartCount, testTrainer(next[name]).RestartCount)
				} else {
					require.NotEqual(t, p.UID, next[name].UID)
				}
			}
			cm, err := kube.CoreV1().ConfigMaps(scenario).Get(ctx, "reset-config-demo", metav1.GetOptions{})
			if local {
				require.Equal(t, initialPG, getPG())
				require.Zero(t, cur.Status.Version)
				require.NoError(t, err)
				require.Contains(t, cm.Data["reset.json"], `"RetryTime":1`)
			} else {
				require.NotEqual(t, initialPG, getPG())
				require.Equal(t, int32(1), cur.Status.Version)
				if groupOnly || scenario == "plugin-only" {
					require.ErrorContains(t, err, "not found")
				} else {
					require.NoError(t, err)
					require.Contains(t, cm.Data["reset.json"], `"RetryTime":0`)
				}
			}
			if scenario == "mixed" {
				// A subsequent business failure must restart the group with
				// RetryTime zero, even after a successful local notification.
				if kind {
					_, err = execInPod(ctx, next[target], "touch", "/tmp/fail")
				} else {
					setTestFailure(next[target])
					_, err = pods.UpdateStatus(ctx, next[target], metav1.UpdateOptions{})
				}
				require.NoError(t, err)
				restarted := waitFor(2)
				require.NotEqual(t, initialPG, getPG())
				for name, p := range restarted {
					require.NotEqual(t, next[name].UID, p.UID)
					require.Equal(t, "1", p.Annotations[batch.JobVersion])
				}
				reset, err := kube.CoreV1().ConfigMaps(scenario).Get(ctx, "reset-config-demo", metav1.GetOptions{})
				require.NoError(t, err)
				require.Contains(t, reset.Data["reset.json"], `"RetryTime":0`)
			}
			// Request termination through the command path so the next group has capacity.
			_, err = vc.BusV1alpha1().Commands(scenario).Create(ctx, &bus.Command{ObjectMeta: metav1.ObjectMeta{GenerateName: "finish-"}, Action: string(bus.TerminateJobAction), TargetObject: &metav1.OwnerReference{APIVersion: "batch.volcano.sh/v1alpha1", Kind: "Job", Name: job.Name, UID: job.UID}}, metav1.CreateOptions{})
			require.NoError(t, err)
			require.Eventually(t, func() bool { ps, err := pods.List(ctx, metav1.ListOptions{}); return err == nil && len(ps.Items) == 0 }, 15*time.Second, 200*time.Millisecond)
		})
		if t.Failed() {
			break
		}
	}
}

func testTrainer(p *v1.Pod) *v1.ContainerStatus {
	for i := range p.Status.ContainerStatuses {
		if p.Status.ContainerStatuses[i].Name == "trainer" {
			return &p.Status.ContainerStatuses[i]
		}
	}
	return nil
}

func setTestFailure(p *v1.Pod) {
	if len(p.Spec.Containers) == 1 {
		p.Status.Phase = v1.PodFailed
	}
	c := testTrainer(p)
	c.State = v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ExitCode: 42, FinishedAt: metav1.Now()}}
	c.Ready = false
}

func simulatedCard(scenario string) (string, string) {
	if scenario == "a5" {
		return "npu", "ascend-npu-configuration"
	}
	return "Ascend910", "ascend-910-configuration"
}

func assignTestDevices(ctx context.Context, kube kubernetes.Interface, p *v1.Pod, scenario string, kind bool) (*v1.Pod, error) {
	prefix, key := simulatedCard(scenario)
	node, err := kube.CoreV1().Nodes().Get(ctx, p.Spec.NodeName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	ip := node.Status.Addresses[0].Address
	var assigned []string
	if kind {
		actual, err := execInPod(ctx, p, "printenv", "TEST_ALLOCATED_DEVICES")
		if err != nil {
			return nil, err
		}
		assigned = strings.Split(strings.TrimSpace(actual), ",")
		ip = p.Status.HostIP
	} else {
		for i := 0; i < 8; i++ {
			assigned = append(assigned, fmt.Sprintf("%s-%d", prefix, i))
		}
	}
	ids := strings.Join(assigned, ",")
	var devices []map[string]string
	for _, id := range assigned {
		devices = append(devices, map[string]string{"device_id": strings.TrimPrefix(id, prefix+"-")})
	}
	data, err := json.Marshal(map[string]any{"pod_name": p.Name, "server_id": p.UID, "host_ip": ip, "devices": devices})
	if err != nil {
		return nil, err
	}
	p.Annotations["huawei.com/kltDev"] = ids
	p.Annotations["huawei.com/AscendReal"] = ids
	p.Annotations["ascend.kubectl.kubernetes.io/"+key] = string(data)
	p, err = kube.CoreV1().Pods(p.Namespace).Update(ctx, p, metav1.UpdateOptions{})
	if err != nil {
		return nil, err
	}
	p.Status.HostIP = ip
	return p, nil
}

func setCardHealth(t *testing.T, ctx context.Context, kube kubernetes.Interface, p *v1.Pod, scenario string, kind, healthy bool) {
	t.Helper()
	prefix, _ := simulatedCard(scenario)
	if kind {
		setDeviceHealth(t, ctx, kube, p.Spec.NodeName, prefix, healthy)
		return
	}
	node, err := kube.CoreV1().Nodes().Get(ctx, p.Spec.NodeName, metav1.GetOptions{})
	require.NoError(t, err)
	count := "7"
	if healthy {
		count = "8"
	}
	name := v1.ResourceName("huawei.com/" + prefix)
	if scenario == "a3-alias" {
		name = a3ResourceAlias
	}
	node.Status.Allocatable[name] = resource.MustParse(count)
	_, err = kube.CoreV1().Nodes().UpdateStatus(ctx, node, metav1.UpdateOptions{})
	require.NoError(t, err)
}

func reportCardFault(t *testing.T, ctx context.Context, kube kubernetes.Interface, faulted []*v1.Pod, scenario string, stamp time.Time) *v1.ConfigMap {
	t.Helper()
	prefix, _ := simulatedCard(scenario)
	name := "huawei.com/" + prefix
	reports := map[string]any{}
	for _, p := range faulted {
		key := "mindx-dl-deviceinfo-" + p.Spec.NodeName
		detail := fmt.Sprintf(`[{"fault_type":"CardUnhealthy","npu_name":"%s-2","fault_handling":"RestartBusiness","fault_code":"%s","fault_time_and_level_map":{"%s":{"fault_time":%d}}}]`, prefix, p.UID, p.UID, stamp.UnixMilli())
		reports[key] = map[string]any{"CmName": key, "UpdateTime": stamp.Unix(), "DeviceList": map[string]string{name + "-Unhealthy": prefix + "-2", name + "-Fault": detail}}
	}
	raw, err := json.Marshal(reports)
	require.NoError(t, err)
	shard := "cluster-info-device-0"
	cms := kube.CoreV1().ConfigMaps("mindx-dl")
	cm, err := cms.Create(ctx, &v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: shard, Labels: map[string]string{"mx-consumer-volcano": "true"}}, Data: map[string]string{shard: string(raw)}}, metav1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cms.Delete(ctx, shard, metav1.DeleteOptions{})) })
	return cm
}

func startRecoveryAdmissions(t *testing.T, ctx context.Context, cc *jobcontroller) func() {
	mux := http.NewServeMux()
	server := httptest.NewTLSServer(mux)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	client := cc.kubeClient.AdmissionregistrationV1()
	require.NoError(t, router.ForEachAdmission(&options.Config{EnabledAdmission: "/jobs/mutate,/jobs/validate"}, func(s *router.AdmissionService) error {
		mux.HandleFunc(s.Path, s.Handler)
		s.Config.KubeClient = cc.kubeClient
		s.Config.VolcanoClient = cc.vcClient
		s.Config.SchedulerNames = []string{"volcano"}
		s.Config.QueueLister = cc.queueLister
		link := admission.WebhookClientConfig{URL: ptr.To(server.URL + s.Path), CABundle: ca}
		none := admission.SideEffectClassNone
		if s.MutatingConfig != nil {
			spec := s.MutatingConfig.DeepCopy()
			spec.Name = "recover-mutate"
			h := &spec.Webhooks[0]
			h.ClientConfig = link
			h.SideEffects = &none
			h.AdmissionReviewVersions = []string{"v1"}
			_, err := client.MutatingWebhookConfigurations().Create(ctx, spec, metav1.CreateOptions{})
			return err
		}
		spec := s.ValidatingConfig.DeepCopy()
		spec.Name = "recover-validate"
		h := &spec.Webhooks[0]
		h.ClientConfig = link
		h.SideEffects = &none
		h.AdmissionReviewVersions = []string{"v1"}
		_, err := client.ValidatingWebhookConfigurations().Create(ctx, spec, metav1.CreateOptions{})
		return err
	}))
	return server.Close
}

func startRecoveryScheduler(t *testing.T, cfg *rest.Config) func() {
	dir := t.TempDir()
	conf := cfgapi.NewConfig()
	conf.Clusters["test"] = &cfgapi.Cluster{Server: cfg.Host, CertificateAuthorityData: cfg.CAData}
	conf.AuthInfos["test"] = &cfgapi.AuthInfo{ClientCertificateData: cfg.CertData, ClientKeyData: cfg.KeyData}
	conf.Contexts["test"] = &cfgapi.Context{Cluster: "test", AuthInfo: "test"}
	conf.CurrentContext = "test"
	path := filepath.Join(dir, "config")
	require.NoError(t, clientcmd.WriteToFile(*conf, path))
	binary := os.Getenv("RECOVERY_SCHEDULER")
	if binary == "" {
		binary = filepath.Join(dir, "vc-scheduler")
		build := exec.Command("go", "build", "-buildvcs=false", "-o", binary, "./cmd/scheduler")
		build.Dir = "../../.."
		output, err := build.CombinedOutput()
		require.NoError(t, err, "%s", output)
	}
	cmd := exec.Command(binary, "--kubeconfig="+path, "--leader-elect=false", "--scheduler-conf=../../../installer/helm/chart/volcano/config/volcano-scheduler.conf", "--schedule-period=200ms", "--listen-address=127.0.0.1:0")
	cmd.Env = append(os.Environ(), "DEBUG_SOCKET_DIR="+dir)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())
	return func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }
}

// Use a fresh CPU process on every replacement. There are no test hooks
// in the controller and no writes to Job status from the Kind harness.
func configureCPUTrainer(job *batch.Job, scenario string) {
	spec := &job.Spec.Tasks[0].Template.Spec
	spec.TerminationGracePeriodSeconds = ptr.To(int64(1))
	c := &spec.Containers[0]
	c.Image = "volcanosh/fake-device:vc-recovery-test"
	c.ImagePullPolicy = v1.PullNever
	c.Command = []string{"sh", "-ec", "while [ ! -f /tmp/fail ]; do sleep 0.2; done; exit 42"}
	attempt := v1.EnvVar{Name: "ATTEMPT", ValueFrom: &v1.EnvVarSource{FieldRef: &v1.ObjectFieldSelector{FieldPath: "metadata.annotations['volcano.sh/job-retry-count']"}}}
	switch scenario {
	case "failure":
		c.Env = []v1.EnvVar{attempt}
		c.Command[2] = "if [ \"$ATTEMPT\" = 1 ]; then exit 42; fi; " + c.Command[2]
	case "timeout":
		spec.InitContainers = []v1.Container{{Name: "wait", Image: c.Image, ImagePullPolicy: v1.PullNever, Env: []v1.EnvVar{attempt}, Command: []string{"sh", "-ec", "if [ \"$ATTEMPT\" = 1 ]; then sleep 120; fi"}}}
	}
}

func execInPod(ctx context.Context, p *v1.Pod, command ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	args := []string{"--kubeconfig", os.Getenv("KUBECONFIG"), "--context", "kind-" + os.Getenv("CLUSTER_NAME"), "-n", p.Namespace, "exec", p.Name}
	if len(p.Spec.Containers) > 1 {
		args = append(args, "-c", "trainer")
	}
	args = append(args, "--")
	out, err := exec.CommandContext(ctx, "kubectl", append(args, command...)...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("exec on %s: %w: %s", p.Name, err, out)
	}
	return string(out), nil
}

func setDeviceHealth(t *testing.T, ctx context.Context, kube kubernetes.Interface, node, prefix string, healthy bool) {
	t.Helper()
	list, err := kube.CoreV1().Pods("mindx-dl").List(ctx, metav1.ListOptions{LabelSelector: "app=recovery-device", FieldSelector: "spec.nodeName=" + node})
	require.NoError(t, err)
	require.Len(t, list.Items, 1)
	device := prefix + "-2"
	want := int64(7)
	if healthy {
		device = ""
		want = 8
	}
	_, err = execInPod(ctx, &list.Items[0], "sh", "-ec", `printf %s "$1" > "/tmp/$2.unhealthy"`, "sh", device, prefix)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		n, err := kube.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
		if err != nil {
			return false
		}
		size := n.Status.Allocatable[v1.ResourceName("huawei.com/"+prefix)]
		return size.Value() == want
	}, 40*time.Second, 300*time.Millisecond)
}
