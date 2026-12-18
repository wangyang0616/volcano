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
	"maps"
	"regexp"
	"strconv"
	"strings"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
)

type deviceNames struct {
	prefix, annotation string
}

var defaultDevices = map[v1.ResourceName]deviceNames{
	a3: {"Ascend910-", "ascend.kubectl.kubernetes.io/ascend-910-configuration"},
	a5: {"npu-", "ascend.kubectl.kubernetes.io/ascend-npu-configuration"},
}

// Use the Device Plugin's field names and inherit omitted values from Ascend.
// Only the administrator can name an allocation annotation, never a Job.
func deviceMapping(raw string) (map[v1.ResourceName]deviceNames, error) {
	if raw == "" {
		return defaultDevices, nil
	}
	var entries []struct {
		ResourceType         string
		DevicePublicType     *string
		DevicePublicNamePre  *string
		PodConfigurationName *string
	}
	if err := json.Unmarshal([]byte(raw), &entries); err != nil || len(entries) != 1 {
		return nil, fmt.Errorf("ASCEND_DEVICE_NAME_CUSTOMIZATION requires one Ascend910 entry")
	}
	e := entries[0]
	resource := ptr.Deref(e.DevicePublicType, a3)
	prefix := ptr.Deref(e.DevicePublicNamePre, defaultDevices[a3].prefix)
	annotation := ptr.Deref(e.PodConfigurationName, defaultDevices[a3].annotation)
	if e.ResourceType != "Ascend910" || resource == a5 || !strings.Contains(resource, "/") ||
		len(validation.IsQualifiedName(resource)) != 0 || !regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9-]{1,15}$`).MatchString(prefix) ||
		len(validation.IsQualifiedName(annotation)) != 0 || annotation == realKey ||
		annotation == kubeKey || annotation == defaultDevices[a5].annotation {
		return nil, fmt.Errorf("invalid Ascend910 device name customization")
	}
	devices := maps.Clone(defaultDevices)
	devices[v1.ResourceName(resource)] = deviceNames{prefix, annotation}
	return devices, nil
}

type allocation struct {
	resource v1.ResourceName
	devices  sets.Set[string]
}

// Only whole cards with the same unambiguous physical IDs in all three
// Device Plugin records are supported. Do not infer an A5 logical mapping.
func (p *Provider) assigned(pod *v1.Pod) (allocation, error) {
	invalid := fmt.Errorf("cannot verify allocation for %s/%s (%s)", pod.Namespace, pod.Name, pod.UID)
	if pod.UID == "" || pod.Spec.NodeName == "" || pod.Status.HostIP == "" || len(pod.Spec.Containers) != 1 {
		return allocation{}, invalid
	}
	name, count := p.deviceResource(pod.Spec.Containers[0])
	names := p.devices()[name]
	var config struct {
		Pod     string `json:"pod_name"`
		UID     string `json:"server_id"`
		Host    string `json:"host_ip"`
		Devices []struct {
			ID string `json:"device_id"`
		} `json:"devices"`
	}
	if name == "" {
		return allocation{}, fmt.Errorf("%w: expected one supported device resource", invalid)
	}
	if json.Unmarshal([]byte(pod.Annotations[names.annotation]), &config) != nil ||
		config.Pod != pod.Name || config.UID != string(pod.UID) || config.Host != pod.Status.HostIP || int64(len(config.Devices)) != count {
		return allocation{}, fmt.Errorf("%w: missing or inconsistent %s", invalid, names.annotation)
	}
	ids := sets.New[string]()
	for _, dev := range config.Devices {
		n, err := strconv.ParseUint(dev.ID, 10, 32)
		if err != nil || strconv.FormatUint(n, 10) != dev.ID {
			return allocation{}, invalid
		}
		ids.Insert(names.prefix + dev.ID)
	}
	if int64(ids.Len()) != count {
		return allocation{}, invalid
	}
	for _, key := range []string{kubeKey, realKey} {
		values := strings.Split(pod.Annotations[key], ",")
		if len(values) != ids.Len() || !ids.Equal(sets.New(values...)) {
			return allocation{}, fmt.Errorf("%w: %s does not match %s", invalid, key, names.annotation)
		}
	}
	return allocation{name, ids}, nil
}

func (p *Provider) VerifyAllocation(pod *v1.Pod) error {
	_, err := p.assigned(pod)
	return err
}
