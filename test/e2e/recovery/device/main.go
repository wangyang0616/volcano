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

// Command device is used only on disposable Kind workers. Allocate exposes
// kubelet's actual choice to the CPU test container, without mounting devices.
package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	api "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

type devicePlugin struct {
	api.UnimplementedDevicePluginServer
	name string
}

func (*devicePlugin) GetDevicePluginOptions(context.Context, *api.Empty) (*api.DevicePluginOptions, error) {
	return &api.DevicePluginOptions{}, nil
}
func (p *devicePlugin) ListAndWatch(_ *api.Empty, stream grpc.ServerStreamingServer[api.ListAndWatchResponse]) error {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	previous := "initial"
	for {
		data, err := os.ReadFile("/tmp/" + p.name + ".unhealthy")
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		unhealthy := strings.TrimSpace(string(data))
		if unhealthy != previous {
			var devices []*api.Device
			for i := 0; i < 8; i++ {
				dev := &api.Device{ID: fmt.Sprintf("%s-%d", p.name, i), Health: api.Healthy}
				if dev.ID == unhealthy {
					dev.Health = api.Unhealthy
				}
				devices = append(devices, dev)
			}
			if err := stream.Send(&api.ListAndWatchResponse{Devices: devices}); err != nil {
				return err
			}
			previous = unhealthy
		}
		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case <-ticker.C:
		}
	}
}
func (*devicePlugin) Allocate(_ context.Context, r *api.AllocateRequest) (*api.AllocateResponse, error) {
	resp := &api.AllocateResponse{}
	for _, c := range r.ContainerRequests {
		resp.ContainerResponses = append(resp.ContainerResponses, &api.ContainerAllocateResponse{
			Envs: map[string]string{"TEST_ALLOCATED_DEVICES": strings.Join(c.DevicesIds, ",")},
		})
	}
	return resp, nil
}

func main() {
	conn, err := grpc.NewClient("unix://"+api.KubeletSocket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close()
	for _, name := range []string{"Ascend910", "npu"} {
		endpoint := "vc-recovery-test-" + name + ".sock"
		path := api.DevicePluginPath + endpoint
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			log.Fatal(err)
		}
		ln, err := net.Listen("unix", path)
		if err != nil {
			log.Fatal(err)
		}
		server := grpc.NewServer()
		api.RegisterDevicePluginServer(server, &devicePlugin{name: name})
		go func() {
			if err := server.Serve(ln); err != nil {
				log.Fatal(err)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_, err = api.NewRegistrationClient(conn).Register(ctx, &api.RegisterRequest{Version: api.Version, Endpoint: endpoint, ResourceName: "huawei.com/" + name})
		cancel()
		if err != nil {
			log.Fatal(err)
		}
		log.Printf("registered %s", name)
	}
	select {}
}
