# Cluster Toolkit (formerly HPC Toolkit) Commands

## gcluster

`gcluster` is the tool used by Cluster Toolkit to create deployments of AI/ML and HPC
clusters, also referred to as the gHPC Engine.

### Usage - gcluster

```bash
gcluster [FLAGS]
gcluster [SUBCOMMAND]
```

### Subcommands - gcluster

* [`explain`](#gcluster-explain): Discover and inspect blueprints, embedded modules, and cluster specs
* [`init`](#gcluster-init): Install or refresh packaged agent skills in a project or user home directory
* [`deploy`](#gcluster-deploy): Deploy an AI/ML or HPC cluster on Google Cloud
* [`create`](#gcluster-create): Create a new deployment
* [`expand`](#gcluster-expand): Expand the blueprint without creating a new deployment
* [`destroy`](#gcluster-destroy): Destroys all resources in a Toolkit deployment directory
* [`export-outputs`](#gcluster-export-outputs): Export outputs from deployment group
* [`import-inputs`](#gcluster-import-inputs): Import input values from previous deployment groups
* [`cluster`](#gcluster-cluster): Discover, list, and inspect target clusters and environments (`list`, `describe`, `info`, `volume`)
* [`job`](#gcluster-job): Manage workloads on GKE and Kubernetes clusters (`submit`, `list`, `logs`, `cancel`, `config`, `inspect`, `gke-template-extract`)
* [`telemetry`](#gcluster-telemetry): Enable or disable telemetry
* [`completion`](#gcluster-completion): Generate completion script
* [`help`](#gcluster-help): Display help information for any command

### Flags - gcluster

* `--download-dependencies`: Automatically download missing dependencies (Terraform and Packer). Pass `--download-dependencies=false` to fail if missing.
* `-h, --help`: displays detailed help for the gcluster command.
* `--no-color`: Disable colorized output.
* `-v, --version`: displays the version of gcluster being used.

### Example - gcluster

```bash
gcluster --version
```

## gcluster explain

`gcluster explain` lists available blueprints and embedded modules, inspects a specific blueprint or module (showing required GCP APIs, customizable variables, deployment stages, and ready-to-copy `use:` YAML blocks), or matches cluster specs (e.g., `slurm a3u lustre` or `gke a3-megagpu lustre`) to the exact or closest blueprint.

### Usage - explain

```bash
gcluster explain [MODULE | BLUEPRINT | SPECS...] [flags]
```

### Flags - explain

* `-d, --deployment-file <string>`: Optional companion deployment YAML file when explaining a blueprint.
* `-f, --format <string>`: Output format: `text`, `yaml`, or `json` (default `"text"`).

In `json` and `yaml` output, a module input can include a `constraints` object with limits the module states in a simple form, in its Terraform `validation` blocks or `metadata.yaml` validators:

* `allowed_values`, plus `case_insensitive: true` when the module ignores case.
* `min` and `max`, plus `min_exclusive` / `max_exclusive` for `>` and `<`.
* `pattern`: an RE2 regular expression. It matches anywhere in the value unless it starts with `^` and ends with `$`, like Terraform's `regex()` and JSON Schema `pattern` (the HTML `pattern` attribute needs a full match instead). If rules give different patterns, only one is listed; the others stay in `validations`.
* `allow_null: true` when the rules explicitly accept null (when omitted, null is either rejected or not covered by the parsed rules), and `sources` (`terraform` and/or `metadata`).

Limits are only listed when they can be read exactly. Other rules, such as ones that depend on several inputs, stay in `validations` as messages.

### Examples - explain

```bash
# List all available blueprints and top-level embedded modules
./gcluster explain

# Find the exact or closest blueprint for given specs
./gcluster explain slurm a3u lustre
./gcluster explain gke a3-megagpu lustre

# Inspect a specific blueprint or module
./gcluster explain examples/machine-learning/a3-ultragpu-8g/a3ultra-slurm-blueprint.yaml
./gcluster explain modules/file-system/managed-lustre --format=json
```

## gcluster init

`gcluster init` installs or refreshes packaged Cluster Toolkit agent skills (such as `cluster-blueprint-assistant`, `cluster-job-submit`, `gke-kueue-debugging`, and `xpk-to-clustertoolkit`) into the standard project or user skill directories used by Gemini CLI, Claude Code, Codex, and Cursor. Re-running after upgrading `gcluster` refreshes unmodified skill files and prunes files or skills removed from newer releases while skipping locally modified files unless `--force` is passed.

### Usage - init

```bash
gcluster init [flags]
```

### Flags - init

* `--append-instructions`: Safely append or update the `gcluster` guardrail block in project-level `GEMINI.md`, `CLAUDE.md`, or `AGENTS.md` (creates `AGENTS.md` if none exist; only supported with `--skills=project`).
* `--force`: Overwrite locally modified skill files, remove locally modified files dropped in newer releases, recreate corrupt manifests, and take over mismatched-skill folders without deleting unrelated files.
* `--skills <string>`: Where to install skills: `"project"` (`./.agents/skills` and `./.claude/skills`) or `"user"` (`~/.agents/skills` and `~/.claude/skills`) (default `"project"`).

### Examples - init

```bash
# Install or refresh skills in the current project directory
gcluster init

# Install or refresh skills globally in your home directory
gcluster init --skills=user

# Install skills and upsert the guardrail block in project instruction files
gcluster init --append-instructions
```

## gcluster deploy

`gcluster deploy` deploys a cluster on Google Cloud using the deployment directory created by `gcluster create` or creates one from a supplied blueprint file.

### Usage - deploy

```bash
gcluster deploy (<DEPLOYMENT_DIRECTORY> | <BLUEPRINT_FILE>) [flags]
```

### Flags - deploy

* `--add-creator-label`: Add label `ghpc_creator` to the expanded blueprint. When not set, an existing deployment keeps the `ghpc_creator` label it was created with (or none); a new deployment gets it for `@google.com` accounts. Changing this flag on an existing deployment changes labels on every resource and forces replacement of immutable ones such as instance templates.
* `-a, --artifacts <string>`: Artifacts directory (automatically configured if unset).
* `--auto-approve`: Automatically approve proposed changes without prompting.
* `--backend-config <strings>`: Comma-separated list of `name=value` variables to set Terraform backend configuration. Can be used multiple times. Replaces `terraform_backend_defaults` of the blueprint and deployment file (per-group `terraform_backend` blocks are kept). The type defaults to `gcs`; pass `type=` explicitly to replace a backend of another type.
* `-d, --deployment-file <string>`: Deployment file to override blueprint variables and backend configuration.
* `--export-to-cluster-director`: Export the deployment to Cluster Director, overriding the blueprint's `export_to_cluster_director` setting (on by default; pass `=false` to skip exporting or delete a previous export while keeping infrastructure, or `=true` to make export failures fail `gcluster deploy`; deployments that can't be exported, such as GKE, are still skipped). Can't be combined with `--only` or `--skip`. See [Export deployments to Cluster Director](../docs/cluster-director.md).
* `--force`: Forces overwrite of existing deployment directory. If set, `--overwrite-deployment` is implied and no validation is performed on the existing deployment directory.
* `--json-output`: Write Terraform output to JSON file (instead of default English text to console).
* `--only <strings>`: Only apply to groups with the given names (comma-separated).
* `-o, --out <string>`: Sets the output directory where the deployment directory will be created.
* `-w, --overwrite-deployment`: If specified, an existing deployment directory is overwritten by the new deployment.
* `--parallelism <int>`: Limit the number of concurrent operations in Terraform (default: 10, or `GCLUSTER_TERRAFORM_PARALLELISM`).
* `--skip <strings>`: Skip groups with the given names (comma-separated).
* `--skip-gke-security-check`: Skip the GKE security hygiene notice before applying.
* `--skip-validators <strings>`: Validators to skip (comma-separated).
* `-l, --validation-level <string>`: Set validation level to one of (`"ERROR"`, `"WARNING"`, `"IGNORE"`) (default `"ERROR"`).
* `--vars <strings>`: Comma-separated list of `name=value` variables to override YAML configuration. Can be used multiple times.

Refer to the [Selective Deployment and Exclusion Guide](https://github.com/GoogleCloudPlatform/cluster-toolkit/blob/main/examples/machine-learning/README.md#selective-deployment-and-destruction-using---only-and---skip-flags) for more information on managing or skipping specific group deployments.

## gcluster create

`gcluster create` creates a deployment directory. This deployment directory is used to deploy a cluster on Google Cloud.

### Usage - create

```sh
gcluster create <BLUEPRINT_FILE> [flags]
```

### Positional arguments - create

`BLUEPRINT_FILE`: the name of the blueprint file that is used for the deployment.

### Flags - create

* `--add-creator-label`: Add label `ghpc_creator` to the expanded blueprint. When not set, an existing deployment keeps the `ghpc_creator` label it was created with (or none); a new deployment gets it for `@google.com` accounts. Changing this flag on an existing deployment changes labels on every resource and forces replacement of immutable ones such as instance templates.
* `--backend-config strings`: Comma-separated list of `name=value` variables to set Terraform backend configuration. Can be used multiple times. Replaces `terraform_backend_defaults` of the blueprint and deployment file (per-group `terraform_backend` blocks are kept). The type defaults to `gcs`; pass `type=` explicitly to replace a backend of another type.
* `-d, --deployment-file string`: Deployment file to override blueprint variables and backend configuration.
* `--force`: Forces overwrite of existing deployment directory. If set, `--overwrite-deployment` is implied and no validation is performed on the existing deployment directory.
* `-h, --help`: display detailed help for the create command.
* `-o, --out string`: sets the output directory where the AI/ML or HPC deployment directory will be created.
* `-w, --overwrite-deployment`: If specified, an existing deployment directory is overwritten by the new deployment.

  * Terraform state IS preserved.
  * Terraform workspaces are NOT supported (behavior undefined).
  * Packer is NOT supported.

* `--skip-validators strings`: Validators to skip (comma-separated).
* `-l, --validation-level string`: sets validation level to one of (`"ERROR"`, `"WARNING"`, `"IGNORE"`) (default `"ERROR"`).
* `--vars strings`: comma-separated list of name=value variables to override YAML configuration. Can be used multiple times. Strings, arrays, or maps containing comma-separated values must be enclosed in double quotes. The double quotes may require escaping depending on the shell used. Examples below have been tested using a `bash` shell:

  * `--vars foo=bar,baz=2`
  * `--vars bar=2 --vars baz=3.14`
  * `--vars foo=true`
  * `--vars "foo={bar: baz}"`
  * `--vars "\"foo={bar: baz, qux: quux}\""`
  * `--vars "\"foo={bar: baz}\"",\"b=[foo,3,3.14]\"`
  * `--vars "\"a={foo: [bar, baz]}\"",\"b=[foo,3,3.14]\"`
  * `--vars \"b=[foo,3,3.14]\"`
  * `--vars \"b=[[foo,bar],3,3.14]\"`

### Example - create

For example to create a deployment folder using a blueprint named `my-blueprint`,
run the following command:

```bash
gcluster create my-blueprint
```

## gcluster expand

`gcluster expand` takes as input a blueprint file and expands all the fields
necessary to create a deployment without actually creating the deployment
directory. It outputs an expanded blueprint, which can be used for debugging
purposes and can be used as input to `gcluster create`.

### Usage - expand

```bash
gcluster expand BLUEPRINT_NAME [flags]
```

### Flags - expand

* `--add-creator-label`: Add label `ghpc_creator` to the expanded blueprint. When not set, an existing deployment keeps the `ghpc_creator` label it was created with (or none); a new deployment gets it for `@google.com` accounts. Changing this flag on an existing deployment changes labels on every resource and forces replacement of immutable ones such as instance templates.
* `--backend-config strings`: Comma-separated list of `name=value` variables to set Terraform backend configuration. Can be used multiple times. Replaces `terraform_backend_defaults` of the blueprint and deployment file (per-group `terraform_backend` blocks are kept). The type defaults to `gcs`; pass `type=` explicitly to replace a backend of another type.
* `-d, --deployment-file string`: Deployment file to override blueprint variables and backend configuration.
* `-o, --out string`: Output file for the expanded HPC Environment Definition (default `"expanded.yaml"`).
* `--skip-validators strings`: Validators to skip (comma-separated).
* `-l, --validation-level string`: Set validation level to one of (`"ERROR"`, `"WARNING"`, `"IGNORE"`) (default `"ERROR"`).
* `--vars strings`: Comma-separated list of `name=value` variables to override YAML configuration. Can be used multiple times.

## gcluster export-outputs

`gcluster export-outputs` exports Terraform output values from a deployment group for consumption by subsequent deployment groups (e.g., `gcluster export-outputs a3ultra-slurm/cluster-env`).

### Usage - export-outputs

```bash
gcluster export-outputs DEPLOYMENT_GROUP_DIRECTORY [flags]
```

### Flags - export-outputs

* `-a, --artifacts string`: Artifacts directory (default is `<deployment_root>/.ghpc/artifacts`).
* `--parallelism int`: Limit the number of concurrent Terraform operations (`0` (default) defers to `GCLUSTER_TERRAFORM_PARALLELISM` if set, otherwise Terraform's default of `10`).

## gcluster import-inputs

`gcluster import-inputs` imports output values exported by previous deployment groups as input `.tfvars` for subsequent deployment groups (e.g., `gcluster import-inputs a3ultra-slurm/cluster`).

### Usage - import-inputs

```bash
gcluster import-inputs DEPLOYMENT_GROUP_DIRECTORY [flags]
```

### Flags - import-inputs

* `-a, --artifacts string`: Artifacts directory (default is `<deployment_root>/.ghpc/artifacts`).

## gcluster cluster

`gcluster cluster` discovers, lists, and inspects target clusters and storage volumes in a Google Cloud project (`list`, `describe`, `info`, `volume`).

### Usage - cluster

```bash
gcluster cluster <list|describe|info|volume> [flags]
```

### Subcommands - cluster

* `gcluster cluster list [-p <project>]`: Lists GKE clusters in the project.
* `gcluster cluster describe -c <cluster> -l <location>`: Prints the full `gcloud container clusters describe` output (YAML) for the cluster.
* `gcluster cluster info -c <cluster> -l <location>`: Prints a per-node-pool summary (name, machine type, status).
* `gcluster cluster volume -c <cluster> -l <location>`: Lists Toolkit-managed PVCs (label `ghpc_role=file-system`) across all namespaces, with their module or storage class.

## gcluster job

`gcluster job` submits, monitors, and manages batch and distributed workloads across GKE and Kubernetes clusters (`submit`, `list`, `logs`, `cancel`, `inspect`), extracts customizable GKE templates (`gke-template-extract`), and manages saved CLI defaults (`config`). For detailed usage, see [`docs/gcluster_job_guide.md`](../docs/gcluster_job_guide.md).

### Usage - job

```bash
gcluster job <submit|list|logs|cancel|config|inspect|gke-template-extract> [flags]
```

### Subcommands - job

* `gcluster job submit`: Builds/stages workloads and submits `JobSet` or standalone `batch/v1` Indexed `Job` workloads on GKE or Kubernetes clusters, plus Pathways workloads on GKE (`--image` / `--base-image` + `--build-context`, `--image-pull-secret` with automatic `dockerconfigjson` secret discovery, optional Kueue/JobSet adaptation, and GKE-only Pathways flags including `--pathways`, `--pathways-headless`, `--pathways-deploy-sps`, and `--pathways-max-slice-restarts`).
* `gcluster job inspect --name <job> [--show] [--filter=pathways-sps]`: Inspects job or Shared Pathways Service (`pathways-sps`) status, events, and Kubernetes resources.
* `gcluster job list`: Lists jobs (`--status`, `--name-contains`).
* `gcluster job logs`: Streams pod logs.
* `gcluster job cancel`: Cancels workloads.
* `gcluster job config`: Manages saved defaults (`set`, `unset`, `show`).
* `gcluster job gke-template-extract`: Extracts customizable K8s templates.

## gcluster telemetry

`gcluster telemetry` enables or disables anonymous usage telemetry (`on` or `off`).

### Usage - telemetry

```bash
gcluster telemetry [on|off] [flags]
```

## gcluster completion

Generates a script that enables command completion for `gcluster` for a given shell.

For detailed usage information, run `gcluster help completion`

## gcluster help

`gcluster help` prints the usage information for `gcluster` and subcommands of `gcluster`.

To generate usage details for `gcluster`, run `gcluster help`. To generate usage
details for a specific command, for example `expand`, run the following command:

```bash
gcluster help expand
```

## gcluster destroy

`gcluster destroy` destroys all resources in a Toolkit deployment directory.

### Usage - destroy

```bash
gcluster destroy DEPLOYMENT_DIRECTORY [flags]
```

### Flags - destroy

* `-a, --artifacts <string>`: Artifacts directory (automatically configured if unset).
* `--auto-approve`: Automatically approve proposed changes without prompting.
* `--only <strings>`: Only destroy groups with the given names (comma-separated).
* `--skip <strings>`: Skip destroying groups with the given names (comma-separated).
* `--robust`: Perform a robust destroy, including firewall rule cleanup.
* `--parallelism <int>`: Limit the number of concurrent operations in Terraform (default: 10, or `GCLUSTER_TERRAFORM_PARALLELISM`).

Refer to the [Selective Deployment and Exclusion Guide](https://github.com/GoogleCloudPlatform/cluster-toolkit/blob/main/examples/machine-learning/README.md#selective-deployment-and-destruction-using---only-and---skip-flags) for more information on managing or skipping specific group destruction.
