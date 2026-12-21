#!/bin/bash

# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
set -e
set -o pipefail # more output
set -x          # verbose

export EGO_TOP=$1

git clone --branch v1.0.4 --depth 1 https://github.com/google/symphony-gcp.git
cd symphony-gcp/hf-provider || exit 1

UV_VERSION="0.11.26"
ARCH="$(uname -m)"
case "${ARCH}" in
x86_64)
	UV_ARCHIVE="uv-x86_64-unknown-linux-gnu.tar.gz"
	UV_SHA256="6426a73c3837e6e2483ee344cbc00f36394d179afcba6183cb77437e67db4af0"
	;;
aarch64)
	UV_ARCHIVE="uv-aarch64-unknown-linux-gnu.tar.gz"
	UV_SHA256="befa1a59c91e96eb601b0fd9a97c03dd666f17baba644b2b4db9c59a767e387e"
	;;
*)
	echo "Unsupported architecture: ${ARCH}" >&2
	exit 1
	;;
esac

UV_TMPDIR="$(mktemp -d)"
trap 'rm -rf "${UV_TMPDIR}"' EXIT
curl -fsSL -o "${UV_TMPDIR}/${UV_ARCHIVE}" \
	"https://github.com/astral-sh/uv/releases/download/${UV_VERSION}/${UV_ARCHIVE}"
echo "${UV_SHA256}  ${UV_TMPDIR}/${UV_ARCHIVE}" | sha256sum --check --status || exit 1
tar -xzf "${UV_TMPDIR}/${UV_ARCHIVE}" -C "${UV_TMPDIR}" --strip-components=1
export PATH="${UV_TMPDIR}:${PATH}"

sed -i 's/requires-python = "==3.9.\*"/requires-python = ">=3.9"/' pyproject.toml
uv venv --python 3.12
# shellcheck source=/dev/null
source .venv/bin/activate
uv pip install --require-hashes -r /tmp/Symphony/hf-provider-requirements.txt
PYTHONPATH=src pyinstaller --onefile --python-option "W ignore" src/gce_provider/__main__.py --name hf-gce --paths .venv/lib/python*/site-packages
PYTHONPATH=src pyinstaller --onefile --python-option "W ignore" src/gce_provider/pubsub.py --name hf-monitor --paths .venv/lib/python*/site-packages

cp dist/hf-gce resources/gce_cli/1.2/providerplugins/gcpgce/bin/
cp dist/hf-monitor resources/gce_cli/1.2/providerplugins/gcpgce/bin/
cd resources/gce_cli || exit 1

# Create deployment tar
tar czf hf-gce.tgz ./*

# Get Symphony Environment
# shellcheck source=/dev/null
source "${EGO_TOP}/profile.platform"

# Untar in Hostfactory
tar -xzf hf-gce.tgz -C "$HF_TOP"

# Update Config

cp /tmp/Symphony/hostProviderPlugins.json "$HF_TOP/conf/providerplugins/hostProviderPlugins.json"
cp /tmp/Symphony/hostProviders.json "$HF_TOP/conf/providers/hostProviders.json"
cp /tmp/Symphony/hostRequestors.json "$HF_TOP/conf/requestors/hostRequestors.json"

sed -i -e "s|MANUAL|AUTOMATIC|g" "$EGO_ESRVDIR/esc/conf/services/hostfactory.xml"
