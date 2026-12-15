#!/bin/bash
# Copyright 2026 "Google LLC"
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

# Controller only, last: install the front end's command-and-control daemon,
# which the startup-script runners before this one placed under
# /usr/local/sbin, /usr/local/etc and /etc/systemd/system, into its own
# virtualenv, and start it. Starting it tells the front end the cluster is
# ready.
set -euo pipefail

venv=/opt/ofe/c2-venv
[[ -x ${venv}/bin/python ]] || python3 -m venv "${venv}"
"${venv}/bin/pip" install --quiet --upgrade \
	requests pexpect PyYAML google-cloud-storage google-cloud-pubsub \
	google-api-python-client google-cloud-secret-manager prometheus_client
chmod 0755 /usr/local/sbin/ghpcfe_c2daemon.py
systemctl daemon-reload
systemctl enable ghpcfe_c2
systemctl restart ghpcfe_c2
