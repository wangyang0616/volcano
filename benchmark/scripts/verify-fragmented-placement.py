#!/usr/bin/env python3
"""Check bound SubJob topology and per-node NPU accounting from API snapshots."""

import argparse
import collections
import json
from pathlib import Path


def items(path):
    return json.loads(Path(path).read_text())["items"]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--nodes", required=True)
    parser.add_argument("--background-pods", required=True)
    parser.add_argument("--job-pods", required=True)
    parser.add_argument("--resource", default="example.com/npu")
    parser.add_argument("--expected-job-pods", type=int, required=True)
    parser.add_argument("--require-active-job-pods", action="store_true",
                        help="Reject completed Pods so the snapshot represents static resource occupancy")
    expected = parser.add_mutually_exclusive_group(required=True)
    expected.add_argument("--expected-npu-per-pod", type=int)
    expected.add_argument("--task-npu", action="append", metavar="TASK=CARDS")
    parser.add_argument("--partition-size", type=int, default=4)
    args = parser.parse_args()
    task_npu = dict(entry.split("=", 1) for entry in args.task_npu or [])
    task_npu = {task: int(cards) for task, cards in task_npu.items()}

    nodes = {node["metadata"]["name"]: node for node in items(args.nodes)}
    background = items(args.background_pods)
    job = items(args.job_pods)
    assert len(job) == args.expected_job_pods, (len(job), args.expected_job_pods)
    if args.require_active_job_pods:
        terminal = [pod["metadata"]["name"] for pod in job
                    if pod.get("status", {}).get("phase") in ("Succeeded", "Failed")]
        assert not terminal, ("terminal job pods", terminal[:10], len(terminal))

    used = collections.Counter()
    job_per_node = collections.Counter()
    partitions = collections.defaultdict(list)
    for pods, is_job in ((background, False), (job, True)):
        for pod in pods:
            node_name = pod["spec"].get("nodeName")
            assert node_name in nodes, (pod["metadata"]["name"], node_name)
            request = sum(int(container["resources"]["requests"].get(args.resource, "0")) for container in pod["spec"]["containers"])
            used[node_name] += request
            if is_job:
                task = pod["metadata"]["labels"].get("volcano.sh/task-spec")
                expected_npu = task_npu[task] if task_npu else args.expected_npu_per_pod
                assert request == expected_npu, (pod["metadata"]["name"], request, expected_npu)
                job_per_node[node_name] += 1
                partition = pod["metadata"]["labels"].get("volcano.sh/partition-id")
                assert partition is not None, pod["metadata"]["name"]
                partitions[(task, partition)].append(node_name)

    for name, consumed in used.items():
        allocatable = int(nodes[name]["status"]["allocatable"][args.resource])
        assert consumed <= allocatable, (name, consumed, allocatable)

    assert len(partitions) == args.expected_job_pods // args.partition_size, len(partitions)
    for partition, placements in partitions.items():
        assert len(placements) == args.partition_size, (partition, len(placements))
        spines = {nodes[name]["metadata"]["labels"].get("hb-spine") for name in placements}
        assert None not in spines and len(spines) == 1, (partition, spines)

    print(json.dumps({
        "nodes": len(nodes),
        "backgroundPods": len(background),
        "jobPodsBound": len(job),
        "partitionsInOneTier2Domain": len(partitions),
        "jobNodes": len(job_per_node),
        "nodesWithMultipleJobPods": sum(count > 1 for count in job_per_node.values()),
        "maxNpuUsedOnNode": max(used.values()),
        "totalNpuUsed": sum(used.values()),
    }, sort_keys=True))


if __name__ == "__main__":
    main()
