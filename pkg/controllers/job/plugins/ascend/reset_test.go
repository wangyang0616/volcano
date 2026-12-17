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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	"volcano.sh/volcano/pkg/controllers/job/recovery"
)

func TestRecoveryResetProtocol(t *testing.T) {
	data := resetData(time.Unix(1796176800, 0), 1)
	require.Equal(t, "5118691f29691dced7e9caf52a1c01f96d6be33febcf2401466a5d6b173f0bb5", data["checkCode"])
	ctx := context.Background()
	job := &batch.Job{ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "train", UID: "owner"}}
	p := &Provider{Client: fake.NewSimpleClientset()}
	cms := p.Client.CoreV1().ConfigMaps(job.Namespace)
	read := func() int32 {
		cm, err := cms.Get(ctx, "reset-config-demo", metav1.GetOptions{})
		require.NoError(t, err)
		count, err := p.resetCount(cm, job)
		require.NoError(t, err)
		require.Equal(t, recovery.ActionKey(job), cm.Annotations[recovery.ActionAnnotation])
		return count
	}
	require.NoError(t, p.Initialize(ctx, job))
	require.Zero(t, read())
	job.Status.Recovery = &batch.RecoveryStatus{Scope: batch.RecoveryScopePod}
	job.Status.RetryCount = 1
	require.NoError(t, p.Notify(ctx, job))
	require.NoError(t, p.Notify(ctx, job))
	require.Equal(t, int32(1), read())
	job.Status.RetryCount++
	require.NoError(t, p.Notify(ctx, job))
	require.Equal(t, int32(2), read())
	job.Status.Version++
	job.Status.RetryCount++
	job.Status.Recovery = &batch.RecoveryStatus{Scope: batch.RecoveryScopeJob}
	require.NoError(t, p.Initialize(ctx, job))
	require.Zero(t, read())
	cm, err := cms.Get(ctx, "reset-config-demo", metav1.GetOptions{})
	require.NoError(t, err)
	cm.Data["checkCode"] = "foreign"
	_, err = cms.Update(ctx, cm, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Error(t, p.Initialize(ctx, job))
}
