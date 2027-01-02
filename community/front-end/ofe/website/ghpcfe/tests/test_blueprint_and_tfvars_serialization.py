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

"""Tests for blueprint YAML scalar serialization, input validation, and Terraform JSON vars."""

import ast
import html
import importlib.util
import json
import re
import sys
import tempfile
import types
import unittest
from pathlib import Path
from unittest import mock

import yaml

OFE_DIR = Path(__file__).resolve().parents[3]
WEBSITE_DIR = OFE_DIR / "website"
CLUSTER_MANAGER = WEBSITE_DIR / "ghpcfe" / "cluster_manager"
BLUEPRINT_DIR = WEBSITE_DIR / "ghpcfe" / "templates" / "blueprint"


def _load_utils():
    spec = importlib.util.spec_from_file_location(
        "ofe_bp_test_utils", CLUSTER_MANAGER / "utils.py"
    )
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


utils = _load_utils()


class _SafeStr(str):
    """Stand-in for django.utils.safestring.SafeString."""


def _load_yaml_extras():
    registered = {}

    class _Library:
        def filter(self, name=None):
            def _dec(fn):
                registered[name or fn.__name__] = fn
                return fn

            return _dec

    django = types.ModuleType("django")
    django_tmpl = types.ModuleType("django.template")
    django_tmpl.Library = _Library
    django_utils = types.ModuleType("django.utils")
    django_safe = types.ModuleType("django.utils.safestring")
    django_safe.mark_safe = _SafeStr
    pkg = types.ModuleType("ofe_tag_stub")
    pkg.__path__ = []
    cm = types.ModuleType("ofe_tag_stub.cluster_manager")
    cm.__path__ = []
    cm.utils = utils
    tt = types.ModuleType("ofe_tag_stub.templatetags")
    tt.__path__ = []

    stubs = {
        "django": django,
        "django.template": django_tmpl,
        "django.utils": django_utils,
        "django.utils.safestring": django_safe,
        "ofe_tag_stub": pkg,
        "ofe_tag_stub.cluster_manager": cm,
        "ofe_tag_stub.cluster_manager.utils": utils,
        "ofe_tag_stub.templatetags": tt,
    }
    with mock.patch.dict(sys.modules, stubs):
        spec = importlib.util.spec_from_file_location(
            "ofe_tag_stub.templatetags.yaml_extras",
            WEBSITE_DIR / "ghpcfe" / "templatetags" / "yaml_extras.py",
        )
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)
    return registered


REGISTERED_FILTERS = _load_yaml_extras()


def _resolve_var(expr, ctx):
    expr = expr.strip()
    if (expr.startswith('"') and expr.endswith('"')) or (
        expr.startswith("'") and expr.endswith("'")
    ):
        return expr[1:-1]
    if expr == "True":
        return True
    if expr == "False":
        return False
    parts = expr.split(".")
    val = ctx.get(parts[0])
    for attr in parts[1:]:
        if val is None:
            return None
        val = val.get(attr) if isinstance(val, dict) else getattr(val, attr, None)
    return val


def _eval_cond(cond, ctx):
    cond = cond.strip()
    if cond.startswith("not "):
        return not _eval_cond(cond[4:], ctx)
    for op, fn in (
        (" == ", lambda a, b: a == b),
        (" > ", lambda a, b: a > b),
    ):
        if op in cond:
            left, right = cond.split(op, 1)
            rval = int(right) if right.strip().isdigit() else _resolve_var(right, ctx)
            return fn(_resolve_var(left, ctx), rval)
    return bool(_resolve_var(cond, ctx))


def _render_django_template(text, ctx):
    """Evaluate the Django template subset used by templates/blueprint/*.yaml.j2."""
    text = re.sub(r"\{% comment %\}.*?\{% endcomment %\}", "", text, flags=re.DOTALL)
    token_re = re.compile(r"(\{%.*?%\}|\{\{.*?\}\})", re.DOTALL)
    tokens = token_re.split(text)

    def _render_block(idx, local_ctx, stop_tags):
        out = []
        while idx < len(tokens):
            tok = tokens[idx]
            idx += 1
            if tok.startswith("{%"):
                tag = tok[2:-2].strip()
                if tag in stop_tags:
                    return "".join(out), idx, tag
                if tag.startswith("if "):
                    cond = _eval_cond(tag[3:], local_ctx)
                    then_out, idx, end_tag = _render_block(idx, local_ctx, {"else", "endif"})
                    else_out = ""
                    if end_tag == "else":
                        else_out, idx, _ = _render_block(idx, local_ctx, {"endif"})
                    out.append(then_out if cond else else_out)
                elif tag.startswith("for "):
                    var_name, _, iter_expr = tag[4:].partition(" in ")
                    start_idx = idx
                    _, end_idx, _ = _render_block(start_idx, local_ctx, {"endfor"})
                    for item in _resolve_var(iter_expr, local_ctx) or []:
                        sub_ctx = dict(local_ctx)
                        sub_ctx[var_name.strip()] = item
                        body, _, _ = _render_block(start_idx, sub_ctx, {"endfor"})
                        out.append(body)
                    idx = end_idx
                else:
                    raise AssertionError(f"Unsupported template tag: {tag}")
            elif tok.startswith("{{"):
                inner = tok[2:-2].strip()
                parts = [p.strip() for p in inner.split("|")]
                val = _resolve_var(parts[0], local_ctx)
                for flt in parts[1:]:
                    if flt in REGISTERED_FILTERS:
                        val = REGISTERED_FILTERS[flt](val)
                    elif flt == "lower":
                        val = str(val).lower()
                    elif flt == "safe":
                        val = _SafeStr("" if val is None else val)
                    else:
                        raise AssertionError(f"Unsupported template filter: {flt}")
                if val is None:
                    out.append("")
                elif isinstance(val, _SafeStr):
                    out.append(val)
                else:
                    out.append(html.escape(str(val), quote=True))
            else:
                out.append(tok)
        return "".join(out), idx, ""

    rendered, _, _ = _render_block(0, ctx, set())
    return rendered


class _MiniTemplate:
    def __init__(self, path):
        self._text = path.read_text(encoding="utf-8")

    def render(self, context):
        return _render_django_template(self._text, context)


class _MiniTemplateEngine:
    def get_template(self, name):
        return _MiniTemplate(WEBSITE_DIR / "ghpcfe" / "templates" / name)


def _load_cluster_module(name):
    pkg = types.ModuleType("ofe_bp_stub")
    pkg.__path__ = []
    cm = types.ModuleType("ofe_bp_stub.cluster_manager")
    cm.__path__ = []
    cm.utils = utils
    cm.c2 = mock.MagicMock()
    cm.cloud_info = mock.MagicMock()
    models = types.ModuleType("ofe_bp_stub.models")
    for cls_name in (
        "Cluster",
        "ApplicationInstallationLocation",
        "ComputeInstance",
        "ContainerRegistry",
        "VirtualNetwork",
        "VirtualSubnet",
    ):
        setattr(models, cls_name, mock.MagicMock())
    grafana = types.ModuleType("ofe_bp_stub.grafana")

    django = types.ModuleType("django")
    django.__path__ = []
    django_core = types.ModuleType("django.core")
    django_core.__path__ = []
    django_exc = types.ModuleType("django.core.exceptions")
    django_exc.ValidationError = ValueError
    django_tmpl = types.ModuleType("django.template")
    django_tmpl.engines = {"django": _MiniTemplateEngine()}
    django_utils = types.ModuleType("django.utils")
    django_utils.__path__ = []
    django_tz = types.ModuleType("django.utils.timezone")

    google = types.ModuleType("google")
    google.__path__ = []
    api_core = types.ModuleType("google.api_core")
    api_core.__path__ = []
    api_exc = types.ModuleType("google.api_core.exceptions")
    api_exc.PermissionDenied = PermissionError

    retry_mod = types.ModuleType("retry")
    retry_mod.retry = lambda *a, **k: (lambda fn: fn)

    website = types.ModuleType("website")
    website.__path__ = []
    settings = types.ModuleType("website.settings")
    settings.SITE_NAME = "ofe-test-site"

    stubs = {
        "ofe_bp_stub": pkg,
        "ofe_bp_stub.cluster_manager": cm,
        "ofe_bp_stub.cluster_manager.utils": utils,
        "ofe_bp_stub.cluster_manager.c2": cm.c2,
        "ofe_bp_stub.cluster_manager.cloud_info": cm.cloud_info,
        "ofe_bp_stub.models": models,
        "ofe_bp_stub.grafana": grafana,
        "django": django,
        "django.core": django_core,
        "django.core.exceptions": django_exc,
        "django.template": django_tmpl,
        "django.utils": django_utils,
        "django.utils.timezone": django_tz,
        "google": google,
        "google.api_core": api_core,
        "google.api_core.exceptions": api_exc,
        "retry": retry_mod,
        "website": website,
        "website.settings": settings,
    }
    with mock.patch.dict(sys.modules, stubs):
        spec = importlib.util.spec_from_file_location(
            f"ofe_bp_stub.cluster_manager.{name}",
            CLUSTER_MANAGER / f"{name}.py",
        )
        mod = importlib.util.module_from_spec(spec)
        sys.modules[spec.name] = mod
        spec.loader.exec_module(mod)
    return mod


clusterinfo = _load_cluster_module("clusterinfo")
vpc_mod = _load_cluster_module("vpc")
workbenchinfo = _load_cluster_module("workbenchinfo")


class YamlScalarAndValidatorTests(unittest.TestCase):
    """Tests for yaml_scalar(), escape_bp_expr(), and utils validators."""

    def test_yaml_scalar_roundtrips_special_and_multiline_strings(self):
        cases = [
            ("/mnt/data", "/mnt/data"),
            ("$controller", "$controller"),
            ("10.0.0.1@tcp:10.0.0.2@tcp", "10.0.0.1@tcp:10.0.0.2@tcp"),
            ("true", "true"),
            ("a: b # comment", "a: b # comment"),
            ('p@ss"w\'rd\\1', 'p@ss"w\'rd\\1'),
            ("line1\n  extra_key: injected", "line1\n  extra_key: injected"),
            ("$(vars.project_id)", r"\$(vars.project_id)"),
            ("((expr))", r"\((expr))"),
            (None, ""),
        ]
        for raw, expected in cases:
            with self.subTest(raw=raw):
                doc = yaml.safe_load(f"key: {utils.yaml_scalar(raw)}\n")
                self.assertEqual(doc, {"key": expected})

    def test_validators_accept_valid_and_reject_invalid_values(self):
        self.assertIsNone(utils.validate_mount_path("/mnt/shared_data-1"))
        self.assertIsNotNone(utils.validate_mount_path("/"))
        self.assertIsNotNone(utils.validate_mount_path("//"))
        self.assertIsNotNone(utils.validate_mount_path("/."))
        self.assertIsNotNone(utils.validate_mount_path("relative/path"))
        self.assertIsNotNone(utils.validate_mount_path("/mnt/../etc"))
        self.assertIsNotNone(utils.validate_mount_path("/mnt/a\nb: c"))

        self.assertIsNone(utils.validate_mount_options(""))
        self.assertIsNone(utils.validate_mount_options("ro,nfsvers=4,rsize=1048576"))
        self.assertIsNotNone(utils.validate_mount_options("ro\nfoo: bar"))
        self.assertIsNotNone(utils.validate_mount_options("ro rw"))

        for valid_host in (
            "",
            "10.0.0.5",
            "2001:db8::1",
            "nfs-server.internal",
            "10.0.0.5@tcp:10.0.0.6@tcp",
        ):
            self.assertIsNone(utils.validate_hostname_or_ip(valid_host))
        for bad_host in (
            "10.0.0.5\nextra: 1",
            "bad host",
            "10.0.0.5@",
            "fe80::1%eth0",
            "fe80::1%1",
        ):
            self.assertIsNotNone(utils.validate_hostname_or_ip(bad_host))

        self.assertIsNone(utils.validate_export_name("/vol1/share"))
        self.assertIsNone(utils.validate_export_name("lustrefs"))
        self.assertIsNotNone(utils.validate_export_name("../escape"))
        self.assertIsNotNone(utils.validate_export_name("/vol1\nx: y"))

        self.assertIsNone(utils.validate_no_control_chars("p@ss:word!"))
        self.assertIsNotNone(utils.validate_no_control_chars("line1\nline2"))

        self.assertIsNone(utils.validate_gcp_project_id("my-proj-123"))
        self.assertIsNone(utils.validate_gcp_project_id("example.com:my-proj"))
        self.assertIsNone(
            utils.validate_gcp_project_id("my-organization.com:hpc-cluster-prod")
        )
        self.assertIsNotNone(utils.validate_gcp_project_id("a.b:cd"))
        self.assertIsNotNone(utils.validate_gcp_project_id('bad"\n'))

        self.assertIsNone(utils.validate_gcp_resource_name("us-central1-a"))
        self.assertIsNotNone(utils.validate_gcp_resource_name("Bad_Name"))

        self.assertIsNone(utils.validate_gcp_bucket_name("my-bucket_01.test"))
        self.assertIsNotNone(utils.validate_gcp_bucket_name("BAD/BUCKET"))

        self.assertIsNone(utils.validate_disk_type("PD_SSD"))
        self.assertIsNotNone(utils.validate_disk_type('pd-ssd"\n'))

        self.assertIsNone(utils.validate_email("alice@example.com"))
        self.assertIsNotNone(utils.validate_email('alice@example.com"\n'))

    def test_yaml_extras_filter_and_settings_builtin(self):
        settings_text = (WEBSITE_DIR / "website" / "settings.py").read_text(
            encoding="utf-8"
        )
        self.assertIn('"ghpcfe.templatetags.yaml_extras"', settings_text)
        self.assertIn("yaml_str", REGISTERED_FILTERS)
        rendered = REGISTERED_FILTERS["yaml_str"]("$(vars.x)")
        self.assertIsInstance(rendered, _SafeStr)
        self.assertEqual(rendered, json.dumps(r"\$(vars.x)"))

    def test_model_validators_and_field_wiring(self):
        tree = ast.parse(
            (WEBSITE_DIR / "ghpcfe" / "models.py").read_text(encoding="utf-8")
        )
        expected_wiring = {
            ("Filesystem", "hostname_or_ip"): ["HostnameOrIPValidator"],
            ("FilesystemExport", "export_name"): ["ExportNameValidator"],
            ("MountPoint", "mount_options"): ["MountOptionsValidator"],
            ("MountPoint", "mount_path"): ["MountPathValidator"],
            ("WorkbenchMountPoint", "mount_path"): ["MountPathValidator"],
            ("ContainerRegistry", "repo_password"): ["NoControlCharsValidator"],
            ("ContainerRegistry", "repo_username"): ["NoControlCharsValidator"],
        }
        target_validators = {
            "MountPathValidator",
            "MountOptionsValidator",
            "HostnameOrIPValidator",
            "ExportNameValidator",
            "NoControlCharsValidator",
        }
        wired = {}
        validator_defs = []
        for node in tree.body:
            if isinstance(node, ast.FunctionDef) and node.name in target_validators:
                validator_defs.append(node)
            elif isinstance(node, ast.ClassDef):
                for stmt in node.body:
                    if (
                        isinstance(stmt, ast.Assign)
                        and len(stmt.targets) == 1
                        and isinstance(stmt.targets[0], ast.Name)
                        and isinstance(stmt.value, ast.Call)
                    ):
                        for kw in stmt.value.keywords:
                            if kw.arg == "validators" and isinstance(kw.value, ast.List):
                                wired[(node.name, stmt.targets[0].id)] = [
                                    elt.id
                                    for elt in kw.value.elts
                                    if isinstance(elt, ast.Name)
                                ]
        for key, expected in expected_wiring.items():
            self.assertEqual(wired.get(key), expected, f"Missing validator on {key}")

        ns = {
            "ValidationError": ValueError,
            **{k: getattr(utils, k) for k in dir(utils) if k.startswith("validate_")},
        }
        exec(  # pylint: disable=exec-used
            compile(
                ast.Module(body=validator_defs, type_ignores=[]),
                "models.py",
                "exec",
            ),
            ns,
        )
        for fn_name, ok_val, bad_val in (
            ("MountPathValidator", "/mnt/data", "relative/path"),
            ("MountOptionsValidator", "ro,flock", "ro\nbad: 1"),
            ("HostnameOrIPValidator", "10.0.0.1@tcp", "bad host"),
            ("ExportNameValidator", "/vol1", "../escape"),
            ("NoControlCharsValidator", "secret!", "bad\npw"),
        ):
            self.assertIsNone(ns[fn_name](ok_val))
            with self.assertRaises(ValueError):
                ns[fn_name](bad_val)


def _model_field_names(model_name):
    tree = ast.parse(
        (WEBSITE_DIR / "ghpcfe" / "models.py").read_text(encoding="utf-8")
    )
    for node in tree.body:
        if isinstance(node, ast.ClassDef) and node.name == model_name:
            return {
                stmt.targets[0].id
                for stmt in node.body
                if isinstance(stmt, ast.Assign)
                and len(stmt.targets) == 1
                and isinstance(stmt.targets[0], ast.Name)
                and isinstance(stmt.value, ast.Call)
                and isinstance(stmt.value.func, ast.Attribute)
                and isinstance(stmt.value.func.value, ast.Name)
                and stmt.value.func.value.id == "models"
            }
    raise AssertionError(f"Model {model_name} not found in models.py")


class ClusterTemplateRenderingTests(unittest.TestCase):
    """End-to-end rendering of all 5 blueprint templates via ClusterInfo."""

    def _make_cluster(self, tmpdir):
        shared_export = types.SimpleNamespace(
            export_name="/home", server_name=None
        )
        lustre_export = types.SimpleNamespace(
            export_name="lustrefs", server_name="10.0.0.10@tcp:10.0.0.11@tcp"
        )
        mp_shared = types.SimpleNamespace(
            id=1,
            export=shared_export,
            mount_path="/home",
            mount_options="",
            fstype_name="nfs",
        )
        mp_lustre = types.SimpleNamespace(
            id=2,
            export=lustre_export,
            mount_path="/lustre",
            mount_options="ro,flock",
            fstype_name="lustre",
        )
        part = types.SimpleNamespace(
            id=5,
            name="compute-a",
            exclusive=True,
            enable_placement=False,
            enable_node_reuse=True,
            enable_tier1_networking=False,
            enable_hyperthreads=True,
            machine_type="n2-standard-4",
            reservation_name="res-1",
            dynamic_node_count=4,
            static_node_count=0,
            boot_disk_size=50,
            boot_disk_type="pd-standard",
            image=types.SimpleNamespace(
                family="custom-img", source_image_family="Custom"
            ),
            additional_disk_count=1,
            additional_disk_size=100,
            additional_disk_type="pd-ssd",
            additional_disk_auto_delete=True,
            GPU_per_node=1,
            GPU_type="nvidia-tesla-t4",
        )
        part_imported = types.SimpleNamespace(
            **{
                **part.__dict__,
                "id": 6,
                "name": "comp-b",
                "reservation_name": "",
                "image": types.SimpleNamespace(
                    family="imported-img", source_image_family="Imported"
                ),
            }
        )
        part_e2_default = types.SimpleNamespace(
            **{
                **part.__dict__,
                "id": 7,
                "name": "comp-e2",
                "machine_type": "e2-standard-4",
                "reservation_name": "",
                "image": None,
                "additional_disk_count": 0,
                "GPU_per_node": 0,
            }
        )
        valid_registry_fields = _model_field_names("ContainerRegistry")

        def _validate_registry_save(update_fields=None):
            if update_fields is not None:
                unknown = set(update_fields) - valid_registry_fields
                if unknown:
                    raise ValueError(
                        f"Unknown ContainerRegistry update_fields: {sorted(unknown)}"
                    )

        registry = types.SimpleNamespace(
            id=9,
            repo_mode="REMOTE_REPOSITORY",
            format="DOCKER",
            use_public_repository=False,
            repo_mirror_url="https://registry.example.com",
            use_upstream_credentials=True,
            repo_username="user$(vars.project_id)",
            repo_password='p@ss"word:1',
            status="n",
            save=mock.Mock(side_effect=_validate_registry_save),
        )
        reg_standard = types.SimpleNamespace(
            **{
                **registry.__dict__,
                "id": 10,
                "repo_mode": "STANDARD_REPOSITORY",
                "use_public_repository": False,
                "repo_mirror_url": "",
                "use_upstream_credentials": False,
                "repo_username": "",
                "repo_password": "",
                "save": mock.Mock(side_effect=_validate_registry_save),
            }
        )
        reg_public = types.SimpleNamespace(
            **{
                **registry.__dict__,
                "id": 11,
                "status": "i",
                "repo_mode": "REMOTE_REPOSITORY",
                "use_public_repository": True,
                "repo_mirror_url": "",
                "use_upstream_credentials": False,
                "repo_username": "",
                "repo_password": "",
                "save": mock.Mock(side_effect=_validate_registry_save),
            }
        )
        deleted_reg = types.SimpleNamespace(
            **{
                **registry.__dict__,
                "id": 12,
                "status": "d",
                "save": mock.Mock(side_effect=_validate_registry_save),
            }
        )
        all_registries = [registry, reg_standard, reg_public, deleted_reg]

        class _QuerySet(list):
            def exists(self):
                return bool(self)

        cluster = types.SimpleNamespace(
            id=7,
            name="demo",
            cloud_id="demo-1234abcd",
            project_id="my-gcp-project",
            cloud_region="us-central1",
            cloud_zone="us-central1-a",
            use_bigquery=False,
            use_cloudsql=True,
            use_containers=True,
            enable_slurm_auth=True,
            controller_instance_type="c2-standard-4",
            controller_disk_type="pd-standard",
            controller_disk_size=100,
            controller_node_image=None,
            num_login_nodes=1,
            login_node_instance_type="n2-standard-2",
            login_node_disk_type="pd-standard",
            login_node_disk_size=50,
            login_node_image=None,
            subnet=types.SimpleNamespace(
                cloud_id="demo-subnet",
                vpc=types.SimpleNamespace(cloud_id="demo-vpc"),
            ),
            cloud_credential=types.SimpleNamespace(
                detail=json.dumps({"project_id": "my-gcp-project"})
            ),
            shared_fs=types.SimpleNamespace(
                exports=types.SimpleNamespace(all=lambda: [shared_export])
            ),
            mount_points=types.SimpleNamespace(
                order_by=lambda _f: [mp_shared, mp_lustre]
            ),
            partitions=types.SimpleNamespace(
                all=lambda: [part, part_imported, part_e2_default]
            ),
            container_registry_relations=types.SimpleNamespace(
                exclude=lambda **kw: _QuerySet(
                    [
                        r
                        for r in all_registries
                        if not (
                            kw and all(getattr(r, k) == v for k, v in kw.items())
                        )
                    ]
                )
            ),
        )
        cfg = {
            "baseDir": Path(tmpdir),
            "server": {
                "gcs_bucket": "ofe-control-bucket",
                "terraform_state_bucket": "ofe-state-bucket",
            },
        }
        return cluster, registry, cfg

    def test_all_five_templates_present_and_render_valid_blueprint(self):
        expected_templates = {
            "cluster_config.yaml.j2",
            "partition_config.yaml.j2",
            "filesystem_config.yaml.j2",
            "cloudsql_config.yaml.j2",
            "artifact_registry_config.yaml.j2",
        }
        self.assertEqual(
            {p.name for p in BLUEPRINT_DIR.glob("*.yaml.j2")},
            expected_templates,
        )

        with tempfile.TemporaryDirectory() as tmp:
            cluster, registry, cfg = self._make_cluster(tmp)
            with mock.patch.object(
                utils, "load_config", return_value=cfg
            ), mock.patch.object(
                utils, "get_state_namespace", return_value="20261231-abcd1234"
            ):
                ci = clusterinfo.ClusterInfo(cluster)
                ci.cluster_dir.mkdir(parents=True)
                ci._prepare_ghpc_yaml()  # pylint: disable=protected-access
                doc = yaml.safe_load(
                    (ci.cluster_dir / "cluster.yaml").read_text(encoding="utf-8")
                )

            modules = {
                m["id"]: m for m in doc["deployment_groups"][0]["modules"]
            }
            # Shared FS preserves $controller and omits blank mount_options.
            self.assertEqual(modules["mount_num_1"]["settings"]["server_ip"], "$controller")
            self.assertNotIn("mount_options", modules["mount_num_1"]["settings"])
            # Lustre MGS NID and non-blank mount_options are preserved.
            self.assertEqual(
                modules["mount_num_2"]["settings"]["server_ip"],
                "10.0.0.10@tcp:10.0.0.11@tcp",
            )
            self.assertEqual(
                modules["mount_num_2"]["settings"]["mount_options"], "ro,flock"
            )
            # Registry credentials escape blueprint expressions and quotes.
            reg_settings = modules["registry_9"]["settings"]
            self.assertEqual(
                reg_settings["repo_username"], r"user\$(vars.project_id)"
            )
            self.assertEqual(reg_settings["repo_password"], 'p@ss"word:1')
            self.assertEqual(registry.status, "i")
            registry.save.assert_called_once_with(update_fields=["status"])
            # STANDARD_REPOSITORY, public REMOTE_REPOSITORY, and deleted registry filtering.
            self.assertEqual(
                modules["registry_10"]["settings"],
                {"repo_mode": "STANDARD_REPOSITORY", "format": "DOCKER"},
            )
            self.assertEqual(
                modules["registry_11"]["settings"],
                {
                    "repo_mode": "REMOTE_REPOSITORY",
                    "format": "DOCKER",
                    "use_upstream_credentials": False,
                    "repo_public_repository": "DOCKER_HUB",
                },
            )
            reg_public = [
                r for r in cluster.container_registry_relations.exclude() if r.id == 11
            ][0]
            reg_public.save.assert_not_called()
            self.assertNotIn("registry_12", modules)
            deleted_reg = [
                r for r in cluster.container_registry_relations.exclude() if r.id == 12
            ][0]
            self.assertEqual(deleted_reg.status, "d")
            deleted_reg.save.assert_not_called()
            # Partition and CloudSQL render cleanly.
            self.assertEqual(
                modules["partition_5-nodeset"]["settings"]["reservation_name"],
                "projects/my-gcp-project/reservations/res-1",
            )
            self.assertEqual(
                modules["partition_5-nodeset"]["settings"]["instance_image"]["family"],
                "image-custom-img",
            )
            self.assertNotIn(
                "reservation_name",
                modules["partition_6-nodeset"]["settings"],
            )
            self.assertEqual(
                modules["partition_6-nodeset"]["settings"]["instance_image"]["family"],
                "imported-img",
            )
            self.assertEqual(
                modules["partition_7-nodeset"]["settings"]["on_host_maintenance"],
                "MIGRATE",
            )
            self.assertEqual(
                modules["partition_7-nodeset"]["settings"]["instance_image"],
                {
                    "family": "aci-cpu-rocky-linux-9-slurm-2605-amd64",
                    "project": "advanced-compute-images",
                },
            )
            self.assertEqual(
                modules["slurm-sql"]["settings"]["sql_instance_name"],
                "sql-demo-1234abcd",
            )

            # Ready registries are not demoted during Day-2 blueprint regeneration.
            registry.status = "r"
            registry.save.reset_mock()
            with mock.patch.object(
                utils, "load_config", return_value=cfg
            ), mock.patch.object(
                utils, "get_state_namespace", return_value="20261231-abcd1234"
            ):
                ci._prepare_ghpc_yaml()  # pylint: disable=protected-access
            self.assertEqual(registry.status, "r")
            registry.save.assert_not_called()

    def test_filesystems_when_shared_fs_is_none(self):
        with tempfile.TemporaryDirectory() as tmp:
            cluster, _registry, cfg = self._make_cluster(tmp)
            cluster.shared_fs = None
            mp_ext = types.SimpleNamespace(
                id=2,
                mount_path="/mnt/lustre",
                mount_options="ro,flock",
                fstype_name="lustre",
                export=types.SimpleNamespace(
                    export_name="/fsx",
                    server_name="10.0.0.10@tcp:10.0.0.11@tcp",
                ),
            )
            cluster.mount_points = types.SimpleNamespace(
                order_by=lambda _f: [mp_ext]
            )
            with mock.patch.object(utils, "load_config", return_value=cfg):
                ci = clusterinfo.ClusterInfo(cluster)
                rendered, refs = ci._prepare_ghpc_filesystems()  # pylint: disable=protected-access
            self.assertEqual(refs, ["mount_num_2"])
            self.assertIn("10.0.0.10@tcp:10.0.0.11@tcp", rendered)

    def test_invalid_inputs_rejected_before_writing_or_saving(self):
        def _bad_password(_cluster, registry):
            registry.repo_password = "bad\npassword"

        def _bad_second_registry(cluster, registry):
            bad_reg = types.SimpleNamespace(
                **{**registry.__dict__, "id": 10, "repo_password": "bad\npassword"}
            )
            cluster.container_registry_relations = types.SimpleNamespace(
                exclude=lambda **_: [registry, bad_reg]
            )

        def _bad_cloud_id(cluster, _registry):
            cluster.cloud_id = "Bad_Cloud_ID"

        def _bad_mount(cluster, _registry):
            cluster.mount_points.order_by("mount_order")[1].export.server_name = (
                "bad host"
            )

        def _empty_mount_server(cluster, _registry):
            cluster.mount_points.order_by("mount_order")[1].export.server_name = ""

        def _no_subnet(cluster, _registry):
            cluster.subnet = None

        def _no_vpc(cluster, _registry):
            cluster.subnet.vpc = None

        for idx, (mutate, err_re) in enumerate(
            (
                (_bad_password, r"registry 9: repo_password"),
                (_bad_second_registry, r"registry 10: repo_password"),
                (_bad_cloud_id, r"invalid cloud_id"),
                (_bad_mount, r"mount 2 invalid server_ip"),
                (_empty_mount_server, r"mount 2 invalid server_ip"),
                (_no_subnet, r"has no subnet or VPC configured"),
                (_no_vpc, r"has no subnet or VPC configured"),
            )
        ):
            with self.subTest(case=idx), tempfile.TemporaryDirectory() as tmp:
                cluster, registry, cfg = self._make_cluster(tmp)
                mutate(cluster, registry)
                with mock.patch.object(
                    utils, "load_config", return_value=cfg
                ), mock.patch.object(
                    utils, "get_state_namespace", return_value="20261231-abcd1234"
                ):
                    ci = clusterinfo.ClusterInfo(cluster)
                    ci.cluster_dir.mkdir(parents=True)
                    with self.assertRaisesRegex(ValueError, err_re):
                        ci._prepare_ghpc_yaml()  # pylint: disable=protected-access
                registry.save.assert_not_called()
                self.assertFalse((ci.cluster_dir / "cluster.yaml").exists())


class TerraformJsonVarsTests(unittest.TestCase):
    """Tests for JSON serialization and validation in vpc.py and workbenchinfo.py."""

    def test_vpc_tfvars_and_datablocks_emit_json_and_validate(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            src = base / "infrastructure_files" / "vpc_tf" / "GCP"
            src.mkdir(parents=True)
            (src / "main.tf").write_text("# main\n", encoding="utf-8")
            cfg = {
                "baseDir": base,
                "server": {"terraform_state_bucket": "state-bkt"},
            }
            vpc = types.SimpleNamespace(
                id=4,
                cloud_id="my-vpc",
                cloud_provider="GCP",
                cloud_region="us-central1",
                cloud_zone=None,
                is_managed=False,
                cloud_credential=types.SimpleNamespace(
                    detail=json.dumps({"project_id": "my-gcp-project"})
                ),
            )
            with mock.patch.object(
                utils, "load_config", return_value=cfg
            ), mock.patch.object(
                utils, "get_state_namespace", return_value="20261231-abcd1234"
            ), mock.patch.object(utils, "run_terraform"):
                vpc_mod.create_vpc(vpc)

            managed_vpc = types.SimpleNamespace(
                id=3,
                cloud_id=None,
                cloud_provider="GCP",
                cloud_region="us-central1",
                cloud_zone=None,
                is_managed=True,
                cloud_credential=vpc.cloud_credential,
            )
            with mock.patch.object(
                utils, "load_config", return_value=cfg
            ), mock.patch.object(
                utils, "get_state_namespace", return_value="20261231-abcd1234"
            ), mock.patch.object(utils, "run_terraform"):
                vpc_mod.create_vpc(managed_vpc)
            managed_dir = base / "vpcs" / "vpc_3"
            self.assertTrue((managed_dir / "terraform.tfvars.json").exists())
            self.assertTrue((managed_dir / "main.tf").exists())
            self.assertFalse((managed_dir / "vpc.tf.json").exists())

            vpc_dir = base / "vpcs" / "vpc_4"
            tfvars = json.loads(
                (vpc_dir / "terraform.tfvars.json").read_text(encoding="utf-8")
            )
            self.assertEqual(
                tfvars,
                {
                    "region": "us-central1",
                    "project": "my-gcp-project",
                },
            )
            vpc_data = json.loads(
                (vpc_dir / "vpc.tf.json").read_text(encoding="utf-8")
            )
            self.assertEqual(
                vpc_data,
                {"data": {"google_compute_network": {"the_vpc": {"name": "my-vpc"}}}},
            )

            subnet = types.SimpleNamespace(
                id=11, cloud_id="my-subnet", cloud_provider="GCP", vpc=vpc
            )
            sub_path = vpc_mod.generate_subnet_tf_datablock(subnet, vpc_dir)
            self.assertEqual(sub_path.name, "subnet-11.tf.json")
            self.assertEqual(
                json.loads(sub_path.read_text(encoding="utf-8")),
                {
                    "data": {
                        "google_compute_subnetwork": {
                            "subnet_11": {"name": "my-subnet"}
                        }
                    }
                },
            )
            # delete_subnet removes both legacy .tf and .tf.json files.
            legacy_tf = vpc_dir / "subnet-11.tf"
            legacy_tf.write_text("# legacy\n", encoding="utf-8")
            with mock.patch.object(utils, "load_config", return_value=cfg):
                vpc_mod.delete_subnet(subnet)
            self.assertFalse(sub_path.exists())
            self.assertFalse(legacy_tf.exists())

            # Invalid inputs are rejected before writing .tf.json or creating vpc dir.
            clean_dir = base / "clean_tf"
            clean_dir.mkdir()
            bad_vpc = types.SimpleNamespace(
                id=5, cloud_id='bad"\nresource {}', cloud_provider="GCP"
            )
            with self.assertRaisesRegex(ValueError, r"VPC 5 invalid cloud_id"):
                vpc_mod.generate_vpc_tf_datablock(bad_vpc, clean_dir)
            self.assertFalse((clean_dir / "vpc.tf.json").exists())

            bad_subnet = types.SimpleNamespace(
                id=12, cloud_id="Bad_Subnet", cloud_provider="GCP", vpc=vpc
            )
            with self.assertRaisesRegex(ValueError, r"Subnet 12 invalid cloud_id"):
                vpc_mod.generate_subnet_tf_datablock(bad_subnet, clean_dir)
            self.assertFalse((clean_dir / "subnet-12.tf.json").exists())

            for bad_id, bad_region, bad_cloud_id, managed, err_re in (
                (6, 'us-central1"\n', "my-vpc", True, r"VPC 6 invalid region"),
                (7, "us-central1", "Bad_VPC", False, r"VPC 7 invalid cloud_id"),
            ):
                bad_create_vpc = types.SimpleNamespace(
                    id=bad_id,
                    cloud_id=bad_cloud_id,
                    cloud_provider="GCP",
                    cloud_region=bad_region,
                    cloud_zone=None,
                    is_managed=managed,
                    cloud_credential=vpc.cloud_credential,
                )
                with mock.patch.object(
                    utils, "load_config", return_value=cfg
                ), mock.patch.object(
                    utils, "get_state_namespace", return_value="20261231-abcd1234"
                ), mock.patch.object(utils, "run_terraform") as run_tf:
                    with self.assertRaisesRegex(ValueError, err_re):
                        vpc_mod.create_vpc(bad_create_vpc)
                self.assertFalse((base / "vpcs" / f"vpc_{bad_id}").exists())
                run_tf.assert_not_called()

    def test_workbench_tfvars_emits_json_and_validates(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            (base / "infrastructure_files" / "workbench_tf" / "google").mkdir(
                parents=True
            )
            wb_tmpl_dir = base / "infrastructure_files" / "gcs_bucket" / "workbench"
            wb_tmpl_dir.mkdir(parents=True)
            (wb_tmpl_dir / "startup_script_template.sh").write_text(
                "# template\n", encoding="utf-8"
            )
            cfg = {
                "baseDir": base,
                "server": {
                    "gcs_bucket": "ofe-bucket-1",
                    "terraform_state_bucket": "ofe-state-1",
                },
            }
            wb = types.SimpleNamespace(
                id=3,
                cloud_region="us-central1",
                cloud_zone="us-central1-a",
                subnet=types.SimpleNamespace(
                    cloud_id="wb-subnet",
                    vpc=types.SimpleNamespace(cloud_id="wb-vpc"),
                ),
                machine_type="n1-standard-4",
                boot_disk_type="PD_SSD",
                boot_disk_capacity="150",
                trusted_user=types.SimpleNamespace(
                    email="alice@example.com",
                    socialaccount_set=types.SimpleNamespace(first=lambda: None),
                ),
                attached_cluster=None,
                mount_points=types.SimpleNamespace(order_by=lambda _f: []),
                cloud_credential=types.SimpleNamespace(
                    detail=json.dumps({"project_id": "my-gcp-project"})
                ),
                cloud_state="nm",
                status="n",
                save=mock.Mock(),
            )
            with mock.patch.object(
                utils, "load_config", return_value=cfg
            ), mock.patch.object(
                utils, "get_state_namespace", return_value="20261231-abcd1234"
            ):
                wbi = workbenchinfo.WorkbenchInfo(wb)
                wbi.create_workbench_dir(wb.cloud_credential.detail)
                tf_dir = wbi.workbench_dir / "terraform" / wbi.cloud_dir

            tfvars = json.loads(
                (tf_dir / "terraform.tfvars.json").read_text(encoding="utf-8")
            )
            self.assertEqual(
                tfvars,
                {
                    "region": "us-central1",
                    "zone": "us-central1-a",
                    "project_name": "my-gcp-project",
                    "network_name": "wb-vpc",
                    "subnet_name": "wb-subnet",
                    "machine_type": "n1-standard-4",
                    "boot_disk_type": "PD_SSD",
                    "boot_disk_size_gb": 150,
                    "trusted_user": "alice@example.com",
                    "owner_id": ["alice@example.com"],
                    "wb_startup_script_name": "workbench/workbench_3_startup_script",
                    "wb_startup_script_bucket": "ofe-bucket-1",
                },
            )

            # Duplicate create on existing directory must not overwrite status.
            with mock.patch.object(utils, "load_config", return_value=cfg):
                with self.assertRaises(FileExistsError):
                    workbenchinfo.WorkbenchInfo(wb).create_workbench_dir(
                        wb.cloud_credential.detail
                    )
            self.assertEqual(wb.status, "n")
            wb.save.assert_not_called()

            # Already-materialized workbench must be rejected before touching disk/status.
            wb_live = types.SimpleNamespace(
                **{**wb.__dict__, "cloud_state": "m", "status": "r", "save": mock.Mock()}
            )
            with mock.patch.object(utils, "load_config", return_value=cfg):
                with self.assertRaises(RuntimeError):
                    workbenchinfo.WorkbenchInfo(wb_live).create_workbench_dir(
                        wb_live.cloud_credential.detail
                    )
            self.assertEqual(wb_live.status, "r")
            wb_live.save.assert_not_called()

            (tf_dir / "terraform.tfvars.json").unlink()
            wb.trusted_user = types.SimpleNamespace(
                email='bad"\n@x',
                socialaccount_set=types.SimpleNamespace(first=lambda: None),
            )
            with mock.patch.object(utils, "load_config", return_value=cfg):
                wbi = workbenchinfo.WorkbenchInfo(wb)
                with self.assertRaisesRegex(ValueError, r"invalid trusted_user"):
                    wbi.prepare_terraform_vars()
            self.assertFalse((tf_dir / "terraform.tfvars.json").exists())

            wb_bad = types.SimpleNamespace(
                **{**wb.__dict__, "id": 4, "status": "n", "save": mock.Mock()}
            )
            with mock.patch.object(utils, "load_config", return_value=cfg):
                wbi_bad = workbenchinfo.WorkbenchInfo(wb_bad)
                with self.assertRaisesRegex(ValueError, r"invalid trusted_user"):
                    wbi_bad.create_workbench_dir(wb_bad.cloud_credential.detail)
            self.assertFalse(wbi_bad.workbench_dir.exists())
            self.assertEqual(wb_bad.cloud_state, "nm")
            self.assertEqual(wb_bad.status, "e")
            wb_bad.save.assert_called_once_with(update_fields=["status"])

            # Missing subnet/VPC and invalid workbench mount points are rejected before mkdir.
            valid_user = types.SimpleNamespace(
                email="alice@example.com",
                socialaccount_set=types.SimpleNamespace(first=lambda: None),
            )
            for idx, (overrides, err_re) in enumerate(
                (
                    ({"subnet": None}, r"has no subnet or VPC configured"),
                    (
                        {"subnet": types.SimpleNamespace(cloud_id="wb-subnet", vpc=None)},
                        r"has no subnet or VPC configured",
                    ),
                    (
                        {
                            "mount_points": types.SimpleNamespace(
                                order_by=lambda _f: [
                                    types.SimpleNamespace(
                                        id=8,
                                        mount_path="/",
                                        export=types.SimpleNamespace(
                                            export_name="/vol1",
                                            filesystem=types.SimpleNamespace(
                                                hostname_or_ip="10.0.0.2"
                                            ),
                                        ),
                                    )
                                ]
                            )
                        },
                        r"mount 8 invalid mount_path",
                    ),
                    (
                        {
                            "mount_points": types.SimpleNamespace(
                                order_by=lambda _f: [
                                    types.SimpleNamespace(
                                        id=9,
                                        mount_path="/data/../etc",
                                        export=types.SimpleNamespace(
                                            export_name="/vol1",
                                            filesystem=types.SimpleNamespace(
                                                hostname_or_ip="10.0.0.2"
                                            ),
                                        ),
                                    )
                                ]
                            )
                        },
                        r"mount 9 invalid mount_path",
                    ),
                    (
                        {
                            "mount_points": types.SimpleNamespace(
                                order_by=lambda _f: [
                                    types.SimpleNamespace(
                                        id=10,
                                        mount_path="/data/shared",
                                        export=types.SimpleNamespace(
                                            export_name="../escape",
                                            filesystem=types.SimpleNamespace(
                                                hostname_or_ip="10.0.0.2"
                                            ),
                                        ),
                                    )
                                ]
                            )
                        },
                        r"mount 10 invalid export_name",
                    ),
                    (
                        {
                            "mount_points": types.SimpleNamespace(
                                order_by=lambda _f: [
                                    types.SimpleNamespace(
                                        id=11,
                                        mount_path="/data/shared",
                                        export=types.SimpleNamespace(
                                            export_name="/vol1",
                                            filesystem=types.SimpleNamespace(
                                                hostname_or_ip="bad host"
                                            ),
                                        ),
                                    )
                                ]
                            )
                        },
                        r"mount 11 invalid hostname_or_ip",
                    ),
                )
            ):
                wb_invalid = types.SimpleNamespace(
                    **{
                        **wb.__dict__,
                        "id": 20 + idx,
                        "trusted_user": valid_user,
                        "status": "n",
                        "save": mock.Mock(),
                        **overrides,
                    }
                )
                with mock.patch.object(utils, "load_config", return_value=cfg):
                    wbi_invalid = workbenchinfo.WorkbenchInfo(wb_invalid)
                    with self.assertRaisesRegex(ValueError, err_re):
                        wbi_invalid.create_workbench_dir(
                            wb_invalid.cloud_credential.detail
                        )
                self.assertFalse(wbi_invalid.workbench_dir.exists())
                self.assertEqual(wb_invalid.status, "e")

            # Post-mkdir failure cleans up partial directory and a later retry recovers status.
            wb_retry = types.SimpleNamespace(
                **{
                    **wb.__dict__,
                    "id": 5,
                    "trusted_user": types.SimpleNamespace(
                        email="alice@example.com",
                        socialaccount_set=types.SimpleNamespace(first=lambda: None),
                    ),
                    "status": "n",
                    "save": mock.Mock(),
                }
            )
            bad_cfg = {"baseDir": base, "server": {"gcs_bucket": "ofe-bucket-1"}}
            with mock.patch.object(
                utils, "load_config", return_value=bad_cfg
            ), mock.patch.object(
                utils, "get_state_namespace", return_value="20261231-abcd1234"
            ):
                wbi_retry = workbenchinfo.WorkbenchInfo(wb_retry)
                with self.assertRaises(RuntimeError):
                    wbi_retry.create_workbench_dir(wb_retry.cloud_credential.detail)
            self.assertFalse(wbi_retry.workbench_dir.exists())
            self.assertEqual(wb_retry.status, "e")

            with mock.patch.object(
                utils, "load_config", return_value=cfg
            ), mock.patch.object(
                utils, "get_state_namespace", return_value="20261231-abcd1234"
            ):
                workbenchinfo.WorkbenchInfo(wb_retry).create_workbench_dir(
                    wb_retry.cloud_credential.detail
                )
            self.assertEqual(wb_retry.status, "n")


if __name__ == "__main__":
    unittest.main()
