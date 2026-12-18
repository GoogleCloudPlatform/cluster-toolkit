#!/bin/bash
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
#
# Installs Apptainer on Slurm controller/evaluator nodes and caches packages
# under shared /home so subsequent dynamic nodes install offline.

set -euo pipefail

TMP_DIR=""
cleanup() {
	if [[ -n "${TMP_DIR}" ]]; then
		rm -rf "${TMP_DIR}"
	fi
}
trap cleanup EXIT

if command -v apptainer >/dev/null 2>&1; then
	exit 0
fi

if command -v dnf >/dev/null 2>&1; then
	OS_VER="unknown"
	if [[ -r /etc/os-release ]]; then
		# shellcheck disable=SC1091
		. /etc/os-release
		OS_VER="${VERSION_ID%%.*}"
	fi
	RPM_DIR="/home/.ae_rpms/${HOSTTYPE:-x86_64}-el${OS_VER}"
	mkdir -p "${RPM_DIR}"
	chmod 0755 "${RPM_DIR}"
	if [[ -f "${RPM_DIR}/.done" ]] && compgen -G "${RPM_DIR}/*.rpm" >/dev/null; then
		dnf install -y --disablerepo="*" "${RPM_DIR}"/*.rpm || {
			dnf install -y epel-release
			dnf install -y apptainer
		}
	else
		dnf install -y epel-release dnf-plugins-core
		TMP_DIR="$(mktemp -d /var/tmp/ae_rpms.XXXXXX)"
		chmod 0700 "${TMP_DIR}"
		if dnf download --resolve --destdir="${TMP_DIR}" apptainer &&
			compgen -G "${TMP_DIR}/*.rpm" >/dev/null &&
			dnf install -y --disablerepo="*" "${TMP_DIR}"/*.rpm; then
			for rpm_file in "${TMP_DIR}"/*.rpm; do
				[[ -f "${rpm_file}" ]] || continue
				base="${rpm_file##*/}"
				[[ -e "${RPM_DIR}/${base}" ]] && continue
				tmp_rpm="${RPM_DIR}/.${base}.tmp.${HOSTNAME:-node}.$$"
				cp -f "${rpm_file}" "${tmp_rpm}"
				mv -n "${tmp_rpm}" "${RPM_DIR}/${base}" || true
				rm -f "${tmp_rpm}"
			done
			touch "${RPM_DIR}/.done"
		else
			dnf install -y apptainer
		fi
	fi
elif command -v apt-get >/dev/null 2>&1; then
	export DEBIAN_FRONTEND=noninteractive
	APT_OPTS=(-o DPkg::Lock::Timeout=600)
	OS_ID="unknown"
	OS_VER="unknown"
	if [[ -r /etc/os-release ]]; then
		# shellcheck disable=SC1091
		. /etc/os-release
		OS_ID="${ID:-unknown}"
		OS_VER="${VERSION_ID:-unknown}"
	fi
	if [[ "${OS_ID}" != "ubuntu" ]]; then
		echo "ERROR: apptainer is not preinstalled and automatic apt-get installation via ppa:apptainer/ppa is only supported on Ubuntu (detected '${OS_ID}'). Use a custom VM image with apptainer preinstalled (and set eval_instance_image_custom=true when customizing eval_instance_image)." >&2
		exit 1
	fi
	DEB_DIR="/home/.ae_debs/${HOSTTYPE:-x86_64}-${OS_ID}-${OS_VER}"
	mkdir -p "${DEB_DIR}"
	chmod 0755 "${DEB_DIR}"
	if [[ -f "${DEB_DIR}/.done" ]] && compgen -G "${DEB_DIR}/*.deb" >/dev/null; then
		apt-get "${APT_OPTS[@]}" install -y -qq --no-download "${DEB_DIR}"/*.deb || {
			apt-get "${APT_OPTS[@]}" update -qq
			apt-get "${APT_OPTS[@]}" install -y -qq software-properties-common
			add-apt-repository -y --no-update ppa:apptainer/ppa
			apt-get "${APT_OPTS[@]}" update -qq
			apt-get "${APT_OPTS[@]}" install -y -qq apptainer
		}
	else
		TMP_DIR="$(mktemp -d /var/tmp/ae_debs.XXXXXX)"
		chmod 0755 "${TMP_DIR}"
		mkdir -m 0755 "${TMP_DIR}/partial"
		cp /var/lib/dpkg/status "${TMP_DIR}/base_status"
		apt-get "${APT_OPTS[@]}" update -qq
		apt-get "${APT_OPTS[@]}" install -y -qq software-properties-common
		add-apt-repository -y --no-update ppa:apptainer/ppa
		apt-get "${APT_OPTS[@]}" update -qq
		if apt-get "${APT_OPTS[@]}" install -y -qq -d -o "Dir::Cache::Archives=${TMP_DIR}" -o "Dir::State::status=${TMP_DIR}/base_status" apptainer &&
			compgen -G "${TMP_DIR}/*.deb" >/dev/null &&
			apt-get "${APT_OPTS[@]}" install -y -qq --no-download "${TMP_DIR}"/*.deb; then
			for deb_file in "${TMP_DIR}"/*.deb; do
				[[ -f "${deb_file}" ]] || continue
				base="${deb_file##*/}"
				[[ -e "${DEB_DIR}/${base}" ]] && continue
				tmp_deb="${DEB_DIR}/.${base}.tmp.${HOSTNAME:-node}.$$"
				cp -f "${deb_file}" "${tmp_deb}"
				mv -n "${tmp_deb}" "${DEB_DIR}/${base}" || true
				rm -f "${tmp_deb}"
			done
			touch "${DEB_DIR}/.done"
		else
			apt-get "${APT_OPTS[@]}" install -y -qq apptainer
		fi
	fi
else
	echo "ERROR: apptainer is not preinstalled on this image and neither dnf nor apt-get is available. Use a custom VM image with apptainer preinstalled (and set eval_instance_image_custom=true when customizing eval_instance_image)." >&2
	exit 1
fi
