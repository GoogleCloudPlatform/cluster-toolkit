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

# Startup script to prepare a new VM to host the web application for the
# Multi-platform HPC Application System

# based on a Rocky Linux 9 system

#set -v

# Obtain metadata of this server
#
GCP_PROJECT=$(curl --silent --show-error http://metadata.google.internal/computeMetadata/v1/project/project-id -H "Metadata-Flavor: Google")
SERVER_IP_ADDRESS=$(curl --silent --fail http://metadata.google.internal/computeMetadata/v1/instance/network-interfaces/0/access-configs/0/external-ip -H "Metadata-Flavor: Google")
if [ -z "${SERVER_IP_ADDRESS}" ]; then
	# No public IP.  Fall back to internal
	SERVER_IP_ADDRESS=$(curl --silent --fail http://metadata.google.internal/computeMetadata/v1/instance/network-interfaces/0/ip -H "Metadata-Flavor: Google")
fi
SERVER_HOSTNAME=$(curl --silent --fail http://metadata/computeMetadata/v1/instance/attributes/hostname -H "Metadata-Flavor: Google")
config_bucket=$(curl --silent --show-error http://metadata/computeMetadata/v1/instance/attributes/webserver-config-bucket -H "Metadata-Flavor: Google")
state_bucket=$(curl --silent --show-error http://metadata/computeMetadata/v1/instance/attributes/terraform-state-bucket -H "Metadata-Flavor: Google")
c2_topic=$(curl --silent --show-error http://metadata/computeMetadata/v1/instance/attributes/ghpcfe-c2-topic -H "Metadata-Flavor: Google")
deploy_mode=$(curl --silent --show-error http://metadata/computeMetadata/v1/instance/attributes/deploy_mode -H "Metadata-Flavor: Google")
deployment_name=$(curl --silent --show-error http://metadata/computeMetadata/v1/instance/attributes/deployment_name -H "Metadata-Flavor: Google")

# Exit if deployment already exists to stop startup script running on reboots
#
if [[ -f /opt/gcluster/.setup_complete || (-f /etc/systemd/system/gcluster.service && ! -f /var/lib/gcluster-setup.started) ]]; then
	printf "It appears gcluster has already been deployed. Exiting...\n"
	gcloud storage rm "gs://${config_bucket}/webserver/config" 2>/dev/null || true
	gcloud storage rm "gs://${config_bucket}/webserver/deployment.tar.gz" 2>/dev/null || true
	exit 0
fi

touch /var/lib/gcluster-setup.started

WORKDIR=$(umask 077 && mktemp -d) || exit 1
trap 'rm -rf -- "${WORKDIR}"' EXIT

download_verified() {
	local url="$1"
	local sha256="$2"
	local dest="$3"
	if ! curl --fail --silent --show-error --location --retry 5 \
		--proto '=https' --tlsv1.2 --output "${dest}" "${url}"; then
		rm -f "${dest}"
		echo "ERROR: Failed to download ${url}" >&2
		return 1
	fi
	if ! printf '%s  %s\n' "${sha256}" "${dest}" | sha256sum --check --status; then
		rm -f "${dest}"
		echo "ERROR: Checksum verification failed for ${url}" >&2
		return 1
	fi
}

printf "\n############## Setting SELinux to Permissive ###############\n"
setenforce 0
sed -i -e 's/SELINUX=enforcing/SELINUX=permissive/g' /etc/selinux/config

printf "####################\n#### Installing required packages\n####################\n"
dnf install -y epel-release
dnf update -y --security
dnf update -y expat
dnf config-manager --add-repo https://rpm.releases.hashicorp.com/RHEL/hashicorp.repo

dnf install -y terraform
dnf install --best -y google-cloud-cli nano make gcc python3.12-devel unzip git \
	rsync wget nginx bind-utils policycoreutils-python-utils \
	packer supervisor python3-certbot-nginx jq
YQ_VERSION="v4.13.4"
YQ_SHA256="11092943c548232bc670504303807e5f4b68adc9690fae74069c1c7f5dff0f3f"
download_verified \
	"https://github.com/mikefarah/yq/releases/download/${YQ_VERSION}/yq_linux_amd64" \
	"${YQ_SHA256}" "${WORKDIR}/yq" || exit 1
install -m 0755 "${WORKDIR}/yq" /usr/local/bin/yq || exit 1
rm -f "${WORKDIR}/yq"

SHELLCHECK_VERSION="v0.11.0"
SHELLCHECK_SHA256="8c3be12b05d5c177a04c29e3c78ce89ac86f1595681cab149b65b97c4e227198"
download_verified \
	"https://github.com/koalaman/shellcheck/releases/download/${SHELLCHECK_VERSION}/shellcheck-${SHELLCHECK_VERSION}.linux.x86_64.tar.xz" \
	"${SHELLCHECK_SHA256}" "${WORKDIR}/shellcheck.tar.xz" || exit 1
tar -xJf "${WORKDIR}/shellcheck.tar.xz" --strip-components=1 \
	-C /usr/local/bin "shellcheck-${SHELLCHECK_VERSION}/shellcheck" || exit 1
rm -f "${WORKDIR}/shellcheck.tar.xz"

# Install Grafana
curl --fail -sSL --proto '=https' --tlsv1.2 --output "${WORKDIR}/grafana-gpg.key" https://rpm.grafana.com/gpg.key || exit 1
rpm --import "${WORKDIR}/grafana-gpg.key" || exit 1
rm -f "${WORKDIR}/grafana-gpg.key"

tee /etc/yum.repos.d/grafana.repo <<EOL
[grafana]
name=grafana
baseurl=https://rpm.grafana.com
repo_gpgcheck=1
enabled=1
gpgcheck=1
gpgkey=https://rpm.grafana.com/gpg.key
sslverify=1
sslcacert=/etc/pki/tls/certs/ca-bundle.crt
exclude=*beta*
EOL

dnf install -y grafana

# Build and install a newer SQLite for Django. Django 6.1 needs SQLite 3.37 or
# later; the OS packages are older (3.34.1 on Rocky Linux 9) and fail with:
# "django.db.utils.NotSupportedError: SQLite 3.37 or later is required".

# Download the SQLite source tarball into the current directory and verify it.
# www2 and www3 are sqlite.org's own mirror hosts and serve the same file, so a
# single unreachable host does not end the whole startup. IPv4 only: these VMs
# have no IPv6 route, and wget gives up without retrying when the last address
# it tries is unreachable.
download_sqlite() {
	local year="$1"
	local tarball="$2"
	local sha256="$3"
	local hosts=(www.sqlite.org www2.sqlite.org www3.sqlite.org)
	local attempt host

	for attempt in 1 2 3; do
		for host in "${hosts[@]}"; do
			if wget --inet4-only --tries=1 --connect-timeout=20 --read-timeout=60 \
				--output-document="$tarball" "https://${host}/${year}/${tarball}" &&
				echo "${sha256}  ${tarball}" | sha256sum --check --status; then
				return 0
			fi
			echo "WARNING: No valid ${tarball} from ${host} (attempt ${attempt} of 3)"
			rm -f "$tarball"
		done
		if [ "$attempt" -lt 3 ]; then
			sleep $((attempt * 10))
		fi
	done
	return 1
}

install_sqlite() {
	local src_dir="/usr/local/src"
	# sqlite.org publishes SHA3-256 only; for this file it is
	# 6cc831c9f588b637e5bd48d9fbf28e58737e08daf825c81085fb8e0a0b8ad14c.
	local year="2025"
	local tarball="sqlite-autoconf-3490100.tar.gz"
	local sha256="106642d8ccb36c5f7323b64e4152e9b719f7c0215acf5bfeac3d5e7f97b59254"

	cd "$src_dir" || {
		echo "ERROR: Could not change directory to $src_dir"
		exit 1
	}

	if ! download_sqlite "$year" "$tarball" "$sha256"; then
		echo "ERROR: Failed to download SQLite (${tarball}) from sqlite.org and its mirrors"
		exit 1
	fi

	tar xzf "$tarball"
	cd "${tarball%.tar.gz}" || exit 1
	./configure --prefix=/usr/local
	make
	sudo make install
	echo "/usr/local/lib" | sudo tee /etc/ld.so.conf.d/sqlite3.conf
	sudo ldconfig
}

install_sqlite

python3.12 -m ensurepip --upgrade

pip3.12 install --require-hashes -r "$(dirname "$0")/requirements.txt"

# Set Python3.12 as default Python3
echo '2' | update-alternatives --config python3
# Download configuration file into a private temporary directory
#
CONFIG_FILE="${WORKDIR}/config"
(umask 077 && gcloud storage cp "gs://${config_bucket}/webserver/config" "${CONFIG_FILE}") || exit 1

# Load configurations
#
DJANGO_USERNAME=$(/usr/local/bin/yq e '.django_username' "${CONFIG_FILE}") || exit 1
DJANGO_PASSWORD=$(/usr/local/bin/yq e '.django_password' "${CONFIG_FILE}") || exit 1
DJANGO_EMAIL=$(/usr/local/bin/yq e '.django_email' "${CONFIG_FILE}") || exit 1
GOOGLE_CLIENT_ID=$(/usr/local/bin/yq e '.google_client_id' "${CONFIG_FILE}") || exit 1
GOOGLE_CLIENT_SECRET=$(/usr/local/bin/yq e '.google_client_secret' "${CONFIG_FILE}") || exit 1
repo_fork=$(/usr/local/bin/yq e '.git_fork' "${CONFIG_FILE}") || exit 1
repo_branch=$(/usr/local/bin/yq e '.git_branch' "${CONFIG_FILE}") || exit 1
rm -f -- "${CONFIG_FILE}"

printf "\n####################\n#### Creating firewall & SELinux rules\n####################\n"
printf "Adding rule for port 22 (ssh): "
firewall-cmd --permanent --add-port=22/tcp
printf "Adding rule for port 80: "
firewall-cmd --permanent --add-port=80/tcp
printf "Adding rule for port 443: "
firewall-cmd --permanent --add-port=443/tcp
printf "Reloading firewall: "
firewall-cmd --reload
setsebool httpd_can_network_connect on -P

printf "\n####################\n#### Create gcluster user & create deployment key\n####################\n"
printf "Adding gcluster user...\n"
#
# The gcluster user may already have been created by the google_guest_agent
#
# - This agent picks up any users identified in the GCP project ssh-keys
#   metadata and automatically creates user accounts (and dirs in /home) on
#   the VM.
#
# - The gcluster ssh-key will only exist if the admin has used it with gcloud,
#   however, this is a gotcha - we need the gcluster $HOME be /opt/gcluster,
#   otherwise the webserver will not deploy.
#
# - Need to make sure gcluster account as we need it to be.  Simplest thing to
#   do, is remove the account if it already exists.
#
# - Create the account as required, as a system account
#   (Note: if google_guest_agent creates the account, it is not a system account
#    so it is better to recreate it as one, rather than just usermod it).
#
if id gcluster >/dev/null 2>&1; then
	systemctl stop gcluster.service supervisord.service 2>/dev/null || true
	userdel -r gcluster 2>/dev/null
fi
useradd -r -m -d /opt/gcluster gcluster

# Clean up anything we may have missed
#
chown gcluster:gcluster -R /opt/gcluster

if [ "${deploy_mode}" == "git" ]; then
	sudo -u gcluster -H git -C /opt/gcluster clone --branch="${repo_branch}" -- "https://github.com/${repo_fork}/cluster-toolkit.git"
elif [ "${deploy_mode}" == "tarball" ]; then
	printf "\n####################\n#### Download web application files\n####################\n"
	TARBALL_FILE="${WORKDIR}/deployment.tar.gz"
	(umask 077 && gcloud storage cp "gs://${config_bucket}/webserver/deployment.tar.gz" "${TARBALL_FILE}") || exit 1
	# shellcheck disable=SC2024
	sudo -u gcluster -H tar -C /opt/gcluster -xzf - <"${TARBALL_FILE}" || exit 1
	rm -f -- "${TARBALL_FILE}"
fi

# Install pinned Go toolchain (kept >= go.mod version)
GO_VERSION="go1.26.12"
GO_SHA256="625e6b3f7170876645a980a9c5813c1bba8b3182ba2d06f002b8dcbb599b9f1f"
GO_ARCHIVE="${WORKDIR}/${GO_VERSION}.linux-amd64.tar.gz"
download_verified "https://go.dev/dl/${GO_VERSION}.linux-amd64.tar.gz" "${GO_SHA256}" "${GO_ARCHIVE}" || exit 1
rm -rf /usr/local/go && tar -C /usr/local -xzf "${GO_ARCHIVE}" || exit 1
rm -f -- "${GO_ARCHIVE}"

# Add path entry for Go binaries to bashrc for all users (only works on future logins)
# shellcheck disable=SC2016
echo 'export PATH=$PATH:/usr/local/go/bin:~/go/bin' >>/etc/bashrc

GCP_PROJECT="${GCP_PROJECT}" \
	config_bucket="${config_bucket}" \
	state_bucket="${state_bucket}" \
	c2_topic="${c2_topic}" \
	deployment_name="${deployment_name}" \
	DJANGO_USERNAME="${DJANGO_USERNAME}" \
	DJANGO_PASSWORD="${DJANGO_PASSWORD}" \
	DJANGO_EMAIL="${DJANGO_EMAIL}" \
	GOOGLE_CLIENT_ID="${GOOGLE_CLIENT_ID}" \
	GOOGLE_CLIENT_SECRET="${GOOGLE_CLIENT_SECRET}" \
	SERVER_HOSTNAME="${SERVER_HOSTNAME}" \
	SERVER_IP_ADDRESS="${SERVER_IP_ADDRESS}" \
	su -w GCP_PROJECT,config_bucket,state_bucket,c2_topic,deployment_name,DJANGO_USERNAME,DJANGO_PASSWORD,DJANGO_EMAIL,GOOGLE_CLIENT_ID,GOOGLE_CLIENT_SECRET,SERVER_HOSTNAME,SERVER_IP_ADDRESS \
	- gcluster -c /bin/bash <<'EOF' || exit 1
  set -eo pipefail
  export -n DJANGO_PASSWORD GOOGLE_CLIENT_SECRET
  cd /opt/gcluster/cluster-toolkit/community/front-end/ofe

  printf "\nDownloading Frontend dependencies...\n"
  mkdir dependencies
  pushd dependencies
  git clone -b v0.21.0 --depth 1 https://github.com/spack/spack.git
  printf "\npre-generating Spack package list\n"
  ./spack/bin/spack list > /dev/null
  popd

  printf "\nDownloading ghpc dependencies...\n"
  go install github.com/terraform-docs/terraform-docs@v0.16.0
  go install github.com/google/addlicense@v1.2.0
  pushd /opt/gcluster/cluster-toolkit
  make
  popd

  printf "\nEstablishing django environment..."
  python3.12 -m venv /opt/gcluster/django-env
  source /opt/gcluster/django-env/bin/activate
  printf "\nInstalling pip...\n"
  pip install --require-hashes -r /opt/gcluster/cluster-toolkit/community/front-end/ofe/infrastructure_files/gcs_bucket/webserver/django_requirements.txt
  printf "\nInstalling pip requirements...\n"
  pip install --require-hashes -r /opt/gcluster/cluster-toolkit/community/front-end/ofe/requirements.txt

  printf "Generating configuration file for backend..."
  (
    umask 077
    python -c '
import os, yaml
cfg = {
    "config": {
        "server": {
            "host_type": "GCP",
            "gcp_project": os.environ["GCP_PROJECT"],
            "gcs_bucket": os.environ["config_bucket"],
            "terraform_state_bucket": os.environ["state_bucket"],
            "c2_topic": os.environ["c2_topic"],
            "deployment_name": os.environ["deployment_name"],
        }
    }
}
with open("configuration.yaml", "w", encoding="utf-8") as fp:
    yaml.safe_dump(cfg, fp, sort_keys=False)
'
  ) || exit 1

  printf "\nInitalising Django environments...\n"
  mkdir -m 700 /opt/gcluster/run
  pushd website
  (umask 077 && python manage.py makemigrations ghpcfe && python manage.py migrate)
  chmod 600 db.sqlite3
  printf "\nCreating django super user..."
  DJANGO_SUPERUSER_PASSWORD="${DJANGO_PASSWORD}" python manage.py createsuperuser --username "${DJANGO_USERNAME}" --email "${DJANGO_EMAIL}" --noinput
  printf "\nInitialise Django db"
  GOOGLE_CLIENT_SECRET="${GOOGLE_CLIENT_SECRET}" python manage.py custom_setup_command "${GOOGLE_CLIENT_ID}" "${SERVER_HOSTNAME:-${SERVER_IP_ADDRESS}}"
  unset DJANGO_PASSWORD GOOGLE_CLIENT_SECRET
  printf "\nSet up static contents..."
  python manage.py collectstatic --ignore=README.md --clear --noinput
  python manage.py seed_workbench_presets
  popd

  printf "\nUpdating nginx config...\n"
  python -c '
import os, re
from pathlib import Path
conf = Path("website/nginx.conf")
hostname = os.environ.get("SERVER_HOSTNAME", "").strip()
lines = conf.read_text(encoding="utf-8").splitlines(keepends=True)
if hostname:
    if not re.fullmatch(r"[A-Za-z0-9.-]+", hostname):
        raise ValueError(f"Invalid SERVER_HOSTNAME: {hostname!r}")
    updated = [line.replace("SERVER_NAME", hostname) for line in lines]
else:
    updated = [line for line in lines if "SERVER_NAME" not in line]
conf.write_text("".join(updated), encoding="utf-8")
' || exit 1

EOF

# Tweak Grafana settings
#
cat <<EOL >/etc/grafana/grafana.ini
[server]
serve_from_sub_path = true
root_url = %(protocol)s://%(domain)s:%(http_port)s/grafana/
[auth.proxy]
enabled = true
whitelist = 127.0.0.1
header_property = username
EOL

printf "Creating supervisord service..."
echo "[program:gcluster-uvicorn-background]
process_name=%(program_name)s_%(process_num)02d
directory=/opt/gcluster/cluster-toolkit/community/front-end/ofe/website
command=/opt/gcluster/django-env/bin/uvicorn website.asgi:application --reload --host 127.0.0.1 --port 8001
autostart=true
autorestart=true
user=gcluster
umask=077
redirect_stderr=true
environment=HOME=/opt/gcluster
stdout_logfile=/opt/gcluster/run/supvisor.log" >/etc/supervisord.d/gcluster.ini

printf "Creating systemd service..."
echo "[Unit]
Description=GCluster: The GCP HPC Cluster deployment tool
Requires=supervisord.service grafana-server.service
After=supervisord.service grafana-server.service


[Service]
Type=forking
ExecStart=/usr/sbin/nginx -p /opt/gcluster/run/ -c /opt/gcluster/cluster-toolkit/community/front-end/ofe/website/nginx.conf
ExecStop=/usr/sbin/nginx -p /opt/gcluster/run/ -c /opt/gcluster/cluster-toolkit/community/front-end/ofe/website/nginx.conf -s stop
PIDFile=/opt/gcluster/run/nginx.pid
Restart=no


[Install]
WantedBy=default.target" >/etc/systemd/system/gcluster.service

printf "Reloading systemd and starting service..."
systemctl daemon-reload
systemctl enable gcluster.service
systemctl start gcluster.service
systemctl status gcluster.service

# Now that Grafana and Django are running, initialize integration
#
DJANGO_EMAIL="${DJANGO_EMAIL}" \
	su -w DJANGO_EMAIL - gcluster -c /bin/bash <<'EOF'
  source /opt/gcluster/django-env/bin/activate
  cd /opt/gcluster/cluster-toolkit/community/front-end/ofe/website
  python manage.py setup_grafana "${DJANGO_EMAIL}"
EOF

# If we have a hostname, configure for TLS
#
if [ -n "${SERVER_HOSTNAME}" ]; then
	printf "Installing LetsEncrypt Certificate\n"
	if /usr/bin/certbot --nginx --non-interactive --agree-tos --no-eff-email --nginx-server-root=/opt/gcluster/cluster-toolkit/community/front-end/ofe/website -m "${DJANGO_EMAIL}" -d "${SERVER_HOSTNAME}"; then
		if ! grep -q 'OFE_HTTPS_ENABLED=1' /etc/supervisord.d/gcluster.ini; then
			sed -i 's|^environment=HOME=/opt/gcluster$|environment=HOME=/opt/gcluster,OFE_HTTPS_ENABLED=1|' /etc/supervisord.d/gcluster.ini
		fi
		supervisorctl reread
		supervisorctl update
	else
		echo "WARNING: certbot failed for ${SERVER_HOSTNAME}; keeping HTTP mode enabled." >&2
	fi
fi

printf "Installing Cron entry to keep Cert up to date\n"
tmpcron="${WORKDIR}/root.cron"
crontab -u root -l >"${tmpcron}" 2>/dev/null || true
if ! grep -Fq "/usr/bin/certbot renew" "${tmpcron}"; then
	echo "0 12 * * * /usr/bin/certbot renew --quiet" >>"${tmpcron}"
	crontab -u root "${tmpcron}"
fi
rm -f "${tmpcron}"

touch /opt/gcluster/.setup_complete
rm -f /var/lib/gcluster-setup.started
if ! gcloud storage rm "gs://${config_bucket}/webserver/config"; then
	echo "WARNING: Failed to remove gs://${config_bucket}/webserver/config" >&2
fi
if [ "${deploy_mode}" == "tarball" ]; then
	if ! gcloud storage rm "gs://${config_bucket}/webserver/deployment.tar.gz"; then
		echo "WARNING: Failed to remove gs://${config_bucket}/webserver/deployment.tar.gz" >&2
	fi
fi

#set +v

# eof
