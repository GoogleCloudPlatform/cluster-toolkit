## Cluster Toolkit FrontEnd - Developer Guide
<!--
0        1         2         3         4         5         6         7        8
1234567890123456789012345678901234567890123456789012345678901234567890234567890
-->
### Architecture design

The Cluster Toolkit FrontEnd is a web application integrating several front-end and
back-end technologies. *Django*, a high-level Python-based web framework, forms
the foundation of the web application. The back-end business logics can mostly
be delegated to *Terraform* to create GCP cloud infrastructure required by the
HPC clusters. With Cluster Toolkit, there is no need to define infrastructure
configurations from scratch. Rather, a high-level description of the clusters
are provided for it to generate Terraform configurations.

The overall system design is described in the following figure:

![System Design](images/system-design.png) <!--TODO: refine this sketch-->

In most cases, end-users are expected to use and communicate with the cloud
systems via the FrontEnd. Of course, users from a traditional supercomputing
background may wish to work with HPC clusters from the command line. This is
entirely possible through the Slurm login nodes.

<!--
In a production environment, it is typically good practice to leave the web
application behind a load balancer, which provides additional performance,
calability, and security.

This system is currently NOT capable of being run in parallel, so a Load
Balancer will not add any benefits.
-->

A single compute engine virtual machine, referred to as the **service machine**
from now on, should be created to host the application server, webserver and
database server. In large productions, these servers can of course be hosted on
different machines if desired.

The web application is built upon Django, a Python framework to develop
data-driven dynamic websites. An *nginx* server is configured to serve the
static files of the website, as well as proxying Django URLs to the application
server. ([Uvicorn](https://www.uvicorn.org) is the chosen application server).
Application data is stored in a file-based SQLite database which can be easily
replaced by a managed SQL service for large production environments.

From the web application, HPC clusters can be created on GCP by administrators.
A typical HPC cluster contains a single Slurm controller node, and one or more
login nodes, typically all running on low- to mid-range virtual machines. The
controller node hosts the Slurm job scheduler. Through the job scheduler,
compute nodes can be started or terminated as required. The controller node and
login nodes all provide public IP addresses for administrators or users to SSH
into, although doing so is not mandatory as day-to-day tasks can be performed
via the web interface.

The Slurm job scheduler supports partitions. Each partition can have compute
nodes of different instance types. All major HPC capable instance types can be
supported from a single cluster if so desired. Of course, it is also possible
to create multiple clusters, which is entirely an
operational decision by the administrators.

For each cluster, two shared filesystems are created to host a system directory
for applications and a home directory for users' job data. Additional
filesystems can be created or imported, to be mounted to the clusters.

For each deployment, a GCS bucket is created to hold supporting files,
including configurations to build the service machine. The same GCS bucket is also
served as a long-term backup to application and job data, including log files
for most cloud operations and selected files created by jobs.

Communication between the service machine and clusters is handled by
[Pub/Sub](https://cloud.google.com/pubsub). For technical details, consult the
[Cluster Command & Control](ClusterCommandControl.md) document. Alternatively,
there is an API layer around Django to allow incoming communication to the
service machine.

### Deploy the system

Please follow the deployment section in the
[Administrator’s Guide](admin_guide.md) to deploy the system for testing and
development.

Here are some notes from a developer's perspective:

- The deployment is done using Terraform.
- When `deploy.sh` is invoked, it validates the client machine's development
  environment, collects configuration information from user, save input
  variables in `tf/terraform.tfvars`, and invoke Terraform.
  - The deploy script will check the GCP project being used has the correct
    APIs enabled.  The list of required APIs is embedded in `deploy.sh`
    script - **this will need to be maintained**.
  - The deploy script will also, optionally, use an additional script,
    `script/service_account.sh`, to create a GCP service account.  This sets
    the correct roles/permissions on the account based on a list kept in the
    script - **this will need to be maintained**.
- Terraform creates a hosting VPC and a subnetwork for the deployment, together
  with the necessary firewall rules.
- Terraform creates a supporting GCS bucket. This bucket is not only used
  during deployment, but also provides a long-term storage for clusters
  operating within this deployment.
- Terraform sets up a Pub/Sub topic for communication between the service
  machine and clusters.
- Terraform provisions a compute engine virtual machine to be the service
  machine. A startup script is then executed on the service machine to set up
  the software environment for Cluster Toolkit and Django, and start the web and
  application servers.

### Access the service machine

By default, access to the service machine is restricted to authorised users
(the owner/editor of the hosting GCP project or other users delegated with
sufficient permissions). Use one of the following two methods to access the
system after a new deployment:

- SSH into the service machine directly from the GCP console of the hosting GCP
  project.
- Edit the hosting VM instance by uploading the public SSH key of a client
  machine to grant SSH access.

Immediately after login, run `sudo su -l gcluster` to become the *gcluster*
user. This user account was created during the deployment to be the owner of
the FrontEnd files.

### Directory structures on service machine

The home directory of the *gcluster* account is at `/opt/gcluster`. For a new deployment, the following four sub-directories are created:

- `go` - the development environment of the Go programming language, required to build Google Cluster Toolkit
- `cluster-toolkit` - a clone of the Google Cluster Toolkit project. The `ghpc` binary
   should have already been built during the deployment. The `frontend`
   sub-directory contains the Django-based web application for the FrontEnd and
   other supporting files.
- `django-env` - a Python 3 virtual environment containing everything required
   to support Django development. To activate this environment:
   `source ~/django-env/bin/activate`. Doing so may be required during the
   development, e.g., when running the Django `manage.py` script for
   administration tasks.
- `run` -  directory for run-time data, including the following log files:
  - `nginx-access.log` - web server access log.
  - `nginx-error.log` - web server error log.
  - `supvisor.log` -  Django application server log. Python `print` from
     Django source files will appear in this file for debugging purposes.
  - `django.log` - additional debugging information generated by the Python
     logging module is written here.

### Run-time data

#### For cloud resources

Run-time data to support creating and managing cloud resources are generated
and stored in the following sub-directories within `cluster-toolkit/frontend` on
the service machine:

- `clusters/cluster_\<id>` - holding run-time data for a cluster. `\<id>` here
has a one-to-one mapping to the IDs shown in the frontend's cluster list page.
The directory contains the following:
  - `cluster.yaml` - input file for `gcluster`, generated based on information
    collected from the web interface.
  - `\<cluster_name>_\<random_id>/` - the deployment folder written by
    `gcluster create`. OFE runs `gcluster deploy` and `gcluster destroy` on
    it, never `terraform apply` or `terraform destroy` directly. Should there
    be a need to manually clean up the associated cloud resources, run
    `GOOGLE_APPLICATION_CREDENTIALS="$PWD/cloud_credentials" gcluster destroy
    <deployment folder>` from `clusters/cluster_\<id>`, so that it runs as
    the cluster's credential. The path must be absolute: `gcluster` runs
    Terraform inside the deployment folder.
  - `gcluster.log` - output of every `gcluster` command run for the cluster,
    shown as the cluster's deployment log.
- `vpcs/vpc_\<id>` - similar to above but holding run-time data for a virtual
  network: `vpc.yaml`, a blueprint of `modules/network/vpc`,
  `modules/network/private-service-access` (shared by every Cloud SQL
  cluster on the network) and `modules/network/firewall-rules`. OFE
  refuses to deploy or destroy a folder holding a `main.tf` and no
  `vpc.yaml`, which gcluster did not deploy.
- `fs/fs_\<id>` - similar to above but holding run-time data for a filesystem.
  Currently only GCP Filestore is supported.

Note that life cycles of VPCs and Filestores are managed independently to those
of clusters.

These run-time directories hold the generated Terraform configuration and the
log files, but **not** the Terraform state. Every blueprint OFE writes starts
with a `buckets` group (`cluster_manager.utils.resource_buckets_group`) that
creates the resource's own state bucket, in its project; its name is
generated once (`CloudResource.ensure_buckets`) and kept with the resource.
Each of the blueprint's other Terraform groups keeps its state there under
the group's name (`utils.state_backend`). The `buckets` group's own state is
local, in its folder, which gcluster carries across `gcluster create -w`.
Destroying the deployment (`utils.destroy_deployment`) deletes the bucket
last. Code that needs to inspect state uses
`cluster_manager.utils.get_terraform_state`, which runs `terraform state
pull`, rather than opening a local `terraform.tfstate`.

#### For applications

Application data is stored in the shared filesystem `/opt/cluster`. It contains the following sub-directories:

- `/opt/cluster/spack` contains a Spack v0.17.1 installation.
- When applications are installed via the web interface, supporting files are
  saved in `/opt/cluster/install/<application_id>` where `<application_id>` can
  be located from the web interface.
  - For a Spack installation, a job script `install.sh` is generated to
    submit a Slurm job to the selected partition to run `spack install` of
    the desired package.
  - For a custom installation, a job script `install_submit.sh` is generated
    to submit a Slurm job to the selected partition to execute `job.sh` which
    contains the custom installation steps.
- After each successful installation, Spack application binaries are stored at
  `/opt/cluster/spack/opt/spack/linux-centos7-<arch>` where `<arch>` is the
  architecture of the processors on which the binaries get built, such as
  `cascadelake` or `zen2`.
- Standard output and error files for Slurm jobs are stored in the working
  directories and also uploaded to the GCS bucket associated with the
  deployment at `gs://<deployment_name>-<deployment_zone>-storage/clusters/<cluster_id>/installs/<application_id>/stdout|err`
  so that they remain available even if the clusters are destroyed.

#### For jobs

Job data is stored in the shared filesystem `/home/<username>` for each user.
Here `<username>` is the OS Login username, which is generated by Google and
will be different from the user's normal UNIX name. The home directories
contain the following:

- When a job is submitted from the web interface, supporting files are saved in
  `/home/<username>/jobs/<job_id>` where `<job_id>` can be located from the web
  interface.
- When running a Spack application, a job script `submit.sh` is generated to
  submit a Slurm job. This script performs a `spack load` to set up the
  application environment and then invoke `job.sh` which contains the
  user-supplied custom commands to run the job.
- Standard output and error files for Slurm jobs are uploaded to the GCS bucket
  associated with the deployment at the following URLs:
  `gs://<deployment_name>-<deployment_zone>-storage/clusters/<cluster_id>/jobs/<job_id>/stdout|err`.

Note that a special home directory is created at `/home/root_jobs` to host jobs
submitted by the Django superusers. For convenience they do not need Google
identities and their jobs are run as *root* on the clusters.

### Django development

#### Database Design

Django is great at building data-driven applications. The major system
components, such as clusters, applications, and jobs, can easily map to Django
data models. The database design of this system is best shown with a UML
diagram. This was generated using a function available in the Python
*django-extensions* package (depending on the Python *pydotplus* package and
*graphviz* package to create the image output). To generate the UML diagram,
run from the command line:

```python
python manage.py graph_models -a -X <classes_to_exclude> -o UML_output.png
```

To simplify the output and exclude Django's internal models, append a list of
comma-separated class names after the -X flag. The result is shown below:

![UML](images/db-UML.png)

Note that the *CloudResource* model is at the base of all cloud resources
including network components, storage components, compute instance
(representing a single VM), clusters, and images.

#### Code Layout

The top few layers of the directory hierarchy of the Cluster Toolkit FrontEnd
define the major components:

| dir                         | description |
|-----------------------------|-------------|
| `cluster-toolkit/frontend/` | Top level   |
| `.../cli/`                  | client commandline interface |
| `.../docs/`                 | documentation |
| `.../infrastructure_files/` | Support files for deploying cloud infrastructure |
| `.../tf/`                   | Terraform files for deploying the HPC FrontEnd |
| `.../website/`              | Source code for the HPC Frontend website |

##### Infrastructure Files

| dir                         | description |
|-----------------------------|-------------|
| `.../frontend/infrastructure_files/` | Top level   |
| `.../cluster_startup/`               | What cluster nodes boot from: setup scripts and the C2 daemon |
| `.../gcs_bucket/`                    | The FrontEnd webserver's startup files, copied to its GCS bucket |

These directories hold all the support infrastructure files which are used to
create, provision, and initialize the cloud resources which may be created via
the Cluster Toolkit FrontEnd.

The files under `gcs_bucket` are the FrontEnd webserver's startup scripts and
configuration. During the initial deployment of the Cluster Toolkit FrontEnd,
this directory is copied to a new Google Cloud Storage bucket, which also
holds cluster job and install logs.

Cluster nodes boot from `cluster_startup`. Each cluster's blueprint has a
Cluster Toolkit `startup-script` module per node role
(`ClusterInfo._startup_module`), which uploads the role's runners and grants
that role's service account read access. They run on every boot, in order:
the role's scripts from `cluster_startup/scripts` (`node_setup.sh`,
`dev_env.sh` on login and compute nodes, `spack_install.sh` on the
controller, `spack_setup.sh`, and `containers.sh` where the cluster runs
containers) and, on the controller, the client-side Command & Control daemon
from `cluster_startup/c2_daemon`: the daemon, its configuration (written by
the FrontEnd), its systemd unit, and `install.sh`, which installs it into a
virtualenv and starts it. The daemon reporting in is what marks the cluster
ready.

##### Website

| dir                     | description |
|-------------------------|-------------|
| `.../frontend/website/` | Top level   |
| `.../ghpcfe/`           | Frontend Application dir |
| `....../cluster_manager/` | Utilities for cloud & backend operations |
| `....../management/`     | Extra Django setup commands |
| `....../migrations/`     | Database migration scripts |
| `....../static/`         | Images, Javascript and other static web collateral |
| `....../templates/`      | Web view templates |
| `....../views/`          | Python files for model views |
| `.../templates/`        | All-Social plugin Templates |
| `.../website/`          | Django core website configuration (including `settings.py`) |
| `.../manage.py`         | Core Django application management script |

As with many Django-based web applications, the Cluster Toolkit FrontEnd Django
application is broken across multiple directories, each responsible for some
critical subcomponent of the overall application, implementing the MVT (model,
view, template) architecture.  The `ghpcfe/` directory hosts the pieces
specific to the Cluster Toolkit FrontEnd, whereas the other directories are more
Django-focused.

Under `ghpcfe/`, there are a variety of directories as show in the above
table.  Directly inside this directory is the majority of the Python files
which make up the Frontend web application. Of particular interest would be
`models.py`, which stores the DB models and `forms.py`, for custom web forms.
There are a sufficiently large number of Django views in the application, so
the prototypical `views.py` is broken into its own Python package.

Also under `ghpcfe/` is the `cluster_manager` directory, which contains most of
the "backend" code responsible for gathering cloud information as well as
creating, controlling, and configuring cloud resources.  Of particular interest
here are the files:

- `c2.py`: Responsible for bidirectional communication between the FrontEnd and
  any created clusters.
- `cloud_info.py`: Provides many utilities for querying information from Google
  Cloud about instance types, pricing, VPCs and so forth
- `cluster_info.py`: Responsible for creating clusters and keeping track of
  local-to-frontend cluster metadata

Note that these "backend" functions are often invoked asynchronously if the
tasks performed are time-consuming. Support to asynchronous views were
introduced in Django v3.1.

Finally, `templates` directory contains the web view templates. Django ships
with its own template engine to process these template files and insert dynamic
contents to them.
