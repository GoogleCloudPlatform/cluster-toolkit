/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *      http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

locals {
  cluster_id_parts = split("/", var.cluster_id)
  project_id       = var.project_id != null && var.project_id != "" ? var.project_id : local.cluster_id_parts[1]

  templated_manifest = length(var.compute_classes) > 0 ? templatefile("${path.module}/templates/compute-class.yaml.tftpl", {
    compute_classes = var.compute_classes
  }) : ""

  custom_manifest = var.custom_manifest_path != null && var.custom_manifest_path != "" ? (
    endswith(var.custom_manifest_path, ".tftpl") || length(var.custom_template_vars) > 0 ?
    templatefile(var.custom_manifest_path, var.custom_template_vars) :
    file(var.custom_manifest_path)
  ) : ""

  combined_yaml = join("\n---\n", [for manifest in [local.templated_manifest, local.custom_manifest] : manifest if trimspace(manifest) != ""])

  # Strip comment-only lines before checking for empty documents because
  # Terraform 1.12.2 errors when yamldecode() receives a comment-only YAML doc.
  manifest_docs = [
    for doc in split("\n---", replace(replace(local.combined_yaml, "\r\n", "\n"), "/(?m)^---[ \t]*(?:#.*)?$/", "---")) :
    trimspace(doc)
    if length(trimspace(replace(doc, "/(?m)^[ \t]*#.*$/", ""))) > 0
  ]
  decoded_manifests = [for doc in local.manifest_docs : yamldecode(doc)]
  parsed_manifests = [
    for doc in local.decoded_manifests : doc if doc != null
  ]

  # Derive deterministic resource-identity names instead of letting kubectl-apply
  # auto-name from a content hash, which would force Helm uninstall/recreate on
  # ComputeClass spec edits instead of in-place upgrades.
  manifest_entries = [
    for idx, doc in local.parsed_manifests : {
      doc = doc
      slug = trim(replace(lower(
        coalesce(try(tostring(doc.metadata.name), null), "${var.module_id}-${idx}")
      ), "/[^a-z0-9-]+/", "-"), "-")
      identity_hash = substr(sha1(join("|", [
        var.module_id,
        coalesce(try(tostring(doc.apiVersion), null), "_"),
        coalesce(try(tostring(doc.kind), null), "_"),
        coalesce(try(tostring(doc.metadata.namespace), null), "_"),
        coalesce(try(tostring(doc.metadata.name), null), tostring(idx)),
      ])), 0, 8)
    }
  ]
}

resource "terraform_data" "validate_manifests" {
  lifecycle {
    precondition {
      condition     = alltrue([for doc in local.parsed_manifests : try(trimspace(tostring(doc.apiVersion)), "") != ""])
      error_message = "Every manifest document must be a Kubernetes resource object containing a non-empty 'apiVersion' field."
    }
  }
}

module "kubectl_apply" {
  source = "../kubectl-apply"

  module_id              = var.module_id
  cluster_id             = var.cluster_id
  project_id             = local.project_id
  cluster_endpoint       = var.cluster_endpoint
  access_token           = var.access_token
  cluster_ca_certificate = var.cluster_ca_certificate

  apply_manifests = [
    for entry in local.manifest_entries : {
      # Cap slug to 35 chars so "<slug>-<8-char-hash>" stays <= 44 chars,
      # keeping kubectl-apply's "manifest-<name>" within Helm's 53-char limit.
      name          = "${trim(substr(entry.slug != "" ? entry.slug : "cc", 0, 35), "-")}-${entry.identity_hash}"
      content       = yamlencode(entry.doc)
      template_vars = {}
    }
  ]
}
