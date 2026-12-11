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

# Configure Multi-NIC Managed Lustre rails: policy-based routing on each
# secondary rail + LNet module options.
#
# Exits 0 on every non-fatal condition. A node that cannot be configured must
# still boot and mount Lustre in single-rail mode.
#
# Parameters are read from /etc/google/multinic-lustre.env, else defaults.
set -u

MD="http://metadata.google.internal/computeMetadata/v1/instance"
# All waits and retries share one deadline so the script stays inside the
# unit's TimeoutStartSec=180.
DEADLINE=$((SECONDS + 150))

# Prints the metadata value and returns 0. Returns 1 on any permanent HTTP error
# (e.g. 404 for a missing key) or when the deadline passes.
#
# Retried until the deadline: connection errors and timeouts (code 000), plus
# the HTTP codes curl --retry treats as transient (408, 429, 5xx). On first boot
# google-guest-agent applies netplan after network-online.target, and
# systemd-networkd briefly drops nic0's DHCP lease. During that window curl
# fails with "network unreachable" or a DNS error, which curl --retry does not
# retry. So the retry loop is done here.
#
# A 404 is returned at once, so walking network-interfaces/<idx> still stops at
# the first missing index.
md_get() {
	local resp code
	while :; do
		resp="$(curl -s --connect-timeout 2 --max-time 5 -w '\n%{http_code}' \
			-H "Metadata-Flavor: Google" "${MD}/$1" 2>/dev/null)"
		code="${resp##*$'\n'}"
		case "$code" in
		200)
			printf '%s' "${resp%$'\n'*}"
			return 0
			;;
		000 | 408 | 429 | 5??) ;;
		*) return 1 ;;
		esac
		((SECONDS >= DEADLINE)) && return 1
		sleep 1
	done
}

# Prints nic0's Linux interface name: the interface whose MAC matches the
# metadata network-interfaces/0/mac, else the one holding the main-table
# default route. Prints nothing if neither is found. md_get retries through
# the first-boot DHCP gap described above it.
primary_nic() {
	local mac addr
	mac="$(md_get network-interfaces/0/mac)" || mac=""
	addr="$(grep -lxF "${mac:-none}" /sys/class/net/*/address 2>/dev/null | head -n 1)"
	if [[ -n "$addr" ]]; then
		addr="${addr%/address}"
		printf '%s' "${addr##*/}"
		return 0
	fi
	ip route show default 2>/dev/null | awk '/default/ {print $5; exit}'
}

# --wait-mount <path>: run by slurmd's ExecStartPre (drop-in from the module).
# Returns once <path> is mounted, so slurmd does not take jobs while a failed
# boot-time Lustre mount waits for multi-nic-lustre-check.timer to remount it.
# Returns at once if <path> is not a Lustre mount in /etc/fstab (e.g. first
# boot, before slurm-gcp writes fstab). slurmd's TimeoutStartSec bounds the wait.
if [[ "${1:-}" == "--wait-mount" ]]; then
	mnt="${2:-}"
	[[ -n "$mnt" ]] || exit 0
	awk -v m="$mnt" '$2 == m && $3 == "lustre" { f = 1 } END { exit !f }' \
		/etc/fstab 2>/dev/null || exit 0
	if ! mountpoint -q "$mnt"; then
		echo "multi-nic-lustre: waiting for ${mnt} to be mounted"
		until mountpoint -q "$mnt"; do sleep 2; done
		echo "multi-nic-lustre: ${mnt} is mounted"
	fi
	exit 0
fi

# --check: run periodically by multi-nic-lustre-check.timer. When a rail NIC
# loses its IPv4 address, the kernel deletes every route through it in all
# tables. Network managers drop and re-acquire the address on every reconfigure
# (e.g. the guest agent's netplan reload on each boot, a systemd-networkd
# restart, DHCP lease loss) and restore only the routes they own. This puts
# back the default route and source rule of each rail recorded by the last
# full run. Logs (at notice level) only when it repairs something.
if [[ "${1:-}" == "--check" ]]; then
	STATE_DIR=/run/multi-nic-lustre
	# Empty or missing: no rails were configured (single-rail), nothing to do.
	[[ -s "${STATE_DIR}/rails" ]] || exit 0
	# Cleared when a rail has no address or no route yet; failed mounts are
	# retried only once every rail is usable, since LNet fails again otherwise.
	ready=1
	while read -r nic table gw; do
		[[ -n "$nic" && -n "$table" && -n "$gw" ]] || continue
		ip="$(ip -4 -o addr show dev "$nic" 2>/dev/null | awk '{print $4}' | cut -d/ -f1 | head -n 1)"
		# No address yet: the network manager is mid-reconfigure; next run.
		if [[ -z "$ip" ]]; then
			ready=0
			continue
		fi
		if ! ip route show table "$table" 2>/dev/null | grep -q '^default '; then
			if ip route replace default via "$gw" dev "$nic" table "$table"; then
				logger -t multi-nic-lustre -p daemon.notice "restored default route for ${nic} in ${table}"
			else
				ready=0
				continue
			fi
		fi
		# Drop rules left for a previous address, then ensure the current one.
		ip rule show | awk -v t="$table" -v ip="$ip" \
			'$2 == "from" && $4 == "lookup" && $5 == t && $3 != ip { print $3 }' |
			while read -r old; do ip rule del from "$old" table "$table"; done
		if ! ip rule show | grep -qE "from ${ip//./\\.} lookup ${table}( |\$)"; then
			if ip rule add from "$ip" table "$table"; then
				logger -t multi-nic-lustre -p daemon.notice "restored rule from ${ip} for ${nic}"
			else
				ready=0
			fi
		fi
	done <"${STATE_DIR}/rails"
	# nic0 must have its address back too, or the retried mount fails again.
	primary="$(cat "${STATE_DIR}/primary" 2>/dev/null || true)"
	if [[ -n "$primary" ]] && ! ip -4 -o addr show dev "$primary" 2>/dev/null | grep -q ' inet '; then
		ready=0
	fi
	((ready)) || exit 0
	# systemd does not retry a failed mount. A boot-time Lustre mount fails if
	# LNet starts while the guest agent's netplan reload has briefly removed a
	# NIC's address. Retry only Lustre mount units in the failed state: a mount
	# the user unmounted is inactive, not failed, and is left alone.
	# --no-block: a mount that cannot succeed (e.g. Lustre unreachable) would
	# otherwise hold this run for the mount timeout. At most one retry per unit
	# per minute, so an outage does not cause a retry every timer tick.
	systemctl list-units --type=mount --state=failed --no-legend --plain 2>/dev/null |
		awk '{print $1}' | while read -r unit; do
		[[ "$(systemctl show -p Type --value "$unit" 2>/dev/null)" == "lustre" ]] || continue
		stamp="${STATE_DIR}/retry.${unit}"
		if [[ -e "$stamp" ]] && (($(date +%s) - $(stat -c %Y "$stamp") < 60)); then
			continue
		fi
		touch "$stamp"
		logger -t multi-nic-lustre -p daemon.notice "retrying failed mount ${unit}"
		systemctl restart --no-block "$unit"
	done
	exit 0
fi

# shellcheck source=/dev/null
[[ -r /etc/google/multinic-lustre.env ]] && . /etc/google/multinic-lustre.env
LNET_OPTIONS="${MULTINIC_LNET_OPTIONS:-lnet_numa_range=1000000 lnet_peer_discovery_disabled=1}"
TABLE_ID="${MULTINIC_TABLE_BASE:-101}"
RPF="${MULTINIC_RP_FILTER:-2}"

# Ensure /etc/iproute2/rt_tables exists so setup_rail() can register the
# lustre_table_<nic> name. Newer iproute2 (>= 6.5) does not create it.
RT_TABLES=/etc/iproute2/rt_tables
mkdir -p /etc/iproute2
touch "$RT_TABLES"
MARKER="# Managed by multi-nic-lustre-setup.sh"
RAILS_STATE=/run/multi-nic-lustre/rails
# Rails are collected in a temp file and moved into place only after the rail
# loop, so --check never reads a partial list and a run that exits early (e.g.
# a metadata error on a manual restart) keeps the last good list.
RAILS_TMP="${RAILS_STATE}.tmp.$$"
trap 'rm -f "$RAILS_TMP"' EXIT
{ mkdir -p "${RAILS_STATE%/*}" && : >"$RAILS_TMP"; } 2>/dev/null || true

# Configure one secondary rail: $1 = Linux ifname, $2 = gateway from metadata.
# Returns non-zero if the rail cannot be used.
setup_rail() {
	local nic="$1" gw="$2" table="lustre_table_$1" ip

	# rp_filter=2 is required: replies from the Lustre servers arrive
	# on whichever rail LNet chose, not necessarily the rail owning the route,
	# and strict reverse-path filtering would drop them.
	sysctl -w "net.ipv4.conf.${nic}.rp_filter=${RPF}" || true

	if ! grep -q " ${table}\$" "$RT_TABLES"; then
		# Skip IDs another tool already named or populated; 253+ are reserved.
		while grep -q "^${TABLE_ID}[[:space:]]" "$RT_TABLES" ||
			[[ -n "$(ip route show table "$TABLE_ID" 2>/dev/null)" ]]; do
			TABLE_ID=$((TABLE_ID + 1))
			((TABLE_ID > 252)) && return 1
		done
		echo "${TABLE_ID} ${table}" >>"$RT_TABLES"
		TABLE_ID=$((TABLE_ID + 1))
	fi

	# Secondary NICs may take seconds after network-online.target for DHCP.
	# Bounded wait; never block boot indefinitely.
	for _ in $(seq 1 60); do
		ip="$(ip -4 -o addr show dev "$nic" | awk '{print $4}' | cut -d/ -f1 | head -n 1)"
		[[ -n "$ip" ]] && break
		((SECONDS >= DEADLINE)) && break
		sleep 1
	done
	[[ -n "$ip" && -n "$gw" ]] || return 1

	# Safe to re-run: the route is replaced and the rule is added only if
	# missing. Nothing is deleted, so a restart does not interrupt Lustre traffic.
	# Retried until the deadline: the address is a /32, so the kernel rejects the
	# gateway ("Nexthop has invalid gateway") until systemd-networkd installs its
	# on-link route. On first boot the guest-agent netplan reload removes and
	# re-adds that route seconds after the address comes back.
	until ip route replace default via "$gw" dev "$nic" table "$table"; do
		((SECONDS >= DEADLINE)) && return 1
		sleep 1
	done
	if ! ip rule show | grep -qE "from ${ip//./\\.} lookup ${table}( |\$)"; then
		ip rule add from "$ip" table "$table" || return 1
	fi

	# Recorded for --check (see above). Best effort: never fail the rail.
	echo "${nic} ${table} ${gw}" 2>/dev/null >>"$RAILS_TMP" || true
}

# Resolve nic0 before reading the rest of the metadata. md_get (via
# primary_nic) covers the DHCP gap on first boot described above md_get().
PRIMARY_NIC="$(primary_nic)"
PRIMARY_VPC="$(md_get network-interfaces/0/network)"
if [[ -z "$PRIMARY_VPC" ]]; then
	echo "multi-nic-lustre: no nic0 metadata"
	exit 0
fi

LUSTRE_CONF=/etc/modprobe.d/lustre.conf
PRIMARY_STATE="${RAILS_STATE%/*}/primary"
# Single-rail mode: drop rails written on an earlier boot so LNet does not try
# NICs that are no longer usable (the file is removed only if this script
# created it), and leave nothing for --check to repair or retry.
single_rail() {
	grep -qxF "$MARKER" "$LUSTRE_CONF" 2>/dev/null && rm -f "$LUSTRE_CONF"
	rm -f "$RAILS_STATE" "$PRIMARY_STATE"
	echo "multi-nic-lustre: ${1}, single-rail mode"
	exit 0
}
# Without nic0's name there is no LNet network to add rails to.
[[ -n "$PRIMARY_NIC" ]] || single_rail "nic0 interface not found"

# Any non-primary interface in the same VPC as nic0 is a Lustre rail; GPU RDMA
# NICs live in their own VPC and are skipped. The Linux name is found by MAC.
# Only rails that were fully configured are handed to LNet.
RAILS=""
IDX=1
while NIC_VPC="$(md_get "network-interfaces/${IDX}/network")" && [[ -n "$NIC_VPC" ]]; do
	if [[ "$NIC_VPC" == "$PRIMARY_VPC" ]]; then
		MAC="$(md_get "network-interfaces/${IDX}/mac")"
		ADDR="$(grep -lxF "${MAC:-none}" /sys/class/net/*/address 2>/dev/null | head -n 1)"
		NIC="${ADDR%/address}"
		NIC="${NIC##*/}"
		if [[ "$NIC" == "$PRIMARY_NIC" ]]; then
			echo "multi-nic-lustre: nic${IDX} (${NIC}) is the primary interface, skipping"
		elif [[ -n "$NIC" ]] && setup_rail "$NIC" "$(md_get "network-interfaces/${IDX}/gateway")"; then
			RAILS="${RAILS},${NIC}"
		else
			echo "multi-nic-lustre: nic${IDX} (${NIC:-no ifname}) not usable, skipping"
		fi
	fi
	IDX=$((IDX + 1))
done

[[ -n "$RAILS" ]] || single_rail "no secondary Lustre NIC configured"
mv -f "$RAILS_TMP" "$RAILS_STATE" 2>/dev/null || true
printf '%s\n' "$PRIMARY_NIC" 2>/dev/null >"$PRIMARY_STATE" || true

NETWORKS="tcp0(${PRIMARY_NIC}${RAILS})"
mkdir -p /etc/modprobe.d
printf '%s\noptions lnet networks="%s" %s\n' "$MARKER" "$NETWORKS" "$LNET_OPTIONS" >"$LUSTRE_CONF"

# LNet reads these options only when the module loads.
LIVE="$(cat /sys/module/lnet/parameters/networks 2>/dev/null || true)"
if [[ -n "$LIVE" && "$LIVE" != "$NETWORKS" ]]; then
	echo "multi-nic-lustre: WARNING lnet already loaded with networks=${LIVE}; ${NETWORKS} takes effect after reboot"
fi

echo "multi-nic-lustre: configured ${NETWORKS}"
exit 0
