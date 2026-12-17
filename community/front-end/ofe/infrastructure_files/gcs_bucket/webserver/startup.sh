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

# based on a CentOS 8 system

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
if [[ -d /opt/gcluster/cluster-toolkit ]]; then
	printf "It appears gcluster has already been deployed. Exiting...\n"
	exit 0
fi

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
curl --silent --show-error --location https://github.com/mikefarah/yq/releases/download/v4.13.4/yq_linux_amd64 --output /usr/local/bin/yq
chmod +x /usr/local/bin/yq
curl --silent --show-error --location https://github.com/koalaman/shellcheck/releases/download/stable/shellcheck-stable.linux.x86_64.tar.xz --output /tmp/shellcheck.tar.xz
tar xfa /tmp/shellcheck.tar.xz --strip=1 --directory /usr/local/bin

# Install Grafana
curl -sSL -o gpg.key https://rpm.grafana.com/gpg.key
rpm --import gpg.key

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
CONFIG_TMPDIR=$(mktemp -d) || exit 1
trap 'rm -rf -- "${CONFIG_TMPDIR}"' EXIT
CONFIG_FILE="${CONFIG_TMPDIR}/config"
(umask 077 && gcloud storage cp "gs://${config_bucket}/webserver/config" "${CONFIG_FILE}") || exit 1
gcloud storage rm "gs://${config_bucket}/webserver/config"

# Load configurations
#
DJANGO_USERNAME=$(/usr/local/bin/yq e '.django_username' "${CONFIG_FILE}")
DJANGO_PASSWORD=$(/usr/local/bin/yq e '.django_password' "${CONFIG_FILE}")
DJANGO_EMAIL=$(/usr/local/bin/yq e '.django_email' "${CONFIG_FILE}")
GOOGLE_CLIENT_ID=$(/usr/local/bin/yq e '.google_client_id' "${CONFIG_FILE}")
GOOGLE_CLIENT_SECRET=$(/usr/local/bin/yq e '.google_client_secret' "${CONFIG_FILE}")
repo_fork=$(/usr/local/bin/yq e '.git_fork' "${CONFIG_FILE}")
repo_branch=$(/usr/local/bin/yq e '.git_branch' "${CONFIG_FILE}")
rm -rf -- "${CONFIG_TMPDIR}"
# 'yq' does not handle multi-line string properly, need to restore the correct key format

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
	userdel -r gcluster 2>/dev/null
fi
useradd -r -m -d /opt/gcluster gcluster

if [ "${deploy_mode}" == "git" ]; then
	fetch_hpc_toolkit="git clone -b \"${repo_branch}\" https://github.com/${repo_fork}/cluster-toolkit.git"

elif [ "${deploy_mode}" == "tarball" ]; then
	printf "\n####################\n#### Download web application files\n####################\n"
	gcloud storage cp "gs://${config_bucket}/webserver/deployment.tar.gz" /tmp/deployment.tar.gz

	fetch_hpc_toolkit="tar xfz /tmp/deployment.tar.gz"
fi

# Clean up anything we may have missed
#
chown gcluster:gcluster -R /opt/gcluster

# Run the following as 'gcluster' user
#
sudo su - gcluster -c /bin/bash <<EOF
  cd /opt/gcluster
  ${fetch_hpc_toolkit}
EOF

# Install go version specified in go.mod file
#
# Note: go.mod doesn't reference minor version so we need to capture the latest
GO_MAJOR_VERSION=$(awk '/^go/ {print $2}' "/opt/gcluster/cluster-toolkit/go.mod")
GO_API_RESPONSE=$(curl --silent "https://go.dev/dl/?mode=json&include=all")
GO_VERSION=$(echo "$GO_API_RESPONSE" | jq -r --arg major "go$GO_MAJOR_VERSION" '.[] | select(.version | startswith($major)).version' | sort -V | tail -n 1)
GO_DOWNLOAD_URL="https://golang.org/dl/${GO_VERSION}.linux-amd64.tar.gz"
curl --silent --show-error --location "${GO_DOWNLOAD_URL}" --output "/tmp/${GO_VERSION}.linux-amd64.tar.gz"
rm -rf /usr/local/go && tar -C /usr/local -xzf "/tmp/${GO_VERSION}.linux-amd64.tar.gz"

# Add path entry for Go binaries to bashrc for all users (only works on future logins)
# shellcheck disable=SC2016
echo 'export PATH=$PATH:/usr/local/go/bin:~/go/bin' >>/etc/bashrc

sudo su - gcluster -c /bin/bash <<EOF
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
  go install github.com/google/addlicense@latest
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
  echo "config:" > configuration.yaml
  echo "  server:" >> configuration.yaml
  echo "    host_type: \"GCP\"" >> configuration.yaml
  echo "    gcp_project: \"$GCP_PROJECT\"" >> configuration.yaml
  echo "    gcs_bucket: \"${config_bucket}\"" >> configuration.yaml
  echo "    terraform_state_bucket: \"${state_bucket}\"" >> configuration.yaml
  echo "    c2_topic: \"${c2_topic}\"" >> configuration.yaml
  echo "    deployment_name: \"${deployment_name}\"" >> configuration.yaml

  printf "\nInitalising Django environments...\n"
  mkdir /opt/gcluster/run
  pushd website
  python manage.py makemigrations ghpcfe
  python manage.py migrate
  printf "\nCreating django super user..."
  DJANGO_SUPERUSER_PASSWORD=$DJANGO_PASSWORD python manage.py createsuperuser --username $DJANGO_USERNAME --email $DJANGO_EMAIL --noinput
  printf "\nInitialise Django db"
  python manage.py custom_setup_command $GOOGLE_CLIENT_ID $GOOGLE_CLIENT_SECRET ${SERVER_HOSTNAME:-${SERVER_IP_ADDRESS}}
  printf "\nSet up static contents..."
  python manage.py collectstatic
  python manage.py seed_workbench_presets
  popd

  printf "\nUpdating nginx config...\n"
  if [ -n "${SERVER_HOSTNAME}" ] ; then
    sed "s/SERVER_NAME/$SERVER_HOSTNAME/g" -i website/nginx.conf
  else
    # No server name set, remove the entry
    sed "/SERVER_NAME/d" -i website/nginx.conf
  fi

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
header_property = email
EOL

printf "Creating supervisord service..."
echo "[program:gcluster-uvicorn-background]
process_name=%(program_name)s_%(process_num)02d
directory=/opt/gcluster/cluster-toolkit/community/front-end/ofe/website
command=/opt/gcluster/django-env/bin/uvicorn website.asgi:application --reload --host 127.0.0.1 --port 8001
autostart=true
autorestart=true
user=gcluster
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
sudo su - gcluster -c /bin/bash <<EOF
  source /opt/gcluster/django-env/bin/activate
  cd /opt/gcluster/cluster-toolkit/community/front-end/ofe/website
  python manage.py setup_grafana "${DJANGO_EMAIL}"
EOF

# If we have a hostname, configure for TLS
#
if [ -n "${SERVER_HOSTNAME}" ]; then
	printf "Installing LetsEncrypt Certificate"
	/usr/bin/certbot --nginx --nginx-server-root=/opt/gcluster/cluster-toolkit/community/front-end/ofe/website -m "${DJANGO_EMAIL}" --agree-tos -d "${SERVER_HOSTNAME}"

	printf "Installing Cron entry to keep Cert up to date"
	tmpcron=$(mktemp)
	crontab -l root >"${tmpcron}" 2>/dev/null
	echo "0 12 * * * /usr/bin/certbot renew --quiet" >>"${tmpcron}"

	# .. if something more forceful/complete is needed:
	#	echo "0 12 * * * /usr/bin/certbot certonly --force-renew --quiet" --nginx --nginx-server-root=/opt/gcluster/cluster-toolkit/community/front-end/ofe/website --cert-name "${SERVER_HOSTNAME}" -m "${DJANGO_EMAIL}" >>"${tmpcron}"

	crontab -u root "${tmpcron}"
	rm "${tmpcron}"
fi

#set +v

# eof
