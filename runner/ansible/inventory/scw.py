#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
import json
import os
import sys

from scaleway import Client
from scaleway.baremetal.v1 import BaremetalV1API

ZONE = "fr-par-2"
PROJECT_ID = "03a2e06e-e7c1-45a6-9f05-775d813c2e28"
CONTROL_PLANE_TAG = "control-plane:"


def build_inventory():
    client = Client.from_config_file_and_env()
    client.default_zone = ZONE
    client.default_project_id = PROJECT_ID
    api = BaremetalV1API(client)

    inventory = {
        "_meta": {"hostvars": {}},
        "scaleway": {
            "hosts": [],
            "children": [],
            "vars": {
                "ansible_user": "ubuntu",
                "ansible_ssh_private_key_file": os.path.expanduser("~/.ssh/id_scw"),
            },
        },
    }

    for server in api.list_servers_all(project_id=PROJECT_ID):
        ipv4 = next((ip.address for ip in server.ips or [] if ip.version == "IPv4"), None)
        if ipv4 is None:
            continue
        inventory["scaleway"]["hosts"].append(server.name)
        inventory["_meta"]["hostvars"][server.name] = {
            "ansible_host": ipv4,
            "scw_id": server.id,
            "scw_status": str(server.status),
            "scw_tags": list(server.tags),
        }
        for tag in server.tags:
            if not tag.startswith(CONTROL_PLANE_TAG):
                continue
            group = tag[len(CONTROL_PLANE_TAG):].replace("-", "_")
            inventory.setdefault(group, {"hosts": []})["hosts"].append(server.name)
            if group not in inventory["scaleway"]["children"]:
                inventory["scaleway"]["children"].append(group)

    return inventory


def main():
    if len(sys.argv) > 1 and sys.argv[1] == "--host":
        print("{}")
        return
    print(json.dumps(build_inventory(), indent=2))


if __name__ == "__main__":
    main()
