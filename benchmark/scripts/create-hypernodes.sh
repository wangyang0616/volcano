#!/usr/bin/env bash
# create-hypernodes.sh — Create HyperNode CRs for topology-aware scheduling
#
# MUST be run AFTER Volcano is installed (the HyperNode CRD comes from Volcano).
#
# Usage:
#   ./scripts/create-hypernodes.sh                             # 4 racks / 2 spines (defaults)
#   TOPOLOGY_RACKS=8 TOPOLOGY_SPINES=4 ./scripts/create-hypernodes.sh
#
# Environment variables:
#   TOPOLOGY_RACKS    - Number of rack-level domains (tier 1). Default: 4
#   TOPOLOGY_SPINES   - Number of spine-level domains (tier 2). Default: 2
#   RACKS_PER_SPINE   - Racks per spine. Default: ceil(TOPOLOGY_RACKS / TOPOLOGY_SPINES)
#   TOPOLOGY_ROOT_NAME - Optional tier-3 HyperNode containing all spines
#
# Topology layout (TOPOLOGY_RACKS=4, TOPOLOGY_SPINES=2):
#   spine-0 (tier 2)
#   ├── rack-0 (tier 1) — selects nodes with label topology-rack=rack-0
#   ├── rack-1 (tier 1) — selects nodes with label topology-rack=rack-1
#   spine-1 (tier 2)
#   ├── rack-2 (tier 1) — selects nodes with label topology-rack=rack-2
#   └── rack-3 (tier 1) — selects nodes with label topology-rack=rack-3
#
# Prerequisites:
#   - Volcano installed (so that topology.volcano.sh CRD exists)
#   - KWOK nodes created with topology labels (via create-kwok-nodes.sh ENABLE_TOPOLOGY=true)

source "$(dirname "$0")/common.sh"
require_cmd kubectl

if [[ ! "${TOPOLOGY_RACKS}" =~ ^[1-9][0-9]*$ || ! "${TOPOLOGY_SPINES}" =~ ^[1-9][0-9]*$ ]]; then
    log_error "TOPOLOGY_RACKS and TOPOLOGY_SPINES must be positive integers"
    exit 1
fi
RACKS_PER_SPINE="${RACKS_PER_SPINE:-$(( (TOPOLOGY_RACKS + TOPOLOGY_SPINES - 1) / TOPOLOGY_SPINES ))}"
if [[ ! "${RACKS_PER_SPINE}" =~ ^[1-9][0-9]*$ ]] || (( (TOPOLOGY_RACKS + RACKS_PER_SPINE - 1) / RACKS_PER_SPINE != TOPOLOGY_SPINES )); then
    log_error "TOPOLOGY_SPINES must equal ceil(TOPOLOGY_RACKS / RACKS_PER_SPINE)"
    exit 1
fi
TOPOLOGY_ROOT_NAME="${TOPOLOGY_ROOT_NAME:-}"

# Verify HyperNode CRD exists
function verify_crd() {
    if ! kubectl get crd hypernodes.topology.volcano.sh >/dev/null 2>&1; then
        log_error "HyperNode CRD (hypernodes.topology.volcano.sh) not found."
        log_error "Please install Volcano first (make install-volcano) before creating HyperNodes."
        exit 1
    fi
}

# Create HyperNode CRs for topology-aware scheduling
function create_hypernode_topology() {
    log_info "Creating HyperNode topology: ${TOPOLOGY_RACKS} rack HyperNodes + ${TOPOLOGY_SPINES} spine HyperNodes"

    # Create tier-1 HyperNodes (racks) — each groups nodes by label
    for ((rack_idx = 0; rack_idx < TOPOLOGY_RACKS; rack_idx++)); do
        cat <<EOF | kubectl apply -f -
apiVersion: topology.volcano.sh/v1alpha1
kind: HyperNode
metadata:
  name: rack-${rack_idx}
spec:
  tier: 1
  tierName: rack
  members:
    - type: Node
      selector:
        labelMatch:
          matchLabels:
            type: kwok
            topology-rack: "rack-${rack_idx}"
EOF
    done

    # Create tier-2 HyperNodes (spines) — each groups racks
    for ((spine = 0; spine < TOPOLOGY_SPINES; spine++)); do
        local members=""
        local first_rack=$(( spine * RACKS_PER_SPINE ))
        local last_rack=$(( first_rack + RACKS_PER_SPINE ))
        if (( last_rack > TOPOLOGY_RACKS )); then
            last_rack=${TOPOLOGY_RACKS}
        fi
        for ((rack_idx = first_rack; rack_idx < last_rack; rack_idx++)); do
            members="${members}
    - type: HyperNode
      selector:
        exactMatch:
          name: rack-${rack_idx}"
        done
        cat <<EOF | kubectl apply -f -
apiVersion: topology.volcano.sh/v1alpha1
kind: HyperNode
metadata:
  name: spine-${spine}
spec:
  tier: 2
  tierName: spine
  members:${members}
EOF
    done

    if [[ -n "${TOPOLOGY_ROOT_NAME}" ]]; then
        local root_members=""
        for ((spine = 0; spine < TOPOLOGY_SPINES; spine++)); do
            root_members="${root_members}
    - type: HyperNode
      selector:
        exactMatch:
          name: spine-${spine}"
        done
        cat <<EOF | kubectl apply -f -
apiVersion: topology.volcano.sh/v1alpha1
kind: HyperNode
metadata:
  name: ${TOPOLOGY_ROOT_NAME}
spec:
  tier: 3
  tierName: root
  members:${root_members}
EOF
    fi

    log_info "HyperNode topology creation complete"
}

# Main
verify_crd
create_hypernode_topology
