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

# Boot script of the qmaster host, run as root on every boot. Terraform
# puts the rendered configuration and ocs-common.sh in front of this file.
#
# First boot: installs the scheduler into the shared SGE_ROOT with munge
# authentication and TLS encryption and configures the automatic
# registration of execution hosts (qmaster_params AUTO_ADD_HOSTS), so an
# execution host only has to mount SGE_ROOT and start its execd.
#
# Every step checks before it changes something, the script can run again.

# shellcheck shell=bash
# The configuration and ocs-common.sh are not part of this file.
# shellcheck disable=SC2154

QM_PORT="6444"
QM_EXECD_PORT="6445"
# Name of the systemd slice. The daemons recognise their own service by
# it: <slice>-qmaster.service and <slice>-execd.service.
QM_SLICE="ocs"
QM_PACKAGE_DIR="/var/lib/ocs-packages"
QM_DOWNLOAD_URL="https://open.clusterscheduler.io/download"
QM_INSTALL_LOG="/var/log/ocs-inst_sge.log"
QM_LOCAL_SPOOL="$OCS_SPOOL_DIR/qmaster"
# Where the scheduler keeps the private TLS keys of this host.
QM_TLS_DIR="/var/lib/ocs"
# Written before anything is unpacked and removed when the installation is
# complete. It tells an installation of this deployment that failed half
# way, which may be removed, from files that belong to somebody else.
QM_INSTALLING_MARKER="$OCS_SGE_ROOT/.ocs-installing"
# Berkeley DB spooling on the local disk. With classic spooling the qmaster
# forgets after a restart which hosts added themselves and no longer
# removes them automatically (sge_conf(5)); a database keeps that.
QM_SPOOLING_METHOD="berkeleydb"
# The per-host limit is the slots value the qmaster sets on each host it
# adds (slots=<processors>), so the queue limit is just high.
QM_QUEUE_SLOTS="999"
QM_HOST_GROUP="@allhosts"
QM_WATCH_SCRIPT="/usr/local/sbin/ocs-qmaster-watch"
QM_UNIT_DIR="/etc/systemd/system"

# Prints the names of the packages to install, without product and version.
qm_package_names() {
	local arch="$1"
	shift
	echo "common bin-$arch doc $*"
}

# Prints the product prefix of the packages in <dir>, taken from the one
# file named <prefix>-<version>-common.tar.gz. Open Cluster Scheduler
# packages start with ocs, Gridware Cluster Scheduler packages with gcs.
qm_detect_prefix() {
	local dir="$1" version="$2" file count=0 prefix=""
	for file in "$dir"/*-"$version"-common.tar.gz; do
		[ -f "$file" ] || continue
		count=$((count + 1))
		prefix=$(basename "$file" "-$version-common.tar.gz")
	done
	if [ "$count" -ne 1 ]; then
		echo "ERROR: expected one *-$version-common.tar.gz in $dir, found $count" >&2
		return 1
	fi
	echo "$prefix"
}

# Compares a package with the md5sum file of its release. The checksum
# detects a truncated or corrupted download. It is not a signature.
qm_verify_package() {
	local dir="$1" file="$2" sums="$3" expected actual
	[ -f "$dir/$file" ] || {
		echo "ERROR: missing package $dir/$file" >&2
		return 1
	}
	# md5sum marks binary mode with a star, and lists may carry "./".
	expected=$(awk -v file="$file" '{ name = $2; sub(/^[*]/, "", name); sub(/^[.]\//, "", name) }
    name == file { print $1; exit }' "$sums")
	if [ -z "$expected" ]; then
		echo "ERROR: $file is not listed in $sums" >&2
		return 1
	fi
	actual=$(md5sum "$dir/$file" | cut -d' ' -f1)
	if [ "$expected" != "$actual" ]; then
		echo "ERROR: $file does not match its md5sum" >&2
		return 1
	fi
}

# A transfer that stalls must not hold up the boot forever.
qm_download_file() {
	curl -fsSL --proto '=https' --tlsv1.2 --connect-timeout 30 --speed-limit 1024 --speed-time 60 -o "$QM_PACKAGE_DIR/$2" "$1/$2"
}

# Downloads the packages of the release from the public download site.
qm_download_public() {
	local version="$1" file
	shift
	for file in "$@"; do
		ocs_log "downloading $file"
		ocs_retry 5 "$OCS_RETRY_DELAY" qm_download_file "$QM_DOWNLOAD_URL/ocs-$version" "$file" ||
			ocs_die "cannot download $QM_DOWNLOAD_URL/ocs-$version/$file. Check the outbound" \
				"access of the VM (Cloud NAT), or provide the packages with packages_uri."
	done
}

qm_copy_bucket() {
	gcloud storage cp "$OCS_PACKAGES_URI/*-$1-*" "$QM_PACKAGE_DIR/"
}

# Copies every package of the release from a bucket. The product prefix is
# not known before, so everything of that version is copied.
qm_download_bucket() {
	ocs_log "copying the packages of version $1 from $OCS_PACKAGES_URI"
	ocs_retry 5 "$OCS_RETRY_DELAY" qm_copy_bucket "$1" ||
		ocs_die "cannot copy $OCS_PACKAGES_URI/*-$1-*. The service account of the VM" \
			"needs read access to the bucket."
}

# Puts the verified packages into QM_PACKAGE_DIR and sets QM_PREFIX to the
# product prefix.
qm_fetch_packages() {
	local arch="$1" names name files=""
	# Word splitting is wanted: one argument per extra package.
	# shellcheck disable=SC2086
	names=$(qm_package_names "$arch" $OCS_EXTRA_PACKAGES)
	install -d -m 700 "$QM_PACKAGE_DIR"
	# Files of an earlier attempt may come from another source.
	rm -f "${QM_PACKAGE_DIR:?}"/*-"${OCS_VERSION:?}"-*
	if [ -n "$OCS_PACKAGES_URI" ]; then
		qm_download_bucket "$OCS_VERSION"
		QM_PREFIX=$(qm_detect_prefix "$QM_PACKAGE_DIR" "$OCS_VERSION") ||
			ocs_die "no packages of version $OCS_VERSION in $OCS_PACKAGES_URI"
	else
		QM_PREFIX="ocs"
		for name in $names; do
			files="$files $QM_PREFIX-$OCS_VERSION-$name.tar.gz"
		done
		# shellcheck disable=SC2086
		qm_download_public "$OCS_VERSION" $files "$QM_PREFIX-$OCS_VERSION-md5sum.txt"
	fi
	[ -f "$QM_PACKAGE_DIR/$QM_PREFIX-$OCS_VERSION-md5sum.txt" ] ||
		ocs_die "missing $QM_PREFIX-$OCS_VERSION-md5sum.txt, the packages cannot be checked"
	for name in $names; do
		qm_verify_package "$QM_PACKAGE_DIR" "$QM_PREFIX-$OCS_VERSION-$name.tar.gz" \
			"$QM_PACKAGE_DIR/$QM_PREFIX-$OCS_VERSION-md5sum.txt" ||
			ocs_die "package check failed for $name"
	done
}

# Prints the automatic installation template of inst_sge. No execution
# host is listed: they join through AUTO_ADD_HOSTS. The spool directories
# are local to each host.
qm_install_template() {
	local host="$1"
	cat <<TEMPLATE
SGE_ROOT="$OCS_SGE_ROOT"
SGE_QMASTER_PORT="$QM_PORT"
SGE_EXECD_PORT="$QM_EXECD_PORT"
SGE_ENABLE_SMF="false"
SGE_CLUSTER_NAME="p$QM_PORT"
CELL_NAME="$OCS_SGE_CELL"
ADMIN_USER="$OCS_ADMIN_USER"
QMASTER_SPOOL_DIR="$QM_LOCAL_SPOOL"
EXECD_SPOOL_DIR="$OCS_SPOOL_DIR"
GID_RANGE="20000-20200"
SPOOLING_METHOD="$QM_SPOOLING_METHOD"
DB_SPOOLING_DIR="$OCS_SPOOL_DIR/spooldb"
PAR_EXECD_INST_COUNT="20"
ADMIN_HOST_LIST="$host"
SUBMIT_HOST_LIST="$host"
EXEC_HOST_LIST=""
EXECD_SPOOL_DIR_LOCAL=""
HOSTNAME_RESOLVING="true"
SHELL_NAME="ssh"
COPY_COMMAND="scp"
DEFAULT_DOMAIN="none"
ADMIN_MAIL="none"
ADD_TO_RC="true"
SLICE_NAME="$QM_SLICE"
SET_FILE_PERMS="true"
RESCHEDULE_JOBS="wait"
SCHEDD_CONF="1"
SHADOW_HOST=""
EXEC_HOST_LIST_RM=""
REMOVE_RC="false"
CSP_RECREATE="true"
CSP_COPY_CERTS="false"
CSP_COUNTRY_CODE="US"
CSP_STATE="none"
CSP_LOCATION="none"
CSP_ORGA="none"
CSP_ORGA_UNIT="none"
CSP_MAIL_ADDRESS="none@example.com"
TEMPLATE
}

# inst_sge -munge requires a running munge. The key is created once and
# kept, so a second run does not lock out the execution hosts.
qm_start_munge() {
	# An empty file is what an interrupted first attempt can leave behind.
	if [ ! -s /etc/munge/munge.key ]; then
		ocs_log "creating the munge key"
		# mungekey came with munge 0.5.14, older releases have no such tool.
		(umask 077 && dd if=/dev/urandom of=/etc/munge/munge.key.new bs=1024 count=1 status=none)
		mv -f /etc/munge/munge.key.new /etc/munge/munge.key
	fi
	chown munge:munge /etc/munge/munge.key
	chmod 400 /etc/munge/munge.key
	systemctl enable --now munge
}

# Only root can read the copy. The file system must not squash root, the
# execd needs that as well. The copy appears complete or not at all: an
# execution host may read it at any time.
qm_share_munge_key() {
	local dir
	if cmp -s /etc/munge/munge.key "$OCS_SHARED_MUNGE_KEY"; then
		return 0
	fi
	dir=$(dirname "$OCS_SHARED_MUNGE_KEY")
	install -d -m 700 -o root -g root "$dir"
	install -m 400 -o root -g root /etc/munge/munge.key "$OCS_SHARED_MUNGE_KEY.new"
	mv "$OCS_SHARED_MUNGE_KEY.new" "$OCS_SHARED_MUNGE_KEY"
}

# True if a directory has no entries. A fresh file system may hold
# lost+found.
qm_dir_is_empty() {
	local entry
	for entry in "$1"/* "$1"/.[!.]* "$1"/..?*; do
		[ -e "$entry" ] || [ -L "$entry" ] || continue
		[ "$(basename "$entry")" != "lost+found" ] || continue
		return 1
	done
	return 0
}

# Decides what to do with sge_root and prints one word, or a reason and a
# failure when the directory must not be touched:
#   installed  a complete installation, check its marker
#   resume     an installation of this deployment failed, remove and repeat
#   fresh      the directory is empty
# qm_install_state <sge_root> <deployment> <host>
qm_install_state() {
	local root="$1" deployment="$2" host="$3" found
	if [ -f "$root/.ocs-ready" ]; then
		echo "installed"
		return 0
	fi
	if [ -f "$root/.ocs-installing" ]; then
		found=$(ocs_marker_get "$root/.ocs-installing" deployment) || found=""
		if [ "$found" != "$deployment" ]; then
			echo "deployment '$found' is installing into $root. Use another sge_root."
			return 1
		fi
		found=$(ocs_marker_get "$root/.ocs-installing" qmaster_host) || found=""
		if ! ocs_same_host "$found" "$host"; then
			echo "qmaster host '$found' is installing into $root, this host is '$host'."
			return 1
		fi
		echo "resume"
		return 0
	fi
	if ! qm_dir_is_empty "$root"; then
		echo "$root is not empty and holds no installation of this module. Nothing is" \
			"changed there: use an empty directory as sge_root, or remove the old files."
		return 1
	fi
	echo "fresh"
}

# Removes what a failed installation of this deployment left behind. No
# execd has started yet then, they wait for the ready marker.
qm_remove_failed_install() {
	ocs_log "removing the incomplete installation of an earlier run"
	# systemd must not count the unit as started when inst_sge starts it again.
	systemctl stop "$QM_SLICE-qmaster.service" >/dev/null 2>&1 || true
	if [ -x "$OCS_SGE_ROOT/$OCS_SGE_CELL/common/sgemaster" ]; then
		"$OCS_SGE_ROOT/$OCS_SGE_CELL/common/sgemaster" stop >/dev/null 2>&1 || true
	fi
	pkill -x sge_qmaster || true
	# The qmaster has to be gone before its spool directory goes.
	for _ in 1 2 3 4 5 6 7 8 9 10; do
		pgrep -x sge_qmaster >/dev/null || break
		sleep 1
	done
	# The munge key copy goes too, so that the chown of the next attempt
	# never reaches it.
	rm -rf "${OCS_SGE_ROOT:?}/${OCS_SGE_CELL:?}" "${OCS_SGE_ROOT:?}/.munge" \
		"${QM_LOCAL_SPOOL:?}" "${OCS_SPOOL_DIR:?}/spooldb" "${QM_TLS_DIR:?}"
}

qm_write_marker() {
	cat >"$1.new" <<MARKER
deployment=$OCS_DEPLOYMENT
qmaster_host=$(hostname)
version=$OCS_VERSION
MARKER
	mv "$1.new" "$1"
}

# SELinux does not let systemd execute a file on the shared file system
# (nfs_t), and inst_sge starts the qmaster through the unit it installs.
# The drop-in is written first and lets the local /bin/sh run the script.
# After a reboot the unit waits for the network file systems and for munge.
qm_service_dropin() {
	local dir="$QM_UNIT_DIR/$QM_SLICE-qmaster.service.d"
	local script="$OCS_SGE_ROOT/$OCS_SGE_CELL/common/sgemaster"
	install -d -m 0755 "$dir"
	cat >"$dir/10-shared-file-system.conf" <<DROPIN
[Unit]
Wants=munge.service
After=remote-fs.target munge.service

[Service]
ExecStart=
ExecStart=/bin/sh $script start
ExecStop=
ExecStop=/bin/sh $script stop
DROPIN
	# inst_sge reloads systemd only when it writes the unit, which it does
	# not do again after a failed installation.
	systemctl daemon-reload
}

# The options of inst_sge for the security mode of the cluster.
qm_security_options() {
	if [ "$OCS_ENABLE_TLS" = "true" ]; then
		echo "-munge -tls"
	else
		echo "-munge"
	fi
}

# The scheduler writes the name of a host into its TLS certificate. Up to
# 9.1.8 that fails silently for more than 64 characters, and no client can
# connect to the qmaster then. Prints the reason and fails for such a name.
# qm_check_tls_host_name <full host name>
qm_check_tls_host_name() {
	[ "$OCS_ENABLE_TLS" = "true" ] || return 0
	[ "${#1}" -gt 64 ] || return 0
	echo "the name of this host, $1, has ${#1} characters. With TLS the scheduler" \
		"supports at most 64: use a shorter deployment_name, or set enable_tls to false."
	return 1
}

# Checks the security mode of an existing installation against enable_tls.
# Prints the reason and fails if they differ.
# qm_check_security_mode <bootstrap file>
qm_check_security_mode() {
	local mode installed="false"
	mode=$(awk '$1 == "security_mode" { print $2 }' "$1")
	case ",$mode," in
	*,tls,*) installed="true" ;;
	esac
	if [ "$installed" != "$OCS_ENABLE_TLS" ]; then
		echo "the cluster is installed with security_mode $mode, enable_tls is $OCS_ENABLE_TLS." \
			"Changing it does not convert a cluster: set enable_tls back to $installed."
		return 1
	fi
}

qm_install() {
	local arch name options reason
	reason=$(qm_check_tls_host_name "$(hostname -f)") || ocs_die "$reason"
	options=$(qm_security_options)
	arch=$(ocs_detect_arch)
	qm_write_marker "$QM_INSTALLING_MARKER"
	qm_fetch_packages "$arch"

	ocs_log "unpacking $QM_PREFIX $OCS_VERSION into $OCS_SGE_ROOT"
	# shellcheck disable=SC2086
	for name in $(qm_package_names "$arch" $OCS_EXTRA_PACKAGES); do
		tar xzf "$QM_PACKAGE_DIR/$QM_PREFIX-$OCS_VERSION-$name.tar.gz" -C "$OCS_SGE_ROOT" --no-same-owner
	done
	install -d -o "$OCS_ADMIN_USER" -g "$OCS_ADMIN_USER" "$OCS_SPOOL_DIR"
	# Safe: qm_install_state made sure that the directory held nothing else.
	chown -R "$OCS_ADMIN_USER:$OCS_ADMIN_USER" "$OCS_SGE_ROOT"

	qm_install_template "$(hostname)" >"$OCS_SGE_ROOT/ocs-install.conf"
	qm_service_dropin
	ocs_log "installing the qmaster: inst_sge -m $options"
	# shellcheck disable=SC2086
	if ! (cd "$OCS_SGE_ROOT" && ./inst_sge -m $options -auto "$OCS_SGE_ROOT/ocs-install.conf") >"$QM_INSTALL_LOG" 2>&1; then
		tail -40 "$QM_INSTALL_LOG"
		ocs_die "inst_sge failed, full log: $QM_INSTALL_LOG"
	fi
	[ -r "$OCS_SGE_ROOT/$OCS_SGE_CELL/common/settings.sh" ] ||
		ocs_die "inst_sge left no installation behind, full log: $QM_INSTALL_LOG"
}

# Checks the marker of an existing installation against this deployment.
# Prints the reason and fails if the installation must not be used.
# qm_check_marker <marker file> <deployment> <host> <version> <local spool dir>
qm_check_marker() {
	local marker="$1" deployment="$2" host="$3" version="$4" spool="$5" found
	found=$(ocs_marker_get "$marker" deployment) || found=""
	if [ "$found" != "$deployment" ]; then
		echo "the installation belongs to deployment '$found', not '$deployment'." \
			"Use another sge_root, or remove the old installation from the file system."
		return 1
	fi
	found=$(ocs_marker_get "$marker" qmaster_host) || found=""
	if ! ocs_same_host "$found" "$host"; then
		echo "the installation was made by qmaster host '$found', this host is '$host'."
		return 1
	fi
	found=$(ocs_marker_get "$marker" version) || found=""
	if [ "$found" != "$version" ]; then
		echo "version $found is installed, scheduler_version is $version. Changing the" \
			"version does not upgrade a cluster: set scheduler_version back to $found."
		return 1
	fi
	if [ ! -d "$spool" ]; then
		echo "the qmaster spool directory $spool is missing: the qmaster VM was replaced." \
			"The cluster has to be installed again, see the README of the ocs-qmaster module."
		return 1
	fi
}

# Starts the qmaster through its service, so that systemd knows it, and
# with the start script itself if the service cannot start it.
qm_start_qmaster() {
	systemctl start "$QM_SLICE-qmaster.service" >/dev/null 2>&1 ||
		"$OCS_SGE_ROOT/$OCS_SGE_CELL/common/sgemaster" start || true
}

# After a reboot the service of the qmaster may have started before the
# shared file system was mounted, and a large cluster takes a while to load.
qm_ensure_running() {
	if ocs_retry 6 5 qconf -sconf global >/dev/null 2>&1; then
		return 0
	fi
	ocs_log "the qmaster does not answer, starting it"
	qm_start_qmaster
	ocs_retry 60 5 qconf -sconf global >/dev/null 2>&1 ||
		ocs_die "the qmaster does not answer, see $QM_LOCAL_SPOOL/messages"
}

# When the file server is unreachable while the host boots, the mount fails
# and neither the service of the qmaster nor this script gets to start it.
# A timer therefore mounts the file systems again and starts a qmaster
# that does not answer. It starts the qmaster only through its service: a
# qmaster started by the script itself would belong to the oneshot service
# of the timer, and systemd would end it together with the script.
qm_install_watch() {
	cat >"$QM_WATCH_SCRIPT" <<WATCH
#!/bin/bash
[ -f "$OCS_READY_MARKER" ] || timeout 15 mount -a -t nfs,nfs4,lustre 2>/dev/null || true
[ -f "$OCS_READY_MARKER" ] || exit 0
. "$OCS_SGE_ROOT/$OCS_SGE_CELL/common/settings.sh"
qconf -sconf global >/dev/null 2>&1 && exit 0
echo "the qmaster does not answer, starting it"
systemctl start munge.service
systemctl start "$QM_SLICE-qmaster.service"
WATCH
	chmod 755 "$QM_WATCH_SCRIPT"
	cat >"$QM_UNIT_DIR/ocs-qmaster-watch.service" <<UNIT
[Unit]
Description=Start the qmaster of the cluster if it does not answer

[Service]
Type=oneshot
TimeoutStartSec=90
ExecStart=$QM_WATCH_SCRIPT
UNIT
	cat >"$QM_UNIT_DIR/ocs-qmaster-watch.timer" <<UNIT
[Unit]
Description=Start the qmaster of the cluster if it does not answer

[Timer]
OnBootSec=5min
OnUnitActiveSec=2min

[Install]
WantedBy=timers.target
UNIT
	systemctl daemon-reload
	systemctl enable --now ocs-qmaster-watch.timer
}

# Prints the new value of qmaster_params: the entries this module owns are
# replaced and every other entry is kept. Entries may be separated by
# commas, blanks or both; the result is one comma separated line.
#
# A host that adds itself is an execution host only, and its name is not
# known before. A job that submits jobs or reads the configuration (srun of
# slurm-shim does) needs a submit host, so ALLOW_ANY_SUBMITHOSTS lets every
# host that reaches the qmaster act as one. That is safe here because every
# request is authenticated with munge, see sge_conf(5).
#
# The two ENABLE_RESCHEDULE entries widen reschedule_unknown, which alone
# covers only jobs with the rerun flag whose first host is lost: a parallel
# job is also rescheduled when another of its hosts is lost, and a job that
# cannot run again is ended instead of staying in state r on a host that no
# longer exists. Interactive jobs are not touched. Both entries do nothing
# while reschedule_unknown is 00:00:00.
# qm_merge_qmaster_params <current value> <network> <host group> <time>
qm_merge_qmaster_params() {
	local current="$1" cidr="$2" group="$3" remove_after="$4" kept
	# One newline for each of the three separators.
	# shellcheck disable=SC2020
	kept=$(echo "$current" | tr ', \t' '\n\n\n' |
		grep -v -e '^AUTO_ADD_HOSTS=' -e '^AUTO_REMOVE_HOSTS_AFTER=' -e '^ALLOW_ANY_SUBMITHOSTS=' \
			-e '^ENABLE_RESCHEDULE_KILL=' -e '^ENABLE_RESCHEDULE_SLAVE=' \
			-e '^none$' -e '^NONE$' -e '^$' |
		paste -sd, - || true)
	echo "${kept:+$kept,}ALLOW_ANY_SUBMITHOSTS=true,AUTO_ADD_HOSTS=$cidr:$group,AUTO_REMOVE_HOSTS_AFTER=$remove_after,ENABLE_RESCHEDULE_KILL=true,ENABLE_RESCHEDULE_SLAVE=true"
}

# Reads a configuration as qconf -sconf prints it and prints it with new
# values of qmaster_params, reschedule_unknown and max_unheard. Every other
# line passes through unchanged. qconf wraps long values with a trailing
# backslash, so the old value of qmaster_params may span several lines.
# qm_rewrite_global_conf <network> <host group> <time> <reschedule time> <max unheard>
qm_rewrite_global_conf() {
	local conf current new
	conf=$(cat)
	current=$(echo "$conf" | awk '
    $1 == "qmaster_params" { inside = 1; $1 = "" }
    inside { more = /\\$/; sub(/[[:space:]]*\\$/, ""); printf "%s ", $0; if (!more) exit }')
	new=$(qm_merge_qmaster_params "$current" "$1" "$2" "$3")
	echo "$conf" | awk -v new="$new" -v reschedule="$4" -v unheard="$5" '
    skip { skip = /\\$/; next }
    $1 == "qmaster_params" { print "qmaster_params               " new; found = 1; skip = /\\$/; next }
    $1 == "reschedule_unknown" { print "reschedule_unknown           " reschedule; set = 1; next }
    $1 == "max_unheard" { print "max_unheard                  " unheard; heard = 1; next }
    { print }
    END {
      if (!found) print "qmaster_params               " new
      if (!set) print "reschedule_unknown           " reschedule
      if (!heard) print "max_unheard                  " unheard
    }'
}

# Every job gets the settings for Open MPI through the default request file
# of the cluster, which qsub, qrsh and qlogin read. A line that is already
# there, also one an administrator changed, is left alone.
# qm_default_request <default request file>
qm_default_request() {
	local file="$1" setting missing=""
	for setting in $OCS_MPI_ENVIRONMENT; do
		grep -q -e "${setting%%=*}" "$file" 2>/dev/null || missing="${missing:+$missing,}$setting"
	done
	[ -n "$missing" ] || return 0
	printf '%s\n' "# Open MPI must keep full host names for qrsh -inherit with TLS." "-v $missing" >>"$file"
	chmod 644 "$file"
}

qm_configure() {
	local workdir output
	workdir=$(mktemp -d)
	# qconf -Mconf takes the name of the configuration from the file name.
	qconf -sconf global | qm_rewrite_global_conf "$OCS_EXEC_HOST_CIDR" "$QM_HOST_GROUP" "$OCS_AUTO_REMOVE_AFTER" \
		"$OCS_RESCHEDULE_AFTER" "$OCS_MAX_UNHEARD" >"$workdir/global"
	if ! output=$(qconf -Mconf "$workdir/global" 2>&1); then
		rm -rf "${workdir:?}"
		ocs_die "the qmaster refused the new configuration: $output"
	fi
	grep -e '^qmaster_params' -e '^reschedule_unknown' -e '^max_unheard' "$workdir/global"
	rm -rf "${workdir:?}"
}

# The daemons and this script work in sge_root as root, so a file that
# root creates there must belong to root: on a file system that squashes
# root it belongs to nobody, even where the directory lets everybody write.
qm_check_root_can_write() {
	local probe="$1/.ocs-write-test" owner
	rm -f "${probe:?}"
	touch "$probe" 2>/dev/null ||
		ocs_die "root cannot write to $1: the file system is full, read-only or squashes root"
	owner=$(stat -c '%u' "$probe")
	rm -f "${probe:?}"
	[ "$owner" = "0" ] ||
		ocs_die "a file that root creates in $1 belongs to UID $owner: the file system squashes root"
}

qm_main() {
	local state reason
	ocs_start_log
	ocs_log "qmaster boot script, deployment $OCS_DEPLOYMENT"
	ocs_install_packages
	ocs_create_admin_user
	ocs_configure_firewall
	ocs_configure_selinux
	ocs_wait_for_shared_root
	install -d "$OCS_SGE_ROOT"
	qm_start_munge

	state=$(qm_install_state "$OCS_SGE_ROOT" "$OCS_DEPLOYMENT" "$(hostname)") ||
		ocs_die "$OCS_SGE_ROOT cannot be used: $state"
	if [ "$state" = "installed" ]; then
		reason=$(qm_check_marker "$OCS_READY_MARKER" "$OCS_DEPLOYMENT" "$(hostname)" "$OCS_VERSION" "$QM_LOCAL_SPOOL") ||
			ocs_die "$OCS_SGE_ROOT cannot be used: $reason"
		reason=$(qm_check_security_mode "$OCS_SGE_ROOT/$OCS_SGE_CELL/common/bootstrap") ||
			ocs_die "$reason"
		ocs_log "the scheduler is installed in $OCS_SGE_ROOT, only updating the configuration"
		ocs_load_settings
		qm_ensure_running
	else
		[ "$state" = "fresh" ] || qm_remove_failed_install
		qm_check_root_can_write "$OCS_SGE_ROOT"
		qm_install
		ocs_load_settings
		qm_ensure_running
		qconf -mattr queue slots "$QM_QUEUE_SLOTS" all.q >/dev/null
		# Jobs run again when their host is lost, unless submitted with -r n.
		# Set once, so that a change of the administrator is kept.
		qconf -mattr queue rerun TRUE all.q >/dev/null
	fi

	qm_configure
	qm_default_request "$OCS_SGE_ROOT/$OCS_SGE_CELL/common/sge_request"
	qm_share_munge_key
	if [ "$state" != "installed" ]; then
		qm_write_marker "$OCS_READY_MARKER"
		rm -f "${QM_INSTALLING_MARKER:?}"
	fi
	qm_install_watch
	ocs_write_profile
	ocs_install_wait_ready
	ocs_set_status ready
	ocs_log "qmaster boot script done"
	wall "******* Open Cluster Scheduler qmaster configuration complete *******" || true
}

# The tests load the functions without running the script.
if [ "${OCS_SOURCE_ONLY:-}" != "1" ]; then
	set -euo pipefail
	qm_main
fi
