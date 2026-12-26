# Copyright 2026 Google LLC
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

"""Write a copy of a blueprint with its `nodeset` module repeated.

A blueprint cannot loop over modules, so the scale test keeps one nodeset in
blueprints/slurm-scale.yaml and this script writes the blueprint to deploy:

    python3 gen_scale_blueprint.py --nodesets 1000 --output /tmp/slurm-scale.yaml
"""

import argparse
import copy

import yaml

BASE = "tools/python-integration-tests/blueprints/slurm-scale.yaml"
NODESET_ID = "nodeset"


def generate(base: dict, count: int) -> dict:
    """Return the blueprint with `count` copies of the nodeset module, all in the same partition."""
    ids = [f"ns{i:04d}" for i in range(count)]
    bp = copy.deepcopy(base)
    for group in bp["deployment_groups"]:
        modules = []
        for mod in group["modules"]:
            if mod["id"] == NODESET_ID:
                modules += [{**copy.deepcopy(mod), "id": ns_id} for ns_id in ids]
                continue
            if NODESET_ID in mod.get("use", []):
                mod["use"] = [u for u in mod["use"] if u != NODESET_ID] + ids
            modules.append(mod)
        group["modules"] = modules
    return bp


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--base", default=BASE, help="blueprint with one module whose id is 'nodeset'")
    parser.add_argument("--nodesets", type=int, required=True, help="number of nodesets to write")
    parser.add_argument("--output", required=True, help="path of the blueprint to write")
    args = parser.parse_args()

    with open(args.base) as f:
        base = yaml.safe_load(f)
    with open(args.output, "w") as f:
        yaml.safe_dump(generate(base, args.nodesets), f, sort_keys=False)


if __name__ == "__main__":
    main()
