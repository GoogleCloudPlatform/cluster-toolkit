## Description

This module creates a Toolkit runner that will install HTCondor on RedHat 8 or
9 and its derivative operating systems (including Rocky Linux 9 on Advanced
Compute Images and Rocky Linux 8). Please report any
[issues] on these distributions or open a [discussion] to request support on
Debian or Ubuntu distributions.

[issues]: https://github.com/GoogleCloudPlatform/hpc-toolkit/issues
[discussion]: https://github.com/GoogleCloudPlatform/hpc-toolkit/discussions

It also exports a list of Google Cloud APIs which must be enabled prior to
provisioning an HTCondor Pool.

It is expected to be used with the [htcondor-setup] and
[htcondor-execute-point] modules.

[htcondor-setup]: ../../scheduler/htcondor-setup/README.md
[htcondor-execute-point]: ../../compute/htcondor-execute-point/README.md

### Example

The following code snippet uses this module to create startup scripts that
install the HTCondor software into a custom VM image.

```yaml
deployment_groups:
- group: primary
  modules:
  - id: network1
    source: modules/network/vpc
    outputs:
    - network_name

  - id: htcondor_install
    source: community/modules/scripts/htcondor-install

  - id: htcondor_install_script
    source: modules/scripts/startup-script
    use:
    - htcondor_install

- group: packer
  modules:
  - id: custom-image
    source: modules/packer/custom-image
    kind: packer
    use:
    - network1
    - htcondor_install_script
    settings:
      disk_size: 100
      source_image_family: aci-cpu-rocky-linux-9-amd64
      source_image_project_id: [advanced-compute-images]
      image_family: "htcondor-10x"
```

A full example can be found in the [examples README][htc-example].

[htc-example]: ../../../../examples/README.md#htc-htcondoryaml--

## Upgrading Existing Pools to HTCondor 26.0

Because HTCondor is typically baked into a custom Packer VM image (for example,
`htcondor-10x` in `community/examples/htc-htcondor.yaml`), upgrading an existing
pool to HTCondor `26.0` (`>= 26.0.3`) requires both rebuilding the image and
updating running pool VMs:

1. **Update config and rebuild the custom VM image:** Update any pinned `25.*`
   `condor_version` in your blueprint or deployment file, then regenerate the
   deployment with `./gcluster create <blueprint.yaml> [-d <deployment.yaml>] -w`
   (when upgrading from an older `gcluster` release, pass `--force` instead of
   `-w` because `-w` rejects `ghpc_version` changes; note that overwriting a
   deployment containing a `packer` group discards `packer-manifest.json`, so
   remove superseded custom Packer images manually). Next, run
   `./gcluster deploy <deployment> --only primary,packer` so `group: primary`
   uploads the updated `26.0` install scripts to GCS before Packer builds the
   new image, followed by `./gcluster deploy <deployment> --only pool` so MIG
   instance templates pick up the new image.
2. **Replace or upgrade running pool VMs:** `htcondor-central-manager` defaults
   to `update_policy = "PROACTIVE"` and will replace automatically on
   `gcluster deploy`, whereas `htcondor-access-point` and
   `htcondor-execute-point` default to `update_policy = "OPPORTUNISTIC"`.
   Re-running `gcluster deploy` alone will **not** replace an already-running
   Access Point or idle Execute Point VMs:
   - **Replace regional MIG instances** (or temporarily set
     `update_policy = "PROACTIVE"`):

     ```shell
     gcloud compute instance-groups managed update-instances <MIG_NAME> \
       --all-instances --region <REGION> --project <PROJECT_ID> \
       --minimal-action replace
     ```

   - **In-place Linux upgrade (alternative to VM replacement):** Import the
     26.0 signing key
     (`sudo rpm --import https://htcss-downloads.chtc.wisc.edu/repo/keys/HTCondor-26.0-Key`),
     set
     `baseurl=https://htcss-downloads.chtc.wisc.edu/repo/26.0/el$releasever/$basearch/release`
     and
     `gpgkey=https://htcss-downloads.chtc.wisc.edu/repo/keys/HTCondor-26.0-Key`
     in `/etc/yum.repos.d/htcondor.repo`, run
     `sudo dnf upgrade -y condor && sudo systemctl restart condor`,
     and verify the installed RPM meets the `>= 26.0.3` floor with
     `rpm -q --qf '%{VERSION}\n' condor` (or `condor_version`). On the Access
     Point, also upgrade the autoscaler Python bindings:
     `sudo /usr/local/htcondor/bin/pip install --upgrade 'htcondor>=26.0.3,<26.1'`.
   - **Windows Execute Points:** After `gcluster deploy` updates the instance
     template with the `26.0` MSI startup script, replace or scale down
     existing VMs so newly launched instances install HTCondor `26.0`
     (`>= 26.0.3`).
3. **Review HTCondor 26.0 behavioral changes** when migrating from `25.0`:
   multiple `QUEUE` statements per submit file are disabled by default,
   `condor_run` no longer implies `getenv = true` (use `-getenv`), and
   `scheduler`/`local` universe jobs no longer inherit vanilla resource
   defaults.

## Important note

All POSIX users and HTCondor jobs can act as the service account attached to
VMs within the pool. This enables the use of IAM restrictions via service
accounts but also allows users to access services to which system daemons need
access (e.g. to create Cloud Logging entries). If this is undesirable, one can
restrict access to the instance metadata server to the `root` and `condor`
users. This will allow system services to use the service account, but not
other POSIX users or HTCondor jobs. The firewall example below is appropriate
for CentOS 7.

```shell
firewall-cmd --direct --permanent --add-rule ipv4 filter OUTPUT_direct 1 \
    -m owner --uid-owner root -p tcp -d metadata.google.internal --dport 80 -j ACCEPT
firewall-cmd --direct --permanent --add-rule ipv4 filter OUTPUT_direct 2 \
    -m owner --uid-owner condor -p tcp -d metadata.google.internal --dport 80 -j ACCEPT
firewall-cmd --direct --permanent --add-rule ipv4 filter OUTPUT_direct 3 \
    -p tcp -d metadata.google.internal --dport 80 -j DROP
firewall-cmd --direct --permanent --add-rule ipv4 filter OUTPUT_direct 4 \
    -p tcp -d metadata.google.internal --dport 8080 -j DROP
firewall-cmd --permanent --zone=public --add-port=9618/tcp
firewall-cmd --reload
```

## Support

HTCondor is maintained by the [Center for High Throughput Computing][chtc] at
the University of Wisconsin-Madison. Support for HTCondor is available via:

- [Discussion lists](https://htcondor.org/mail-lists/)
- [HTCondor on GitHub](https://github.com/htcondor/htcondor/)
- [HTCondor manual](https://htcondor.readthedocs.io/en/latest/)

[chtc]: https://chtc.cs.wisc.edu/

## License

<!-- BEGINNING OF PRE-COMMIT-TERRAFORM DOCS HOOK -->
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

     http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

## Requirements

| Name | Version |
| ---- | ------- |
| <a name="requirement_terraform"></a> [terraform](#requirement\_terraform) | >= 1.12.2 |

## Providers

No providers.

## Modules

No modules.

## Resources

No resources.

## Inputs

| Name | Description | Type | Default | Required |
| ---- | ----------- | ---- | ------- | :------: |
| <a name="input_condor_version"></a> [condor\_version](#input\_condor\_version) | Yum/DNF-compatible version string; leave unset to use latest 26.0 LTS release (examples: "26.0.3","26.*") | `string` | `"26.*"` | no |
| <a name="input_enable_docker"></a> [enable\_docker](#input\_enable\_docker) | Install and enable docker daemon alongside HTCondor | `bool` | `true` | no |
| <a name="input_http_proxy"></a> [http\_proxy](#input\_http\_proxy) | Set system default web (http and https) proxy for Windows HTCondor installation | `string` | `""` | no |
| <a name="input_python_windows_installer_url"></a> [python\_windows\_installer\_url](#input\_python\_windows\_installer\_url) | URL of Python installer for Windows | `string` | `"https://www.python.org/ftp/python/3.11.9/python-3.11.9-amd64.exe"` | no |

## Outputs

| Name | Description |
| ---- | ----------- |
| <a name="output_gcp_service_list"></a> [gcp\_service\_list](#output\_gcp\_service\_list) | Google Cloud APIs required by HTCondor |
| <a name="output_runners"></a> [runners](#output\_runners) | Runner to install HTCondor using startup-scripts |
| <a name="output_windows_startup_ps1"></a> [windows\_startup\_ps1](#output\_windows\_startup\_ps1) | Windows PowerShell script to install HTCondor |
<!-- END OF PRE-COMMIT-TERRAFORM DOCS HOOK -->
