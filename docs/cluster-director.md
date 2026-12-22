# Export deployments to Cluster Director

Cluster Toolkit exports deployed Compute Engine and Slurm clusters to
[Cluster Director](https://docs.cloud.google.com/cluster-director/docs) so you
can view and monitor them in the Google Cloud console. Cluster Toolkit exports
your existing resources; Cluster Director shows the result as a read-only,
self-managed imported cluster. Exporting doesn't create, modify, or replace any
of your infrastructure: Cluster Toolkit and Terraform remain the source of truth
for provisioning, scaling, updating, and destroying your resources.

> [!NOTE]
> Exporting to Cluster Director is in preview (using the `v1beta` API) and is
> **on by default** for Compute Engine and Slurm deployments. When enabled by
> default (without explicitly setting `export_to_cluster_director: true` or
> `--export-to-cluster-director=true`), export failures log a warning without
> failing `gcluster deploy`. Set `export_to_cluster_director: false` or pass
> `--export-to-cluster-director=false` to opt out.

## What gets exported

After `gcluster deploy` finishes applying Terraform, `gcluster` reads the
Terraform state of the deployment and exports:

- Compute Engine instances in the project that carry the deployment's existing
  `ghpc_deployment` label, plus Managed Instance Groups (MIGs);
- VPC networks and subnetworks in `vars.region` (subnetworks in other regions
  are skipped with a warning; Shared VPC host-project networks keep their host
  project, though cross-project networks have not been validated in all
  environments — if Cluster Director rejects a cross-project network, `gcluster`
  logs a warning, exports without cross-project networks, and saves
  `skip_cross_project_networks: true` in `cluster-director-export.json` so
  subsequent deploys and shrinks omit them without retrying);
- Cloud Storage buckets, Filestore instances, and Managed Lustre instances
  created by this deployment's Terraform. Pre-existing storage referenced
  through data sources (such as `pre-existing-network-storage`) isn't
  registered, and buckets created by built-in modules outside `file-system/`
  and `files/` (such as staging and startup-script buckets) are skipped.

For Slurm deployments, the controller, login, and compute VMs are exported as
Compute Engine instances. Slurm configuration such as partitions and node sets
isn't sent to Cluster Director.

The export doesn't add or change labels on your VMs or instance templates, so
turning it on or off doesn't recreate VMs.

## Prerequisites

1. Enable the Cluster Director API in your project and grant your account a role
   that can create, update, and delete Cluster Director clusters (such as
   `roles/hypercomputecluster.editor`; see
   [Before you begin](https://docs.cloud.google.com/cluster-director/docs/create/quickstart#before-you-begin)):

   ```bash
   gcloud services enable hypercomputecluster.googleapis.com --project=<PROJECT_ID>
   ```

1. `gcluster` calls the Cluster Director API with your Application Default
   Credentials and bills the calls to `project_id`, so your account also needs
   permission to use services in that project (`serviceusage.services.use`,
   included in `roles/serviceusage.serviceUsageConsumer`, Editor, and Owner):

   ```bash
   gcloud auth application-default login
   ```

1. Set `project_id`, `region`, and `deployment_name` as literal string values in
   your blueprint or `-d` deployment file (not expressions, and don't omit
   `region` when only `zone` is set).

## Configure export

Export is **on by default**. You can control it explicitly at the top level of
your blueprint or `-d` deployment file:

```yaml
# Set to false to opt out, or true to make export failures fail gcluster deploy
export_to_cluster_director: false
```

Or override it on `gcluster deploy`:

```bash
# Opt out (skip export, or delete an existing Cluster Director record)
./gcluster deploy my-blueprint.yaml --export-to-cluster-director=false

# Make export failures fail gcluster deploy (non-exportable deployments such as GKE are still skipped)
./gcluster deploy my-blueprint.yaml --export-to-cluster-director=true
```

When the setting is configured in more than one place, `gcluster` uses the first
of:

1. the `--export-to-cluster-director` flag on `gcluster deploy` (explicit);
1. `export_to_cluster_director` in the deployment file (`-d`) (explicit);
1. `export_to_cluster_director` in the blueprint (explicit);
1. an explicit setting saved in the existing deployment directory (carried
   across `-w` overwrites when files and flags leave it unset);
1. the default, `true` (implicit).

### Failure behavior: default vs. explicit

- **Implicit default (unset):** Applies automatically to deployments that
  include Compute Engine instances, Managed Instance Groups, or cluster compute
  modules (such as Slurm, HTCondor, or `vm-instance`); non-compute deployments
  are skipped quietly. Default exports use a shorter retry and wait budget so
  unreachable endpoints or slow operations don't stall `gcluster deploy`. If
  exporting fails (for example because the Cluster Director API isn't enabled
  or IAM permissions are missing), `gcluster` logs a warning with remediation
  steps and `gcluster deploy` still succeeds.
- **Explicit opt-in (`true`):** Exports any non-GKE deployment (including
  infrastructure-only deployments) and makes export failures fail
  `gcluster deploy` (without rolling back infrastructure). Deployments that
  can't be exported (such as GKE blueprints or blueprints missing literal
  `project_id`, `region`, or `deployment_name`) are still skipped.
- **Explicit opt-out (`false`):** Skips exporting. If a previous export exists,
  `gcluster` deletes the Cluster Director record and exits with an error if the
  deletion fails.

An explicit `--export-to-cluster-director` CLI flag is persisted to
`<DEPLOYMENT_DIR>/.ghpc/artifacts/expanded_blueprint.yaml` immediately when
deploying from `<BLUEPRINT_FILE>`, or after all deployment groups apply when
deploying from `<DEPLOYMENT_DIR>`, so subsequent `gcluster deploy` and
`gcluster destroy` runs keep using it until you change it. If you opt out with
the flag while your blueprint still sets `export_to_cluster_director: true`,
update the blueprint too before running `gcluster deploy <blueprint.yaml> -w`.

The `--export-to-cluster-director` flag can't be combined with `--only` or
`--skip`: the exported cluster always reflects every deployed group. For staged
`--only` deployments, rely on the default or set `export_to_cluster_director` in
your blueprint or `-d` deployment file, then run `--only` as usual.

## Deploy and export

```bash
./gcluster deploy my-blueprint.yaml
```

After Terraform finishes, `gcluster` exports the cluster, waits for the
Cluster Director operation to complete (typically 1–3 minutes), checks the
discovered nodes, and prints a link to the cluster in the Google Cloud console:

```text
Exporting deployment "slurm-demo" to Cluster Director as cluster "slurmdemo"...
Waiting for Cluster Director operation projects/my-project/locations/us-central1/operations/operation-... (this typically takes 1-3 minutes)...
Exported cluster "slurmdemo" to Cluster Director.
Cluster Director: discovered 4 compute node(s) in cluster "slurmdemo".
View cluster in Cluster Director: https://console.cloud.google.com/cluster-director/clusters/details/us-central1/slurmdemo/overview?project=my-project
```

Export succeeded when the output includes `View cluster in Cluster Director: https://...`
and `<DEPLOYMENT_DIR>/.ghpc/artifacts/cluster-director-export.json` exists. If
`gcluster deploy` succeeds without printing that line, search the log for
`Cluster Director` to see why export was skipped or warned.

To export a deployment that is already deployed (or retry after fixing API/IAM
setup), run:

```bash
./gcluster deploy <DEPLOYMENT_DIR>
```

Pass `--export-to-cluster-director=true` instead if the deployment previously
opted out, or if you want export failures to fail the command (that flag is
saved to `expanded_blueprint.yaml` for future runs).

> [!NOTE]
> Running `gcluster deploy <DEPLOYMENT_DIR>` (with or without
> `--export-to-cluster-director=true|false`) runs Terraform across every
> deployment group before updating Cluster Director. Review each Terraform plan
> before approving — it should show no changes unless the infrastructure has
> drifted.

## Find your cluster

Cluster Director cluster IDs are at most 10 lowercase letters and digits, so
`gcluster` derives the ID from your `deployment_name`. Long names are shortened
(for example, `ctk-cluster-director-demo` becomes `ctkclua77e`), and a `cd`
suffix is added when needed to avoid colliding with a MIG name prefix. Because
ownership verification compares only the `ghpc_deployment` label string and
Compute Engine instances are selected project-wide by `ghpc_deployment`, use a
`deployment_name` that is unique in the project.

To find the cluster for a deployment:

- In the console, open **Cluster Director > Clusters** and filter by the label
  `ghpc_deployment` with your `deployment_name` as the value. To list every
  cluster exported by Cluster Toolkit, filter by
  `imported_from_cluster_toolkit = true`.
- The cluster's **Description** shows `Cluster Toolkit deployment: <deployment_name>`.
- `<DEPLOYMENT_DIR>/.ghpc/artifacts/cluster-director-export.json` records the
  exported cluster ID.

Every exported cluster has these labels:

| Label | Value |
|---|---|
| `imported_from_cluster_toolkit` | `true` |
| `ghpc_deployment` | your `deployment_name` |
| `ghpc_blueprint` | your `blueprint_name` |

Other global labels of the blueprint, such as your own `vars.labels`, are copied
to the cluster too (without overriding the ownership labels above).

## Update an exported cluster

When you change the blueprint and run `gcluster deploy` again, `gcluster`
updates the exported cluster in place if its resources or labels changed, and
does nothing if they didn't. If a `-w` redeploy changes the cluster ID, project,
or region, `gcluster` creates the new Cluster Director record first and then
deletes the superseded record.

If a previously exported deployment becomes non-exportable on a later deploy
(for example, after replacing `region` with a non-literal expression or removing
all deployed resources), `gcluster` logs
`Deployment is no longer exportable to Cluster Director; deleting previous export ...`
and deletes the previous Cluster Director record.

For blueprints with several deployment groups:

- `gcluster deploy <DEPLOYMENT_DIR> --only <GROUP>` exports every group deployed
  so far (initializing uninitialized groups with remote Terraform backends such
  as Cloud Storage to inspect surviving state). Each `--only` run waits 1–3
  minutes for Cluster Director when resources change; if you prefer to export
  only once all groups are deployed, set `export_to_cluster_director: false` in
  your blueprint or `-d` deployment file during intermediate steps (note that
  this deletes any previously exported Cluster Director record until you
  re-enable export), and then set `export_to_cluster_director: true` and run
  `gcluster deploy <BLUEPRINT_FILE> -w --only <GROUP>` on the final step (or run
  `gcluster deploy <DEPLOYMENT_DIR> --export-to-cluster-director=true` once all
  groups are up).
- `gcluster destroy <DEPLOYMENT_DIR> --only <GROUP>` removes that group's
  resources from the exported cluster. When no groups are left, the exported
  cluster is deleted.

## Stop exporting

To delete the exported cluster from Cluster Director while keeping all your
infrastructure running (this runs Terraform across every group first — review
each plan before approving):

```bash
./gcluster deploy <DEPLOYMENT_DIR> --export-to-cluster-director=false
```

You can export it again later with `--export-to-cluster-director=true`.

## Destroy

`gcluster destroy <DEPLOYMENT_DIR>` destroys the Terraform deployment groups
first. When that succeeds, it deletes the exported cluster from Cluster
Director.

To delete an exported cluster by hand (for example, after removing the
deployment directory), run (requires Google Cloud SDK 594.0.0+):

```bash
gcloud beta cluster-director clusters delete <CLUSTER_ID> --project=<PROJECT_ID> --location=<REGION>
```

## Limitations

- Exporting to Cluster Director is in preview and uses the `v1beta` API, so
  details of the export can change.
- Export currently applies to Compute Engine and Slurm deployments (blueprints
  containing GKE modules are always skipped; under the default setting,
  non-compute deployments without VM instances, MIGs, or cluster compute
  modules are also skipped unless `export_to_cluster_director: true` is set).
- Only subnetworks in `vars.region` are exported; subnetworks in other regions
  are skipped with a warning.
- Only storage resources created by this deployment's Terraform are exported;
  pre-existing storage data sources aren't registered.
- Shared VPC host-project networks have not been validated in all environments.
  If Cluster Director rejects a cross-project network, `gcluster` persists
  `skip_cross_project_networks: true` in `cluster-director-export.json` and
  continues omitting cross-project networks on later deploys and shrinks until
  you remove that field or the marker file.
- Cluster Toolkit owns the exported cluster's labels and description: changes
  made to them in the Cloud console are replaced on the next `gcluster deploy`.
- Instances are selected by the `ghpc_deployment` label across the whole
  project, so use a `deployment_name` that is unique in the project.

## Local artifacts

An exported deployment writes two files to `<DEPLOYMENT_DIR>/.ghpc/artifacts/`
(both preserved across `-w` overwrites):

- `cluster-director-export.json`: records `cluster_name`, `deployment_name`,
  `project_id`, `region`, `skip_cross_project_networks`, and `superseded` so
  `gcluster` can update, shrink, or delete the cluster later.
- `cluster-director-request.json`: the last JSON request sent to Cluster
  Director, for troubleshooting. Redact project and resource names before
  attaching this file to a public issue.

## Troubleshooting

Export failures never roll back deployed infrastructure. Under the default
setting (`export_to_cluster_director` unset), `gcluster deploy` logs a warning
and succeeds; under explicit `export_to_cluster_director: true` or
`--export-to-cluster-director=true`, `gcluster deploy` exits with an error. Fix
the cause and retry with:

```bash
./gcluster deploy <DEPLOYMENT_DIR>
```

(Add `--export-to-cluster-director=true` if you previously opted out or want
future export failures to fail `gcluster deploy`.)

| Message | Cause | Fix |
|---|---|---|
| `The Cluster Director API is not enabled in project ...` | The API is disabled. | Run the `gcloud services enable` command that `gcluster` prints, or opt out with `--export-to-cluster-director=false`. |
| `Your account lacks serviceusage.services.use on quota project ...` | Your account can't bill API calls to `project_id`. | Grant `roles/serviceusage.serviceUsageConsumer` on `project_id`. |
| `Permission denied in project ...` | Your account lacks Cluster Director permissions on `project_id`. | Check your IAM roles (`gcloud projects get-iam-policy <PROJECT_ID>`) and grant `roles/hypercomputecluster.editor`. |
| `could not find Application Default Credentials` or `Your Application Default Credentials are missing or expired` | No valid ADC token. | Run `gcloud auth application-default login`. |
| `could not read remote Terraform state for group ...` | A group configures a remote Terraform backend (such as a Cloud Storage bucket) that could not be initialized or read. | Check that the state bucket exists and your credentials can access it, or run `terraform -chdir=<DEPLOYMENT_DIR>/<GROUP> init` to inspect the error. |
| `cluster "<ID>" in Cluster Director belongs to deployment "<OTHER>", not "<YOURS>"` | Another deployment in the same project and region already uses this cluster ID. | For a new deployment, use a different `deployment_name`. For an existing deployment, opt out with `--export-to-cluster-director=false`, or delete the conflicting cluster only after confirming it belongs to you. |
| `cluster "<ID>" in Cluster Director was not created by deployment "<YOURS>" (missing "ghpc_deployment" ownership label)` | A Cluster Director cluster with the same ID exists without the `ghpc_deployment` ownership label. | Opt out with `--export-to-cluster-director=false`, or delete the pre-existing cluster (`gcloud beta cluster-director clusters delete ...`) only after confirming it is yours. |
| `cannot combine --export-to-cluster-director with --only or --skip` | The CLI flag was passed together with `--only` or `--skip`. | Rely on the default or set `export_to_cluster_director` in your blueprint or `-d` file, then run `--only` or `--skip` without the flag. |
| `Cluster Director: not exporting, the blueprint must set project_id, region and deployment_name as literal values` | One of those variables is omitted or uses an expression. | Set literal string values for `project_id`, `region`, and `deployment_name` in the blueprint or `-d` deployment file. |
| `Cluster Director: not exporting, no deployed Terraform resources found` | The deployment has no deployed Terraform resources. | Expected for empty deployments. Note that if a previously exported deployment becomes non-exportable, `gcluster` deletes the previous Cluster Director record. |
| Transient `429`, `502`, `503`, or `504` errors | Temporary API throttling or backend unavailability. | `gcluster` retries automatically with bounded backoff; if retries are exhausted, re-run `gcluster deploy <DEPLOYMENT_DIR>` (or add `--export-to-cluster-director=true` to make export failures fail the command). |

Note: `cluster "<ID>" currently reports 0 compute nodes via ListNodes` is an
informational message on a successful export. Newly created VMs can take a few
minutes to appear, or the VMs may be outside `vars.region` or scaled to zero in
dynamic Slurm partitions.

If `gcluster destroy` can't delete or update the exported cluster after
removing the infrastructure, it logs
`Infrastructure was destroyed, but Cluster Director cleanup did not complete: ...`
(preserving the local marker and printing the manual `gcloud beta` delete
command except for ownership mismatches or malformed markers) rather than
failing the destroy.
