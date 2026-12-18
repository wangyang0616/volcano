#!/bin/bash

#
# Copyright 2026 The Volcano Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Always create an isolated cluster. The fake Device Plugin mounts the
# kubelet socket and must never run on a shared cluster.
set -euo pipefail
cd "$(dirname "$0")/../../.."
work=$(mktemp -d)
export CLUSTER_NAME="vc-recovery-$(basename "$work" | tr -cd '[:alnum:]' | tr '[:upper:]' '[:lower:]')"
export KUBECONFIG="$work/kubeconfig"
: "${TAG:?Run make e2e-test-recovery}"
images=("volcanosh/vc-scheduler:$TAG" "volcanosh/vc-controller-manager:$TAG" "volcanosh/vc-webhook-manager:$TAG" "volcanosh/fake-device:vc-recovery-test")

cleanup() {
  if [[ -f "$KUBECONFIG" ]]; then
    kind delete cluster --name "$CLUSTER_NAME"
  fi
  rm -rf -- "$work"
}
trap cleanup EXIT

mkdir "$work/build"
CGO_ENABLED=0 GOOS=linux go build -o "$work/build/fake-device" ./test/e2e/recovery/device
docker build -t "${images[3]}" -f test/e2e/recovery/device/Dockerfile "$work/build"
opts=(--name "$CLUSTER_NAME" --config hack/e2e-kind-config.yaml --kubeconfig "$KUBECONFIG" --wait 3m)
if [[ -n "${KIND_NODE_IMAGE:-}" ]]; then
  opts+=(--image "$KIND_NODE_IMAGE")
fi
kind create cluster "${opts[@]}"
if ! kind load docker-image --name "$CLUSTER_NAME" "${images[@]}"; then
  # Older Kind clients cannot parse containerd v4 configuration.
  docker save -o "$work/images.tar" "${images[@]}"
  for node in $(kind get nodes --name "$CLUSTER_NAME"); do
    docker exec -i "$node" ctr --namespace=k8s.io images import --digests - < "$work/images.tar"
  done
fi

helm install volcano installer/helm/chart/volcano --namespace volcano-system --create-namespace \
  --set basic.image_pull_policy=IfNotPresent --set-string basic.image_tag_version="$TAG" \
  --set-string custom.controller_feature_gates=JobRecovery=true \
  --set-string custom.admission_feature_gates=JobRecovery=true --wait --timeout 3m
kubectl create namespace mindx-dl
kubectl create namespace train
kubectl apply -f test/e2e/recovery/device.yaml
kubectl -n mindx-dl rollout status daemonset/recovery-device --timeout=2m
go test -v -count=1 -timeout=12m -tags=recovery_integration -run '^TestRecoveryKind$' ./pkg/controllers/job
