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

output "sge_root" {
  description = "Installation directory of the scheduler, for the execution hosts."
  value       = var.sge_root

  # Execution hosts are of no use before the qmaster host exists.
  depends_on = [google_compute_instance.qmaster]
}

output "enable_tls" {
  description = "Whether the cluster uses TLS, for the execution hosts."
  value       = var.enable_tls
}

output "instructions" {
  description = "How to see whether the cluster is ready, how to reach the qmaster host and where to look when something is missing."
  value       = <<-EOT
    The qmaster host installs the scheduler on its first boot, which takes a few
    minutes. This prints "ready" when it is done and "failed" if it gave up:

      gcloud compute instances get-guest-attributes ${google_compute_instance.qmaster.name} --zone ${var.zone} --project ${var.project_id} --query-path ocs/status --format 'value(value)'

    Log in through IAP, list the execution hosts and submit a first job:

      gcloud compute ssh ${google_compute_instance.qmaster.name} --zone ${var.zone} --project ${var.project_id} --tunnel-through-iap
      qhost
      qsub -b y hostname

    After a failure see /var/log/ocs-init.log on the qmaster host, fix the cause
    and run the boot script again with "sudo google_metadata_script_runner startup".
    If an execution host does not appear, see "sudo journalctl -u ocs-execd -u munge" there.
  EOT
}
