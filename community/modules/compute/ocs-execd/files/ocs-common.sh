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

# Functions shared by the boot scripts of the ocs-qmaster and ocs-execd
# modules. Terraform puts the rendered configuration (OCS_* variables) in
# front of this file and a role script behind it, so this file is never
# run on its own. The copies in both modules must stay identical, see
# tools/duplicate-diff.py.

# The role scripts use the settings below.
# shellcheck disable=SC2034

# Settings that are the same on every node of a cluster and that no user
# has to choose.
OCS_ADMIN_USER="ocsadmin"
# UID and GID of the admin user. It owns files on the shared file system,
# so the number must be the same on every node. OS Login and the guest
# agent hand out other ranges.
OCS_ADMIN_ID="2000"
OCS_SGE_CELL="default"
# Local on every node: spool directories of qmaster and execd.
OCS_SPOOL_DIR="/var/spool/ocs"
# Written last by the qmaster, so its existence proves a complete
# installation.
OCS_READY_MARKER="$OCS_SGE_ROOT/.ocs-ready"
# The execution hosts copy the munge key from here. Only root can read it.
OCS_SHARED_MUNGE_KEY="$OCS_SGE_ROOT/.munge/munge.key"
OCS_LOG_FILE="/var/log/ocs-init.log"
# State of the boot script: running, ready or failed. Also published as
# guest attribute ocs/status, so it can be read without a login.
OCS_STATUS_FILE="/var/lib/ocs-init.status"
OCS_STATUS_URL="http://metadata.google.internal/computeMetadata/v1/instance/guest-attributes/ocs/status"
OCS_PROFILE_FILE="/etc/profile.d/ocs.sh"
# With TLS, qrsh -inherit reaches an execution host only under its full
# name (up to release 9.1.8 at least). Open MPI shortens host names unless
# told otherwise: orte_ is the setting of Open MPI 4, prte_ the one of
# Open MPI 5. MPICH and its descendants pass the names on unchanged.
OCS_MPI_ENVIRONMENT="OMPI_MCA_orte_keep_fqdn_hostnames=1 PRTE_MCA_prte_keep_fqdn_hostnames=1"
# Cloud NAT and the file server can lag behind the first boot.
OCS_RETRIES="60"
OCS_RETRY_DELAY="15"

ocs_log() {
	echo "== $(date '+%Y-%m-%d %H:%M:%S') $*"
}

ocs_die() {
	echo "ERROR: $*" >&2
	exit 1
}

# Records the state of the boot script on the host and for the outside.
ocs_set_status() {
	echo "$1" >"$OCS_STATUS_FILE"
	curl -s -m 5 -X PUT -H "Metadata-Flavor: Google" --data "$1" "$OCS_STATUS_URL" >/dev/null 2>&1 || true
}

# Sends all output of the boot script to the log file as well and records
# how the script ends. Every way out that is not a success counts as a
# failure, with the line that failed in the log.
ocs_start_log() {
	exec > >(tee -a "$OCS_LOG_FILE") 2>&1
	set -E
	ocs_set_status running
	trap 'echo "ERROR: boot script failed in line $LINENO, see $OCS_LOG_FILE"' ERR
	trap '[ "$?" -eq 0 ] || ocs_set_status failed' EXIT
}

# ocs_retry <attempts> <delay in seconds> <command ...>
ocs_retry() {
	local attempts="$1" delay="$2" attempt=1
	shift 2
	while ! "$@"; do
		if [ "$attempt" -ge "$attempts" ]; then
			return 1
		fi
		echo "attempt $attempt of $attempts failed: $1, trying again in ${delay}s"
		attempt=$((attempt + 1))
		sleep "$delay"
	done
}

# Prints the name of the binary package architecture for a machine type as
# uname -m reports it.
ocs_arch_for_machine() {
	case "$1" in
	x86_64 | amd64) echo "lx-amd64" ;;
	aarch64 | arm64) echo "lx-arm64" ;;
	*) return 1 ;;
	esac
}

ocs_detect_arch() {
	ocs_arch_for_machine "$(uname -m)" ||
		ocs_die "no binary package for machine type $(uname -m)"
}

# Prints the value of <key> in a file of key=value lines.
ocs_marker_get() {
	local file="$1" key="$2"
	[ -f "$file" ] || return 1
	awk -F= -v key="$key" '$1 == key { print substr($0, length(key) + 2); found = 1; exit } END { exit !found }' "$file"
}

# Prints a host name without its domain, in lower case.
ocs_short_name() {
	echo "${1%%.*}" | tr '[:upper:]' '[:lower:]'
}

# True if both names are the same host: the qmaster may know a host by its
# short name or with the DNS suffix of the cloud.
ocs_same_host() {
	[ -n "$1" ] && [ "$(ocs_short_name "$1")" = "$(ocs_short_name "$2")" ]
}

# Prints the type of the file system that holds <path>, also when the path
# does not exist yet.
ocs_fstype() {
	local path="$1"
	while [ ! -e "$path" ] && [ "$path" != "/" ]; do
		path=$(dirname "$path")
	done
	findmnt -n -o FSTYPE -T "$path"
}

# True if <path> is on a file system that other hosts can mount as well.
ocs_is_shared() {
	local fstype
	fstype=$(ocs_fstype "$1") || return 1
	case "$fstype" in
	nfs | nfs4 | lustre) return 0 ;;
	*) return 1 ;;
	esac
}

# True if <path> is on a shared file system, after one more attempt to
# mount what the file system table lists: the file server may have been
# unreachable when the host booted. A mount that hangs must not hold up
# the caller.
ocs_mount_shared() {
	ocs_is_shared "$1" && return 0
	timeout 15 mount -a -t nfs,nfs4,lustre >/dev/null 2>&1 || true
	ocs_is_shared "$1"
}

# The installation must never go to a local disk: the execution hosts
# would wait for it forever.
ocs_wait_for_shared_root() {
	ocs_log "waiting for the file system of $OCS_SGE_ROOT"
	ocs_retry "$OCS_RETRIES" "$OCS_RETRY_DELAY" ocs_mount_shared "$OCS_SGE_ROOT" ||
		ocs_die "$OCS_SGE_ROOT is not on a mounted network file system (NFS or Lustre). Add a file" \
			"system module whose local_mount is a parent directory of sge_root to the 'use' list."
}

ocs_packages_missing() {
	local package
	for package in "$@"; do
		rpm -q "$package" >/dev/null 2>&1 || return 0
	done
	return 1
}

# The daemons load OpenSSL 3 for TLS. Enterprise Linux 9 has it, release 8
# gets it as package openssl3 from EPEL.
# grep reads all of the list: with -q it would leave at the first match,
# ldconfig would die of SIGPIPE and pipefail would report a missing library.
ocs_has_openssl3() {
	ldconfig -p | grep 'libssl\.so\.3' >/dev/null
}

ocs_install_openssl3() {
	dnf install -y openssl3 || { dnf install -y epel-release && dnf install -y openssl3; }
}

# Installs what the scheduler needs from the distribution. The cluster runs
# with munge authentication and TLS, the daemons need libtirpc.
ocs_install_packages() {
	local packages="munge libtirpc tar gzip hostname which procps-ng util-linux"
	command -v dnf >/dev/null 2>&1 ||
		ocs_die "this image has no dnf. The module supports Rocky Linux and RHEL 8 and 9."
	# Word splitting is wanted: one argument per package.
	# shellcheck disable=SC2086
	if ocs_packages_missing $packages; then
		ocs_log "installing $packages"
		# shellcheck disable=SC2086
		ocs_retry "$OCS_RETRIES" "$OCS_RETRY_DELAY" dnf install -y $packages ||
			ocs_die "cannot install $packages. The VM needs access to a package repository" \
				"(Cloud NAT) or an image that has the packages."
	fi
	if ! ocs_has_openssl3; then
		ocs_log "installing OpenSSL 3"
		ocs_retry "$OCS_RETRIES" "$OCS_RETRY_DELAY" ocs_install_openssl3 ||
			ocs_die "cannot install OpenSSL 3 (package openssl3), which the daemons need for TLS"
	fi
}

ocs_create_admin_user() {
	local owner
	# getent fails when nobody has the UID yet, which is the normal case.
	owner=$(getent passwd "$OCS_ADMIN_ID" | cut -d: -f1) || owner=""
	if [ -n "$owner" ] && [ "$owner" != "$OCS_ADMIN_USER" ]; then
		ocs_die "UID $OCS_ADMIN_ID belongs to $owner, the scheduler needs it for $OCS_ADMIN_USER"
	fi
	getent group "$OCS_ADMIN_USER" >/dev/null || groupadd -g "$OCS_ADMIN_ID" "$OCS_ADMIN_USER"
	id -u "$OCS_ADMIN_USER" >/dev/null 2>&1 ||
		useradd -r -M -u "$OCS_ADMIN_ID" -g "$OCS_ADMIN_ID" -d "$OCS_SGE_ROOT" -s /sbin/nologin "$OCS_ADMIN_USER"
}

# The VPC firewall protects the cluster from outside. Inside the cluster
# network the nodes talk freely: qmaster, execd, qrsh, MPI. The qmaster
# host also trusts the network of the execution hosts when that is another
# one (exec_host_cidr); execution hosts have no such setting.
ocs_configure_firewall() {
	local cidr changed=""
	systemctl is-active --quiet firewalld || return 0
	for cidr in "$OCS_NETWORK_CIDR" "${OCS_EXEC_HOST_CIDR:-}"; do
		[ -n "$cidr" ] || continue
		firewall-cmd --permanent --zone=trusted --query-source="$cidr" >/dev/null && continue
		ocs_log "firewalld: trusting $cidr"
		firewall-cmd --permanent --zone=trusted --add-source="$cidr"
		changed="yes"
	done
	[ -z "$changed" ] || firewall-cmd --reload
}

# Jobs write to home directories on NFS.
ocs_configure_selinux() {
	command -v selinuxenabled >/dev/null 2>&1 || return 0
	selinuxenabled || return 0
	# setsebool -P rebuilds the policy, which takes a while on every boot.
	[ "$(getsebool use_nfs_home_dirs 2>/dev/null)" != "use_nfs_home_dirs --> on" ] || return 0
	setsebool -P use_nfs_home_dirs 1
}

# Login shells get the environment of the cluster and the settings for
# Open MPI. Jobs do not run in a login shell: they get the settings from the
# default request file, see qm_default_request.
ocs_write_profile() {
	cat >"$OCS_PROFILE_FILE" <<PROFILE
if [ -r $OCS_SGE_ROOT/$OCS_SGE_CELL/common/settings.sh ]; then
    . $OCS_SGE_ROOT/$OCS_SGE_CELL/common/settings.sh
fi
export $OCS_MPI_ENVIRONMENT
PROFILE
}

# For runners of other modules that need the installation: blocks until
# the shared installation is complete.
ocs_install_wait_ready() {
	cat >/usr/local/sbin/ocs-wait-ready <<WAIT
#!/bin/bash
# Usage: ocs-wait-ready [timeout in seconds, default 1800]
timeout="\${1:-1800}"
waited=0
until [ -f "$OCS_READY_MARKER" ]; do
    if [ "\$waited" -ge "\$timeout" ]; then
        echo "ERROR: $OCS_READY_MARKER did not appear within \${timeout}s" >&2
        exit 1
    fi
    sleep 10
    waited=\$((waited + 10))
done
WAIT
	chmod 755 /usr/local/sbin/ocs-wait-ready
}

# Loads the environment of the installed cluster. settings.sh reads
# variables that may be unset.
ocs_load_settings() {
	set +u
	# shellcheck disable=SC1090
	. "$OCS_SGE_ROOT/$OCS_SGE_CELL/common/settings.sh"
	set -u
}
