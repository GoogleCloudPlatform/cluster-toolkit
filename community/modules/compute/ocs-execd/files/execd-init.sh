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

# Boot script of an execution host, run as root on every boot. Terraform
# puts the rendered configuration and ocs-common.sh in front of this file.
#
# Nothing is installed with inst_sge and nothing is added with qconf here.
# The host mounts the shared SGE_ROOT and starts its execd; the qmaster
# adds the host through its AUTO_ADD_HOSTS rule and sets its slots.
#
# Every step checks before it changes something, the script can run again.

# shellcheck shell=bash
# The configuration and ocs-common.sh are not part of this file.
# shellcheck disable=SC2154

EX_READY_SCRIPT="/usr/local/sbin/ocs-execd-ready"

# Name of the systemd slice, the one the qmaster host installs with
# (SLICE_NAME). The execd recognises its own service by the unit name
# <slice>-execd.service and then runs every job in a scope of its own, so
# that a restart of the execd does not end the jobs.
EX_SLICE="ocs"

# Prints the systemd unit of the execd. It follows
# util/rctemplates/sgeexecd_systemd_template of the scheduler, plus the
# retries until the qmaster is installed and a restart when the execd
# dies. softstop leaves running jobs alone. The unit stops before the
# network file systems on shutdown, so a VM that is deleted takes its
# execd down cleanly. SELinux does not let systemd execute a file on NFS
# directly, so the local /bin/sh runs sgeexecd. bash runs the start
# condition, which the startup script copies anew on every boot, without
# the permission to execute it, before this script sets that again.
ex_unit() {
	cat <<UNIT
[Unit]
Description=Open Cluster Scheduler execution daemon (joins through AUTO_ADD_HOSTS)
Wants=network-online.target munge.service
After=network-online.target remote-fs.target munge.service
StartLimitIntervalSec=0

[Service]
Type=forking
Slice=$EX_SLICE.slice
TimeoutStartSec=120
ExecStartPre=/bin/bash $EX_READY_SCRIPT
ExecStart=/bin/sh $OCS_SGE_ROOT/$OCS_SGE_CELL/common/sgeexecd start
ExecStop=/bin/sh $OCS_SGE_ROOT/$OCS_SGE_CELL/common/sgeexecd softstop
Restart=always
RestartSec=20
LimitNOFILE=65536
TasksMax=infinity

[Install]
WantedBy=multi-user.target
UNIT
}

ex_main() {
	ocs_start_log
	ocs_log "execution host boot script"
	ocs_install_packages
	ocs_create_admin_user
	ocs_configure_firewall
	ocs_configure_selinux
	install -d -o "$OCS_ADMIN_USER" -g "$OCS_ADMIN_USER" "$OCS_SPOOL_DIR"
	ocs_write_profile
	ocs_install_wait_ready

	chmod 755 "$EX_READY_SCRIPT"
	ex_unit >"/etc/systemd/system/$EX_SLICE-execd.service"
	systemctl daemon-reload
	# munge is started by the ready script once the key is there, on later
	# boots by systemd.
	systemctl enable munge.service
	systemctl enable "$EX_SLICE-execd.service"
	systemctl start --no-block "$EX_SLICE-execd.service"
	# The host is set up; it joins the cluster when the qmaster is ready.
	ocs_set_status ready
	ocs_log "execution host boot script done"
}

# The tests load the functions without running the script.
if [ "${OCS_SOURCE_ONLY:-}" != "1" ]; then
	set -euo pipefail
	ex_main
fi
