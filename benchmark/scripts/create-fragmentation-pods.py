#!/usr/bin/env python3
"""Generate directly bound Pods that leave mixed NPU capacity on KWOK nodes."""

import argparse
import json
import sys


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--nodes", type=int, required=True)
    parser.add_argument("--node-prefix", default="kwok-node-")
    parser.add_argument("--node-width", type=int, default=0)
    parser.add_argument("--namespace", default="hypernode-fragment")
    parser.add_argument("--resource", default="example.com/npu")
    args = parser.parse_args()
    if args.nodes <= 0 or args.node_width < 0:
        parser.error("--nodes must be positive and --node-width nonnegative")

    # One eight-node rack retains [1, 2, 4, 6, 8, 8, 8, 8] NPU.
    used_by_offset = (7, 6, 4, 2)
    pods = []
    for index in range(args.nodes):
        offset = index % 8
        if offset >= len(used_by_offset):
            continue
        used = used_by_offset[offset]
        node = f"{args.node_prefix}{index:0{args.node_width}d}"
        resources = {"cpu": "100m", "memory": "64Mi", args.resource: str(used)}
        pods.append(
            {
                "apiVersion": "v1",
                "kind": "Pod",
                "metadata": {
                    "name": f"fragment-{index:05d}",
                    "namespace": args.namespace,
                    "labels": {"benchmark.volcano.sh/fragment": "true"},
                },
                "spec": {
                    "nodeName": node,
                    "restartPolicy": "Never",
                    "tolerations": [
                        {"key": "kwok.x-k8s.io/node", "operator": "Exists", "effect": "NoSchedule"}
                    ],
                    "containers": [
                        {
                            "name": "holder",
                            "image": "busybox:1.36",
                            "command": ["/bin/sh", "-c", "sleep 36000"],
                            "resources": {"requests": resources, "limits": resources},
                        }
                    ],
                },
            }
        )
    json.dump({"apiVersion": "v1", "kind": "List", "items": pods}, sys.stdout)
    sys.stdout.write("\n")
    print(f"generated {len(pods)} holders reserving {sum(used_by_offset[i % 8] for i in range(args.nodes) if i % 8 < 4)} NPU", file=sys.stderr)


if __name__ == "__main__":
    main()
