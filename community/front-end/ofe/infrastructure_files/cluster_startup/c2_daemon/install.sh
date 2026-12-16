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
# virtualenv, and start it. Once Slurm answers, the daemon tells the front
# end the cluster is ready.
#
# The packages are pinned, at the versions the front end itself uses, and
# installed only when the virtualenv lacks exactly these: a new PyPI
# release cannot change or break a cluster's daemon. Python 3.12, as on
# the front end; the image's python3 (3.9) is past its end of life.
set -euo pipefail

venv=/opt/ofe/c2-venv
requirements=(
	google-cloud-pubsub==2.44.0
	google-cloud-storage==3.17.2
	pexpect==4.9.0
	pyyaml==6.0.4
	requests==2.34.2
)
stamp=${venv}/ofe-requirements.txt

command -v python3.12 >/dev/null || dnf install -y python3.12
if ! printf '%s\n' "${requirements[@]}" | cmp -s - "${stamp}"; then
	rm -rf "${venv}"
	python3.12 -m venv "${venv}"
	"${venv}/bin/pip" install --quiet --disable-pip-version-check "${requirements[@]}"
	printf '%s\n' "${requirements[@]}" >"${stamp}"
fi
chmod 0755 /usr/local/sbin/ghpcfe_c2daemon.py
systemctl daemon-reload
systemctl enable ghpcfe_c2
systemctl restart ghpcfe_c2
