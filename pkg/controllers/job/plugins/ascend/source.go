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
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/kubernetes/pkg/apis/core/v1/helper"
)

const (
	nodePrefix = "mindx-dl-deviceinfo-"
	skew       = 5 * time.Second
)

var shardName = regexp.MustCompile("^cluster-info-device-[0-9]+$")

type report struct {
	CmName     string
	UpdateTime int64
	DeviceList map[string]string
}
type cardFault struct {
	Type            string `json:"fault_type"`
	Name            string `json:"npu_name"`
	Handling        string `json:"fault_handling"`
	Level           string `json:"fault_level"`
	LargeModelLevel string `json:"large_model_fault_level"`
	Codes           string `json:"fault_code"`
	Times           map[string]struct {
		Time  int64  `json:"fault_time"`
		Level string `json:"fault_level"`
	} `json:"fault_time_and_level_map"`
}

type faultKey struct {
	resource     v1.ResourceName
	device, code string
}

type nodeView struct {
	last  report
	valid map[v1.ResourceName]bool
	// Keep the first occurrence even when ClusterD rewrites the timestamp.
	// A gap in the watch or an invalid record is not a healthy transition.
	open   map[faultKey]time.Time
	active map[faultKey]time.Time
}

// Source only wakes workers. An unavailable ClusterD never stalls the Job cache.
type Source struct {
	informer     cache.SharedIndexInformer
	registration cache.ResourceEventHandlerRegistration
	a3Alias      v1.ResourceName
	mu           sync.RWMutex
	shards       map[string]map[string]report
	owners       map[string]types.UID
	nodes        map[string]*nodeView
	wake         func(string)
}

func configuredA3Alias() v1.ResourceName {
	return v1.ResourceName(os.Getenv("ASCEND_910_RESOURCE_NAME"))
}

func NewSource(client kubernetes.Interface, wake func(string)) (*Source, error) {
	alias := configuredA3Alias()
	if alias != "" && (alias == a5 || !helper.IsExtendedResourceName(alias)) {
		return nil, fmt.Errorf("ASCEND_910_RESOURCE_NAME must be an extended resource name other than %s, got %q", a5, alias)
	}
	s := &Source{a3Alias: alias, owners: map[string]types.UID{}, shards: map[string]map[string]report{}, nodes: map[string]*nodeView{}, wake: wake}
	s.informer = coreinformers.NewFilteredConfigMapInformer(client, "mindx-dl", 0, cache.Indexers{}, func(o *metav1.ListOptions) { o.LabelSelector = "mx-consumer-volcano=true" })
	var err error
	s.registration, err = s.informer.AddEventHandler(cache.ResourceEventHandlerDetailedFuncs{
		AddFunc:    func(obj any, initial bool) { s.update(obj.(*v1.ConfigMap), initial, false) },
		UpdateFunc: func(_, obj any) { s.update(obj.(*v1.ConfigMap), false, false) },
		DeleteFunc: func(obj any) {
			if tomb, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = tomb.Obj
			}
			if cm, ok := obj.(*v1.ConfigMap); ok {
				s.update(cm, false, true)
			}
		},
	})
	return s, err
}

func (s *Source) Run(stop <-chan struct{}) {
	go s.informer.Run(stop)
	// Wait for all initial shards, including conflicting ones, before waking
	// jobs. Never block the normal Job worker on this independent informer.
	if !cache.WaitForCacheSync(stop, s.registration.HasSynced) {
		return
	}
	s.mu.RLock()
	nodes := make([]string, 0, len(s.nodes))
	for node := range s.nodes {
		nodes = append(nodes, node)
	}
	s.mu.RUnlock()
	for _, node := range nodes {
		s.wake(node)
	}
}

func (s *Source) update(cm *v1.ConfigMap, baseline, deleted bool) {
	if !shardName.MatchString(cm.Name) || cm.Namespace != "mindx-dl" {
		return
	}
	var current map[string]report
	if !deleted && cm.Labels["mx-consumer-volcano"] == "true" {
		if json.Unmarshal([]byte(cm.Data[cm.Name]), &current) != nil {
			current = nil
		}
	}
	s.mu.Lock()
	// A tombstone for a previous object must not withdraw its replacement.
	if deleted && s.owners[cm.Name] != cm.UID {
		s.mu.Unlock()
		return
	}
	if deleted {
		delete(s.owners, cm.Name)
	} else {
		s.owners[cm.Name] = cm.UID
	}
	changed := map[string]bool{}
	previous := s.shards[cm.Name]
	for key, r := range previous {
		if !equality.Semantic.DeepEqual(r, current[key]) {
			changed[key] = true
		}
	}
	for key := range current {
		if _, ok := previous[key]; !ok {
			changed[key] = true
		}
	}
	if current == nil {
		delete(s.shards, cm.Name)
	} else {
		s.shards[cm.Name] = current
	}
	for key := range changed {
		if !strings.HasPrefix(key, nodePrefix) {
			continue
		}
		node := strings.TrimPrefix(key, nodePrefix)
		view := s.nodes[node]
		if view == nil {
			view = &nodeView{open: map[faultKey]time.Time{}}
			s.nodes[node] = view
		}
		view.active = nil
		var sample report
		conflict := false
		for _, shard := range s.shards {
			r, ok := shard[key]
			if !ok {
				continue
			}
			if r.CmName != key || r.UpdateTime <= 0 || (sample.UpdateTime > 0 && !equality.Semantic.DeepEqual(sample, r)) {
				conflict = true
				break
			}
			sample = r
		}
		if !conflict && sample.UpdateTime > 0 {
			view.observe(sample)
		}
	}
	s.mu.Unlock()
	if baseline {
		return
	}
	for key := range changed {
		if strings.HasPrefix(key, nodePrefix) {
			s.wake(strings.TrimPrefix(key, nodePrefix))
		}
	}
}

func containsDevice(raw, device string) bool { return slices.Contains(strings.Split(raw, ","), device) }

func (v *nodeView) observe(r report) {
	if r.UpdateTime < v.last.UpdateTime || r.UpdateTime == v.last.UpdateTime && !equality.Semantic.DeepEqual(v.last, r) {
		return
	}
	v.active = map[faultKey]time.Time{}
	v.valid = make(map[v1.ResourceName]bool)
	for resource := range standardDevices {
		name := string(resource)
		unhealthy, ok := r.DeviceList[name+"-Unhealthy"]
		var faults []cardFault
		if !ok || json.Unmarshal([]byte(r.DeviceList[name+"-Fault"]), &faults) != nil || faults == nil {
			continue
		}
		// A partially decoded list (e.g. [{}]) cannot close an open
		// occurrence. Otherwise a rewritten timestamp could evict its replacement.
		if slices.ContainsFunc(faults, func(f cardFault) bool { return f.Name == "" || f.Type == "" }) {
			continue
		}
		v.valid[resource] = true
		seen := map[string]bool{}
		for _, f := range faults {
			seen[f.Name] = true
			if f.Type != "CardUnhealthy" {
				continue
			}
			level := f.Handling
			if level == "" {
				level = f.Level
			}
			if level == "" {
				level = f.LargeModelLevel
			}
			if !containsDevice(unhealthy, f.Name) || level == "" || f.Level != "" && f.Level != level ||
				f.LargeModelLevel != "" && f.LargeModelLevel != level || strings.Trim(f.Codes, " ,") == "" {
				v.active[faultKey{resource: resource, device: f.Name}] = time.Time{}
				continue
			}
			switch level {
			case "RestartBusiness", "RestartRequest", "SeparateNPU", "ManuallySeparateNPU":
			default:
				continue
			}
			for _, code := range strings.Split(f.Codes, ",") {
				code = strings.TrimSpace(code)
				if code == "" {
					continue
				}
				k := faultKey{resource, f.Name, code}
				first, found := v.open[k]
				if !found {
					stamp := f.Times[code].Time
					if stamp > 0 {
						first = time.Unix(stamp, 0)
						if stamp >= 1e12 {
							first = time.UnixMilli(stamp)
						}
						if first.After(time.Unix(r.UpdateTime, 0).Add(skew)) || first.Unix() < v.last.UpdateTime {
							first = time.Time{}
						}
					}
					v.open[k] = first
				}
				// A zero timestamp is ambiguous, not proof of a healthy card.
				v.active[k] = first
			}
		}
		for k := range v.open {
			if k.resource != resource || seen[k.device] || r.UpdateTime <= v.last.UpdateTime {
				continue
			}
			blocked := false
			for field, raw := range r.DeviceList {
				if strings.HasPrefix(field, name+"-") && containsDevice(raw, k.device) {
					blocked = true
					break
				}
			}
			if !blocked {
				delete(v.open, k)
			}
		}
	}
	v.last = r
}

func (p *Provider) Fault(pod *v1.Pod, now time.Time) (time.Time, error) {
	if pod.Spec.NodeName == "" || pod.Status.Phase == v1.PodPending {
		return time.Time{}, nil
	}
	s := p.Source
	if s == nil || !s.registration.HasSynced() {
		return time.Time{}, fmt.Errorf("ClusterD device cache not synchronized")
	}
	a, err := p.assigned(pod)
	if err != nil {
		return time.Time{}, err
	}
	var bound time.Time
	if pod.Status.StartTime != nil {
		bound = pod.Status.StartTime.Time
	}
	for _, cond := range pod.Status.Conditions {
		if cond.Type == v1.PodScheduled && cond.Status == v1.ConditionTrue && cond.LastTransitionTime.Time.After(bound) {
			bound = cond.LastTransitionTime.Time
		}
	}
	if bound.IsZero() {
		return time.Time{}, fmt.Errorf("unknown allocation start")
	}
	var finished time.Time
	for _, status := range pod.Status.ContainerStatuses {
		if t := status.State.Terminated; t != nil && status.Name == a.trainer {
			finished = t.FinishedAt.Time
		}
	}
	if pod.Status.Phase == v1.PodFailed && finished.IsZero() {
		return time.Time{}, fmt.Errorf("unknown container finish time")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	view := s.nodes[pod.Spec.NodeName]
	if view == nil || view.active == nil || !view.valid[a.resource] {
		return time.Time{}, fmt.Errorf("missing, conflicting or invalid ClusterD report for %s on %s", a.resource, pod.Spec.NodeName)
	}
	// ClusterD deduplicates unchanged records. UpdateTime orders samples,
	// it is not a heartbeat. This applies to a restart's initial LIST too.
	if time.Unix(view.last.UpdateTime, 0).After(now.Add(skew)) {
		return time.Time{}, fmt.Errorf("ClusterD report is in the future")
	}
	var earliest time.Time
	var uncertain error
	for key, at := range view.active {
		if key.resource != a.resource || !a.devices.Has(key.device) {
			continue
		}
		if at.IsZero() || at.After(now.Add(skew)) || (at.After(bound) && !at.After(bound.Add(skew))) {
			uncertain = fmt.Errorf("unverified occurrence time for %s on %s", key.device, pod.Spec.NodeName)
			continue
		}
		if !finished.IsZero() && at.After(finished.Add(skew)) {
			continue
		}
		if at.After(bound.Add(skew)) && (earliest.IsZero() || at.Before(earliest)) {
			earliest = at
		}
	}
	if earliest.IsZero() {
		return time.Time{}, uncertain
	}
	return earliest, nil
}
