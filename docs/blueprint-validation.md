# Blueprint Validation

The Toolkit contains "validator" functions that perform tests to ensure that deployment variables are valid and that the HPC environment can be provisioned in your Google Cloud project.

These validators run during the deployment folder creation phase (executed by `gcluster create` or the initial stage of `gcluster deploy`). This ensures that all configurations are validated strictly before any infrastructure is provisioned, and before external tools like Terraform or Packer are called.

Validation occurs at two levels:

1. **Blueprint-level Validators:** Global environment checks (e.g., project/region existence) defined in the blueprint or added implicitly.
2. **Module-level (Metadata) Validators:** Input-specific checks (e.g., regex naming patterns) defined within a module's `metadata.yaml`.

To succeed, validators often need the following services to be enabled in your blueprint project(s):

* Compute Engine API (compute.googleapis.com)
* Service Usage API (serviceusage.googleapis.com)

---

## Blueprint-level Validators

One can [explicitly define these validators](#explicit-blueprint-validators); however, the expectation is that the implicit behavior will be useful for most users. When implicit, a validator is added if all deployment variables matching its inputs are defined. Validators that have no inputs are always enabled by default
because they do not require any specific deployment variable.

Each validator is described below:

* `test_project_exists`
  * Inputs: `project_id` (string)
  * PASS: if `project_id` is an existing Google Cloud project and the active
    credentials can access it
  * FAIL: if `project_id` is not an existing Google Cloud project _or_ the
    active credentials cannot access the Google Cloud project
  * If Compute Engine API is not enabled, this validator will fail and provide
    the user with instructions for enabling it
  * Manual test: `gcloud projects describe $(vars.project_id)`
* `test_apis_enabled`
  * Inputs: `project_id` (string); required APIs are discovered from the metadata of modules in the blueprint
  * PASS: if all required services are enabled in each project
  * FAIL: if `project_id` is not an existing Google Cloud project _or_ the
    active credentials cannot access the Google Cloud project
  * If Service Usage API is not enabled, this validator will fail and provide
    the user with instructions for enabling it
  * Manual test: `gcloud services list --enabled --project $(vars.project_id)`
* `test_ml_diagnostics_apis`
  * Inputs: `project_id` (string, optional when implicit); implicitly added when any module sets `enable_ml_diagnostics: true` (checks `hypercomputecluster.googleapis.com`) or `enable_ml_diagnostics_daemon: true` (checks `hypercomputecluster.googleapis.com`, `logging.googleapis.com`, `monitoring.googleapis.com`, and `cloudresourcemanager.googleapis.com`); explicit invocations check all four APIs
  * PASS: if all required APIs for the enabled ML Diagnostics mode(s) are enabled in the target project(s)
  * WARN (Non-blocking): if any required API is not enabled, logs a warning with the `gcloud services enable <disabled_apis> --project=<project_id>` command and opt-out/skip guidance (`enable_ml_diagnostics: false`, `enable_ml_diagnostics_daemon: false`, or `--skip-validators=test_ml_diagnostics_apis`), and allows deployment to continue
  * SKIP: silently skipped in air-gapped environments (`GCLUSTER_AIR_GAPPED=true`); logs a non-blocking warning and skips the check if the Service Usage API is disabled, credentials lack `serviceusage.services.get` or `serviceusage.services.use` permissions (HTTP 403/400), or client initialization, credential, timeout, or transient API errors occur
  * Manual test: `gcloud services list --enabled --project $(vars.project_id)`
* `test_region_exists`
  * Inputs: `project_id` (string), `region` (string)
  * PASS: if region exists and is accessible within the project
  * FAIL: if region does not exist or is not accessible within the project
  * Typical failures involve simple typos
  * Manual test: `gcloud compute regions describe $(vars.region) --project $(vars.project_id)`
* `test_zone_exists`
  * Inputs: `project_id` (string), `zone` (string)
  * PASS: if zone exists and is accessible within the project
  * FAIL: if zone does not exist or is not accessible within the project
  * Typical failures involve simple typos
  * Manual test: `gcloud compute zones describe $(vars.zone) --project $(vars.project_id)`
* `test_zone_in_region`
  * Inputs: `project_id` (string), `zone` (string), `region` (string)
  * PASS: if zone and region exist and the zone is part of the region
  * FAIL: if either region or zone do not exist or the zone is not within the
    region
  * Common failure: changing 1 value but not the other
  * Manual test: `gcloud compute regions describe us-central1 --format="text(zones)" --project $(vars.project_id)`
* `test_machine_type_in_zone`
  * Inputs: `project_id` (string), `zone` (string), `machine_type` (string)
  * PASS: If the machine type is available in the specified zone and project.
  * SKIP (Soft Warning): If the Compute Engine API is disabled or the credentials lack `compute.machineTypes.get` permissions, the validator prints a warning and the check is skipped.
  * FAIL: If the machine type is invalid or unavailable in that zone.
  * Note: To explicitly verify multiple machine types in a zone, add this validator to the blueprint multiple times.
  * Manual test: `gcloud compute machine-types describe $(vars.machine_type) --zone $(vars.zone) --project $(vars.project_id)`
* `test_disk_type_in_zone`
  * Inputs: `project_id` (string), `zone` (string), `disk_type` (string)
  * PASS: If the disk type is available in the specified zone and project.
  * FAIL: If the disk type is invalid or unavailable in that zone.
* `test_reservation_exists`
  * Inputs: `project_id` (string), `zone` (string, optional when implicit), `reservation_name` (string, optional when implicit)
  * PASS: if a standard or future reservation with that name exists in the target project/zone. When run implicitly, automatically scans active modules' `reservation_affinity.specific_reservations` (including shared-reservation `project` fields) and `*reservation*` settings, while skipping modules where Spot, Preemptible, DWS Flex, or Queued Provisioning is active.
* `test_quota_availability`
  * Inputs: `project_id` (string), `region` (string, optional default); resource requirements are derived from the blueprint's modules
  * PASS: If sufficient project/regional quota is available for the requested resources.
* `test_module_not_used`
  * Inputs: none; reads whole blueprint
  * PASS: if all instances of use keyword pass matching variables
  * FAIL: if any instances of use keyword do not pass matching variables
* `test_deployment_variable_not_used`
  * Inputs: none; reads whole blueprint
  * PASS: if all deployment variables are automatically or explicitly used in
    blueprint
  * FAIL: if any deployment variable is unused in the blueprint
* `test_ml_diagnostics_region`
  * Inputs: none when implicit; optional `region` (string) when defined explicitly (if omitted, falls back to `vars.region` or `vars.zone`)
  * Behavior: Runs offline before `test_project_exists` and does not require `project_id` or cloud credentials. When implicit, attaches automatically whenever a module enables `enable_ml_diagnostics_daemon` or evaluates a region/zone-gated default expression to `false`. Always non-blocking: logs a warning to stderr when the Google Cloud ML Diagnostics daemon is enabled in an unsupported region (or when an explicit `region` input is unsupported), prints an informational notice to stdout when a region/zone-gated default resolves to `false` in an unsupported region, and stays silent for supported regions (`asia-south1`, `europe-west1`, `us-central1`, `us-east1`, `us-east4`, `us-east5`, `us-west1`) or explicit `enable_ml_diagnostics_daemon: false`.
  * Skip: Pass `--skip-validators=test_ml_diagnostics_region` or set `-l IGNORE` to silence notices and warnings. See the [ML Diagnostics overview](https://docs.cloud.google.com/tpu/docs/ml-diagnostics/overview) for setup details.

### Explicit Blueprint Validators

Validators can be overwritten and supplied with alternative input values,
however they are limited to the set of functions defined above. As an example,
the default validators added when `project_id`, `region`, and `zone` are defined
is:

```yaml
validators:
  - validator: test_module_not_used
    inputs: {}
  - validator: test_deployment_variable_not_used
    inputs: {}
  - validator: test_project_exists
    inputs:
      project_id: $(vars.project_id)
  - validator: test_apis_enabled
    inputs:
      project_id: $(vars.project_id)
  - validator: test_region_exists
    inputs:
      project_id: $(vars.project_id)
      region: $(vars.region)
  - validator: test_zone_exists
    inputs:
      project_id: $(vars.project_id)
      zone: $(vars.zone)
  - validator: test_zone_in_region
    inputs:
      project_id: $(vars.project_id)
      region: $(vars.region)
      zone: $(vars.zone)
  - validator: test_machine_type_in_zone
    inputs:
      project_id: $(vars.project_id)
      zone: $(vars.zone)
      machine_type: c2-standard-60  # any machine type to verify in the zone
  - validator: test_disk_type_in_zone
    inputs:
      project_id: $(vars.project_id)
      zone: $(vars.zone)
      disk_type: pd-ssd  # any disk type to verify in the zone
```

## Module-level (Metadata) Validators

Module-level validators are defined directly within a module's `metadata.yaml` file under the `ghpc.validators` field. These are primarily used for early validation of module-specific input variables before any infrastructure is provisioned.

By default, a failure in a module-level validator will stop execution and return an error. You can make a validator optional by setting the `level` field to `warning`. In this case, a failure will print a warning message but allow the toolkit to continue.

**Example definition in `metadata.yaml`:**

```yaml
ghpc:
  validators:
  - validator: range
    inputs:
      vars: [versions]
      min: 1
    error_message: "The 'versions' list must contain at least one version."
    level: warning # Optional: failure issues a warning instead of an error
```

### Regex Validator
The `regex` validator ensures that input variables match a specific regular expression pattern. This is commonly used to enforce Google Cloud naming conventions or specific software requirements (like Slurm partition name lengths).

It also supports validating concatenated values across multiple variables (e.g., combined Service Account IDs) by setting `concat: true`.

**Supported Inputs:**
* `vars` (list of strings, required): The list of variable names to validate.
* `pattern` (string, required): The regular expression pattern to match.
* `concat` (boolean, optional, default `false`): If `true`, concatenates the values of all variables in `vars` before matching against `pattern`.
* `separator` (string, optional, default `""`): Delimiter used to join variable values when `concat: true`.
* `allow_null` (list of strings, optional): Variables in `vars` that are permitted to be `null`/empty without failing validation when `concat: true`.
* `optional` (boolean, optional, default `true`): If `true`, validation is skipped if variables are missing or unresolved.

**Basic Example in `metadata.yaml`:**

```yaml
ghpc:
  validators:
    - validator: regex
      inputs:
        vars: [partition_name]
        pattern: "^[a-z0-9]{1,10}$"
      error_message: "partition_name must be lowercase alphanumeric and max 10 characters."
```

**Concatenation Example in `metadata.yaml`:**

```yaml
ghpc:
  validators:
    - validator: regex
      inputs:
        vars: [deployment_name, name]
        concat: true
        separator: "-"
        pattern: "^[a-z][-a-z0-9]{4,28}[a-z0-9]$"
      error_message: "The combined service account ID (deployment_name + name) must be between 6 and 30 characters, start with a lowercase letter, contain only lowercase alphanumeric characters and dashes, and cannot end with a dash."
```

### Allowed Enum Validator
The `allowed_enum` validator ensures that user-provided settings conform to a predefined list of allowed values (enums). Supports optional `case_sensitive` (defaults to true) and `allow_null` (defaults to false) flags.

**Example definition in `metadata.yaml`:**

```yaml
ghpc:
  validators:
  - validator: allowed_enum
    inputs:
      vars: [network_routing_mode]
      allowed: [GLOBAL, REGIONAL]
      case_sensitive: false
      allow_null: false
    error_message: "'network_routing_mode' must be GLOBAL or REGIONAL."
```

### Range Validator
The `range` validator ensures input variables either their values or lengths fall within specified numerical minimum and/or maximum bounds. It supports validating individual numeric values, lists of numeric values, and the number of elements in a list. The optional length_check field (defaulting to false) determines whether to validate the values themselves or the length of the variable.

**Example definition in `metadata.yaml`:**

```yaml
ghpc:
  validators:
  - validator: range
    inputs:
      vars: [versions]
      min: 1
      max: 8
      length_check: true # enables validation of the list's length rather than the individual values it contains.
    error_message: "The 'versions' list must contain at least one version."
```

### Exclusive Validator
The `exclusive` validator ensures that at most one of the specified variables is set (and optionally at least `min_set` variables when `min_set` is specified, e.g. `min_set: 1` to require that exactly one variable in `vars` is set). It treats variables as 'set' if they are non-empty strings, non-zero numbers, true booleans, or non-empty lists/maps.

**Example definition in `metadata.yaml`:**

```yaml
ghpc:
  validators:
  - validator: exclusive
    inputs:
      vars: [preemptible, reserved]
      min_set: 0 # Optional minimum number of variables in vars that must be set
    error_message: "'preemptible' and 'reserved' are mutually exclusive and both cannot be set at the same time."
```

### Required Validator
The `required` validator ensures that a specific set of variables are either present or absent depending on the deprecated flag. It is used to enforce mandatory inputs or to block restricted and deprecated configurations.

vars (list of strings): The list of variable names to check.
deprecated (boolean, optional): If true, the validator checks that the specified variables are not set. Defaults to false (checks that variables are set).

**Example: Enforcing required variables definition in `metadata.yaml`:**

```yaml
ghpc:
  validators:
  - validator: required
    inputs:
      vars: [vpc_network_name, subnetwork_name]
    error_message: "Network details must be provided."
```

**Example: Deprecated variables definition in `metadata.yaml`:**

```yaml
ghpc:
  validators:
  - validator: required
    inputs:
      vars: [legacy_option]
      deprecated: true
    error_message: "The 'legacy_option' is no longer supported."
```

### Conditional Validator
The `conditional` validator enforces that a dependent variable is set or matches a specific value only when a trigger variable condition is met. This is useful for cross-variable dependencies (e.g., if feature X is enabled, setting Y is required).

If trigger_value or dependent_value is omitted, the validator checks if the variable is simply "set" (non-null, true bool, positive integer, and non-empty list/tuple/map).
If a value is provided, it must match exactly. This also supports matching against null to check if a variable is explicitly omitted.

**Example definition in `metadata.yaml`:**

```yaml
ghpc:
  validators:
    - validator: conditional
      inputs:
        trigger: enable_hybrid
        trigger_value: true
        dependent: slurm_control_host
      error_message: "slurm_control_host is required when enable_hybrid is true."
```

### Conditional Regex Validator
The `conditional_regex` validator ensures that a `dependent` string variable matches a regular expression `pattern` when a trigger condition is met. Set `match_expected: false` to require that the variable does not match the pattern.

Specify the condition with `trigger` and `trigger_value`, or use `triggers` to pass a map of variable names or dot-separated nested paths (such as `dws_flex.enabled`) to expected values. Unset or empty dependent variables are skipped unless `required: true` is set.

**Example definition in `metadata.yaml`:**

```yaml
ghpc:
  validators:
    - validator: conditional_regex
      inputs:
        trigger: enable_custom_domain
        trigger_value: true
        dependent: custom_domain_name
        pattern: "^[a-z0-9.-]+\\.[a-z]{2,}$"
        match_expected: true
      error_message: "custom_domain_name must be a valid domain when enable_custom_domain is true."
```

### CIDR Validator
The `cidr` validator ensures that input variables are valid IP CIDR blocks in canonical network form (for example, `192.168.1.0/24` rather than `192.168.1.5/24`). It validates strings, lists of strings, or specific fields within objects and maps when `object_key` is set. Supports optional `allow_null` (defaults to `false`), `split_comma` (defaults to `false`; when `true`, splits comma-separated CIDR strings and validates each non-empty trimmed entry), and `optional` (defaults to `true`) flags.

**Example definition in `metadata.yaml`:**

```yaml
ghpc:
  validators:
  - validator: cidr
    inputs:
      vars: [master_authorized_networks]
      object_key: cidr_block
      split_comma: true
    error_message: "All values in 'master_authorized_networks.cidr_block' must be in CIDR format (e.g. 1.2.3.4/32)."
```

Unlike blueprint-level validators, these are intrinsic to the module and ensure that the module receives data in the exact format required for its internal logic to function.

## Skipping or Disabling Validators

The methods for managing or skipping validation checks vary depending on whether the validator is defined at the blueprint or module level.

### Skipping Blueprint-level Validators
For global environment checks, you can use the following methods to skip specific validators:

* Set `skip` value in validator config:

```yaml
validators:
- validator: test_apis_enabled
  inputs: {}
  skip: true
```

* Use `skip-validators` CLI flag:

```shell
./gcluster create ... --skip-validators="test_project_exists,test_apis_enabled"
```

### Disabling Module-level Validators
Module-scoped validators are defined and managed within the module's `metadata.yaml`. To control them, you must edit the module source directly.

#### To Disable a Validator
To stop a module-level validator from running, **remove** the entry from the list or **comment it out** as shown below:

```yaml
# community/modules/<category>/<module>/metadata.yaml
ghpc:
  validators: [] # Option 1: Set to an empty list
  # Option 2: Comment out the specific validator
  # - validator: regex
  #   inputs:
  #     vars: [partition_name]
  #     pattern: "^[a-z0-9]{1,10}$"
```

### Disabling All Validation (Universal)
To bypass all validation checks—including both blueprint-level and module-level validators—you can set the [validation level](#validation-levels) to `IGNORE`. This provides a single command-line toggle to suppress all automated checks.

* Set the validation level to IGNORE via CLI:

    ```shell
    ./gcluster create -l IGNORE examples/hpc-slurm.yaml
    ```

### Validation levels

Validation levels determine how the toolkit handles a validation failure. These levels apply to both Blueprint-level and Module-level validators.

They can be set to 3 differing levels of behavior using the command-line
`--validation-level` flag:

* `"ERROR"` (default): If any validator fails, the deployment directory will not be
  written. Error messages will be printed to the screen that indicate which
  validator(s) failed and how.
* `"WARNING"`: The deployment directory will be written even if any
  validators fail. Warning messages will be printed to the screen that indicate
  which validator(s) failed and how.
* `"IGNORE"`: Do not execute any validators, even if they are explicitly defined
  in a `validators` block or the default set is implicitly added.

>**Note:** The individual `level: warning` setting allows specific rules to be optional even when the global `--validation-level` is set to `ERROR`. However, the global `--validation-level IGNORE` flag will skip all validators regardless of their individual settings.

For example, this command will set all validators to `WARNING` behavior:

```shell
./gcluster create --validation-level WARNING examples/hpc-slurm.yaml
```

The flag can be shortened to `-l` as shown below using `IGNORE` to disable all
validators.

```shell
./gcluster create -l IGNORE examples/hpc-slurm.yaml
```
