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
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	"volcano.sh/apis/pkg/apis/helpers"
	"volcano.sh/volcano/pkg/controllers/job/recovery"
)

// Field order and the empty array are part of MindCluster's byte-level checksum.
type resetInfo struct {
	RankList            []int
	UpdateTime          int64
	RetryTime           int32
	FaultFlushing       bool
	GracefulExit        int
	RestartFaultProcess bool
}

func resetData(now time.Time, retries int32) map[string]string {
	b, _ := json.Marshal(resetInfo{RankList: []int{}, UpdateTime: now.Unix(), RetryTime: retries})
	return map[string]string{"reset.json": string(b), "restartType": "podReschedule", "checkCode": fmt.Sprintf("%x", sha256.Sum256(b))}
}

func (*Provider) resetCount(cm *v1.ConfigMap, job *batch.Job) (int32, error) {
	data := []byte(cm.Data["reset.json"])
	var info resetInfo
	if len(cm.Data) != 3 || len(cm.BinaryData) != 0 || !metav1.IsControlledBy(cm, job) || cm.DeletionTimestamp != nil || cm.Labels["reset"] != "true" ||
		cm.Data["restartType"] != "podReschedule" || cm.Data["checkCode"] != fmt.Sprintf("%x", sha256.Sum256(data)) ||
		json.Unmarshal(data, &info) != nil || info.RetryTime < 0 || info.UpdateTime <= 0 ||
		resetData(time.Unix(info.UpdateTime, 0), info.RetryTime)["reset.json"] != string(data) {
		return 0, fmt.Errorf("invalid or foreign reset object %s/%s", cm.Namespace, cm.Name)
	}
	return info.RetryTime, nil
}

func (p *Provider) Initialize(ctx context.Context, job *batch.Job) error {
	return p.writeReset(ctx, job, false)
}

// Cleanup is intentionally separate from OnJobDelete, which also runs on
// ordinary restart. Garbage collection remains the fallback for deleted Jobs.
func (p *Provider) Cleanup(ctx context.Context, job *batch.Job) error {
	if !recovery.Enabled(job) {
		return nil
	}
	plan, err := recovery.Resolve(job)
	if err != nil || !plan.Local() {
		return err
	}
	cms := p.Client.CoreV1().ConfigMaps(job.Namespace)
	cm, err := cms.Get(ctx, "reset-config-"+job.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !metav1.IsControlledBy(cm, job) || cm.DeletionTimestamp != nil {
		return nil
	}
	if _, err := p.resetCount(cm, job); err != nil {
		return err
	}
	if cm.UID == "" || !strings.HasPrefix(cm.Annotations[recovery.ActionAnnotation], string(job.UID)+"/") {
		return fmt.Errorf("unverified reset owner for %s", cm.Name)
	}
	err = cms.Delete(ctx, cm.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &cm.UID, ResourceVersion: &cm.ResourceVersion}})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func (p *Provider) Notify(ctx context.Context, job *batch.Job) error {
	if job.Status.Recovery == nil || job.Status.Recovery.Scope != batch.RecoveryScopePod {
		return fmt.Errorf("no active Pod recovery")
	}
	return p.writeReset(ctx, job, true)
}

func (p *Provider) writeReset(ctx context.Context, job *batch.Job, notify bool) error {
	cms := p.Client.CoreV1().ConfigMaps(job.Namespace)
	name := "reset-config-" + job.Name
	key := recovery.ActionKey(job)
	cm, err := cms.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) && !notify && job.Status.Version == 0 && job.Status.RetryCount == 0 && job.Status.Recovery == nil {
		_, err = cms.Create(ctx, &v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: job.Namespace,
			Labels: map[string]string{"reset": "true"}, Annotations: map[string]string{recovery.ActionAnnotation: key},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, helpers.JobKind)}},
			Data: resetData(time.Now(), 0)}, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	n, err := p.resetCount(cm, job)
	if err != nil {
		return err
	}
	previous := cm.Annotations[recovery.ActionAnnotation]
	fields := strings.Split(previous, "/")
	if len(fields) != 3 || fields[0] != string(job.UID) {
		return fmt.Errorf("unexpected reset owner or action %q", previous)
	}
	version, e1 := strconv.ParseInt(fields[1], 10, 32)
	retry, e2 := strconv.ParseInt(fields[2], 10, 32)
	if e1 != nil || e2 != nil || version < 0 || retry < 0 || version > int64(job.Status.Version) || retry > int64(job.Status.RetryCount) {
		return fmt.Errorf("stale or invalid reset action %q", previous)
	}
	if previous == key {
		if notify && n == 0 {
			return fmt.Errorf("missing reset increment for %s", key)
		}
		return nil
	}
	if notify {
		if version != int64(job.Status.Version) || n == math.MaxInt32 {
			return fmt.Errorf("invalid reset baseline for %s", key)
		}
		n++
	} else {
		// Reconciliation of a healthy group must never undo a local notification.
		if version == int64(job.Status.Version) {
			return nil
		}
		n = 0
	}
	cm.Annotations[recovery.ActionAnnotation] = key
	cm.Data = resetData(time.Now(), n)
	_, err = cms.Update(ctx, cm, metav1.UpdateOptions{})
	if err != nil && notify {
		// A failed response does not imply a failed write. Only an unchanged
		// object permits timeout fallback. Reconcile changed objects afresh.
		live, readErr := cms.Get(ctx, name, metav1.GetOptions{})
		if readErr == nil && live.UID == cm.UID && live.ResourceVersion == cm.ResourceVersion &&
			live.Annotations[recovery.ActionAnnotation] == previous {
			return fmt.Errorf("%w: %w", recovery.ErrNotificationPending, err)
		}
	}
	return err
}
