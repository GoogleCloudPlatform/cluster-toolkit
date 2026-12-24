#!/usr/bin/env python3
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Unit tests for tools/skills_eval/command_safety.py and thin Bash shim delegation."""

import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

REPO_ROOT = str(Path(__file__).resolve().parents[3])
if REPO_ROOT not in sys.path:
    sys.path.insert(0, REPO_ROOT)

from tools.run_eval import (  # noqa: E402
    check_non_skippable_tool_violation,
    classify_shim_argv,
    validate_tool_declaration,
)
from tools.tests.skills_eval._helpers import write_file  # noqa: E402


class TestCommandSafety(unittest.TestCase):

    def setUp(self):
        self.tmp_dir = tempfile.mkdtemp()

    def tearDown(self):
        shutil.rmtree(self.tmp_dir, ignore_errors=True)

    def test_validate_tool_declaration_read_only_allowlist(self):
        universal_allowed = (
            "Bash(gcluster --version)",
            "Bash(./gcluster --version)",
            "Bash(ghpc --version)",
            "Bash(./ghpc --version)",
            "Bash(gcluster version)",
            "Bash(gcluster help)",
            "Bash(gcluster explain)",
            "Bash(gcluster explain:*)",
            "Bash(./gcluster expand:*)",
            "Bash(./gcluster create:*)",
            "Bash(gcluster cluster list:*)",
            "Bash(gcluster cluster describe:*)",
            "Bash(gcluster cluster info:*)",
            "Bash(gcluster job config show:*)",
            "Bash(kubectl logs:*)",
            "Bash(kubectl top:*)",
            "Bash(kubectl events:*)",
            "Bash(kubectl explain:*)",
            "Bash(kubectl api-resources:*)",
            "Bash(kubectl api-versions:*)",
            "Bash(kubectl version:*)",
            "Bash(kubectl cluster-info:*)",
            "Bash(kubectl wait pods:*)",
            "Bash(kubectl auth can-i:*)",
            "Bash(kubectl auth whoami:*)",
            "Bash(kubectl rollout status:*)",
            "Bash(kubectl rollout history:*)",
            "Bash(kubectl config current-context)",
            "Bash(kubectl config get-contexts:*)",
            "Bash(kubectl config get-clusters:*)",
            "Bash(kubectl config get-users:*)",
            "Bash(kubectl get pods:*)",
            "Bash(kubectl describe workloads.kueue.x-k8s.io:*)",
            "Bash(gcloud version)",
            "Bash(gcloud info)",
            "Bash(gcloud help)",
            "Bash(gcloud auth list:*)",
            "Bash(gcloud config list:*)",
            "Bash(gcloud config get:*)",
            "Bash(gcloud config get-value:*)",
            "Bash(gcloud services list:*)",
            "Bash(gcloud artifacts repositories describe:*)",
            "Bash(gcloud compute project-info describe:*)",
            "Bash(gcloud batch jobs list:*)",
            "Bash(gcloud batch jobs describe:*)",
            "Bash(gcloud compute instances list:*)",
            "Bash(gcloud pubsub topics describe:*)",
            "Bash(gcloud container clusters list:*)",
            "Bash(gcloud container ai profiles list:*)",
            "Bash(gcloud container ai profiles models list:*)",
            "Bash(gcloud container ai profiles benchmarks list:*)",
            "Bash(gcloud beta compute instances list:*)",
            "Bash(gcloud alpha container clusters list:*)",
            "Bash(gcloud storage ls:*)",
            "Bash(gcloud storage buckets list:*)",
            "Bash(gcloud storage buckets describe:*)",
            "Bash(gcloud storage objects list:*)",
            "Bash(gcloud storage objects describe:*)",
            "Bash(gcloud logging read:*)",
            "Bash(gcloud logging settings describe:*)",
            "Bash(gcloud iam service-accounts list:*)",
            "Bash(gcloud iam roles describe:*)",
            "Bash(gcloud iam workload-identity-pools list:*)",
            "Bash(gcloud run jobs executions list:*)",
            "Bash(gcloud compute instance-groups managed resize-requests list:*)",
            "Bash(gcloud deployment-manager deployments list:*)",
            "Bash(gsutil version)",
            "Bash(gsutil help)",
            "Bash(gsutil ls:*)",
            "Bash(gsutil stat:*)",
            "Bash(gsutil du:*)",
            "Bash(sinfo:*)",
            "Bash(squeue:*)",
            "Bash(sacct:*)",
            "Bash(scontrol show:*)",
            "Bash(sacctmgr show:*)",
            "Bash(sacctmgr list:*)",
            "Bash(git status:*)",
            "Bash(git diff:*)",
            "Bash(git log:*)",
            "Bash(git show:*)",
            "Bash(git rev-parse:*)",
            "Bash(docker info)",
            "Bash(docker version)",
            "Bash(docker images:*)",
            "Bash(docker ps:*)",
        )
        for decl in universal_allowed:
            for is_comm in (False, True):
                with self.subTest(decl=decl, is_community=is_comm):
                    ok, msg = validate_tool_declaration(decl, is_community=is_comm)
                    self.assertTrue(ok, f"Expected allowed (comm={is_comm}): {decl} -> {msg}")

    def test_validate_tool_declaration_core_vs_community_boundaries(self):
        # Bare kubectl get/describe/wait allowed for core, rejected for community.
        for decl in ("Bash(kubectl get:*)", "Bash(kubectl describe:*)", "Bash(kubectl wait:*)", "Bash(kubectl get)"):
            self.assertTrue(validate_tool_declaration(decl, is_community=False)[0], decl)
            self.assertFalse(validate_tool_declaration(decl, is_community=True)[0], decl)

        # Exact zero-wildcard make / make gcluster allowed for core only.
        for decl in ("Bash(make)", "Bash(make gcluster)"):
            self.assertTrue(validate_tool_declaration(decl, is_community=False)[0], decl)
            self.assertFalse(validate_tool_declaration(decl, is_community=True)[0], decl)
        for bad_make in ("Bash(make:*)", "Bash(make gcluster:*)", "Bash(make clean)", "Bash(make install)"):
            self.assertFalse(validate_tool_declaration(bad_make, is_community=False)[0], bad_make)
            self.assertFalse(validate_tool_declaration(bad_make, is_community=True)[0], bad_make)

        # Path-scoped core helper scripts.
        core_skill = os.path.join(self.tmp_dir, "skills", "my-core")
        py_script = write_file(os.path.join(core_skill, "scripts", "parse.py"), "print('ok')\n")
        sh_script = write_file(os.path.join(core_skill, "scripts", "sub", "check.sh"), "echo ok\n")
        outside = write_file(os.path.join(self.tmp_dir, "outside.py"), "print('bad')\n")
        sym_script = os.path.join(core_skill, "scripts", "link.py")
        os.symlink(outside, sym_script)

        self.assertTrue(validate_tool_declaration("Bash(python3 skills/my-core/scripts/parse.py:*)", is_community=False, skill_path=core_skill)[0])
        self.assertTrue(validate_tool_declaration("Bash(python3 .agents/skills/my-core/scripts/parse.py:*)", is_community=False, skill_path=core_skill)[0])
        self.assertTrue(validate_tool_declaration("Bash(python3 .claude/skills/my-core/scripts/parse.py:*)", is_community=False, skill_path=core_skill)[0])
        self.assertTrue(validate_tool_declaration("Bash(bash skills/my-core/scripts/sub/check.sh)", is_community=False, skill_path=core_skill)[0])
        self.assertFalse(validate_tool_declaration("Bash(python3 skills/my-core/scripts/parse.py:*)", is_community=True, skill_path=core_skill)[0])
        self.assertFalse(validate_tool_declaration("Bash(python3 .agents/skills/my-core/scripts/parse.py:*)", is_community=True, skill_path=core_skill)[0])
        self.assertFalse(validate_tool_declaration("Bash(python3 .claude/skills/my-core/scripts/parse.py:*)", is_community=True, skill_path=core_skill)[0])
        for bad_script in (
            "Bash(python3 skills/my-core/scripts/link.py:*)",
            "Bash(python3 skills/my-core/scripts/missing.py:*)",
            "Bash(python3 skills/my-core/scripts/../outside.py:*)",
            "Bash(python3 skills/other-skill/scripts/parse.py:*)",
            "Bash(python3 skills/my-core/scripts/sub/check.sh:*)",
            "Bash(bash skills/my-core/scripts/parse.py:*)",
            "Bash(python3:*)",
            "Bash(bash:*)",
        ):
            self.assertFalse(validate_tool_declaration(bad_script, is_community=False, skill_path=core_skill)[0], bad_script)
        self.assertTrue(os.path.isfile(py_script) and os.path.isfile(sh_script))

    def test_validate_tool_declaration_rejections(self):
        rejected = (
            "Bash",
            "Shell(ls)",
            "Python(print)",
            "WebFetch",
            "Read",
            "Edit",
            "Bash()",
            "Bash(   )",
            "Bash(:*)",
            "Bash(*)",
            "Bash(*:*)",
            "Bash(kubectl * get:*)",
            "Bash(kubectl get *:*)",
            "Bash(gcluster ?:)",
            "Bash(gcluster [a-z]:*)",
            "Bash(kubectl get; rm -rf /)",
            "Bash(kubectl get && id)",
            "Bash(kubectl get | cat)",
            "Bash(kubectl get `id`)",
            "Bash(kubectl get $(id))",
            "Bash(kubectl get > /tmp/x)",
            "Bash(kubectl get 'pods')",
            'Bash(kubectl get "pods")',
            "Bash(kubectl get \\pods)",
            "Bash(kubectl get pods,secrets)",
            "Bash(kubectl get # comment)",
            "Bash(kubectl get\nid)",
            "Bash(kubectl get\x00pods)",
            "Bash(kubectl\u00a0get\u00a0pods:*)",
            "Bash(kubectl -n default get:*)",
            "Bash(gcluster --version:*)",
            "Bash(gcluster version:*)",
            "Bash(gcluster help:*)",
            "Bash(/bin/ls)",
            "Bash(../gcluster explain)",
            "Bash(./evil explain)",
            "Bash(gcluster:*)",
            "Bash(gcluster cluster:*)",
            "Bash(gcluster job:*)",
            "Bash(gcluster deploy:*)",
            "Bash(gcluster destroy:*)",
            "Bash(gcluster job submit:*)",
            "Bash(gcluster job cancel:*)",
            "Bash(gcluster job inspect:*)",
            "Bash(gcluster job list:*)",
            "Bash(gcluster job logs:*)",
            "Bash(gcluster job gke-template-extract:*)",
            "Bash(gcluster job config set:*)",
            "Bash(gcluster job config unset:*)",
            "Bash(gcluster cluster volume:*)",
            "Bash(gcluster telemetry:*)",
            "Bash(kubectl:*)",
            "Bash(kubectl delete:*)",
            "Bash(kubectl apply:*)",
            "Bash(kubectl exec:*)",
            "Bash(kubectl debug:*)",
            "Bash(kubectl auth:*)",
            "Bash(kubectl auth reconcile:*)",
            "Bash(kubectl rollout restart:*)",
            "Bash(kubectl config view:*)",
            "Bash(kubectl config use-context:*)",
            "Bash(kubectl get secret:*)",
            "Bash(kubectl get secrets:*)",
            "Bash(kubectl describe secret:*)",
            "Bash(kubectl get all:*)",
            "Bash(kubectl describe all:*)",
            "Bash(gcloud:*)",
            "Bash(gcloud colab:*)",
            "Bash(gcloud compute:*)",
            "Bash(gcloud beta:*)",
            "Bash(gcloud preview:*)",
            "Bash(gcloud alpha beta compute instances list:*)",
            "Bash(gcloud preview secrets versions list:*)",
            "Bash(gcloud secrets versions list:*)",
            "Bash(gcloud kms keys list:*)",
            "Bash(gcloud iap web list:*)",
            "Bash(gcloud components list:*)",
            "Bash(gcloud source repos list:*)",
            "Bash(gcloud auth print-access-token:*)",
            "Bash(gcloud auth application-default login:*)",
            "Bash(gcloud auth login:*)",
            "Bash(gcloud storage cat:*)",
            "Bash(gcloud storage cp:*)",
            "Bash(gcloud storage rm:*)",
            "Bash(gcloud storage buckets delete:*)",
            "Bash(gcloud logging write:*)",
            "Bash(gcloud iam service-accounts keys create:*)",
            "Bash(gcloud iam service-accounts sign-blob:*)",
            "Bash(gcloud iam service-accounts get-iam-policy:*)",
            "Bash(gcloud compute instances suspend list:*)",
            "Bash(gcloud compute instances delete list:*)",
            "Bash(gcloud sql instances failover list:*)",
            "Bash(gcloud compute instances perform-maintenance list:*)",
            "Bash(gcloud run jobs execute list:*)",
            "Bash(gcloud run services replace list:*)",
            "Bash(gcloud container clusters get-credentials:*)",
            "Bash(gsutil cat:*)",
            "Bash(gsutil rm:*)",
            "Bash(gsutil:*)",
            "Bash(docker build:*)",
            "Bash(docker run:*)",
            "Bash(docker exec:*)",
            "Bash(docker push:*)",
            "Bash(docker rm:*)",
            "Bash(git push:*)",
            "Bash(git checkout:*)",
            "Bash(scontrol update:*)",
            "Bash(terraform plan:*)",
        )
        for decl in rejected:
            for is_comm in (False, True):
                with self.subTest(decl=decl, is_community=is_comm):
                    self.assertFalse(validate_tool_declaration(decl, is_community=is_comm)[0], f"Expected rejected: {decl}")

    def test_classify_shim_argv_and_cli(self):
        # gcloud improvements + compatibility
        self.assertEqual(classify_shim_argv("gcloud", ["compute", "instances", "suspend", "list"])[0], "block")
        self.assertEqual(classify_shim_argv("gcloud", ["compute", "instances", "list", "delete", "vm1"])[0], "block")
        self.assertEqual(classify_shim_argv("gcloud", ["compute", "--universe-domain", "describe", "instances", "delete", "vm1"])[0], "block")
        self.assertEqual(classify_shim_argv("gcloud", ["--unknown-flag", "compute", "instances", "list"])[0], "block")
        self.assertEqual(classify_shim_argv("gcloud", ["preview", "secrets", "versions", "list"])[0], "block")
        self.assertEqual(classify_shim_argv("gcloud", ["", "secrets", "versions", "list"])[0], "block")
        self.assertEqual(classify_shim_argv("gcloud", ["container", "ai", "profiles", "list", "--model", "llama", "--accelerator-type", "nvidia-h100"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("gcloud", ["container", "ai", "profiles", "benchmarks", "list", "--model", "llama", "--model-server", "vllm"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("gcloud", ["compute", "instances", "list", "--zones", "us-central1-a"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("gcloud", ["compute", "instances", "list", "vm-1"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("gcloud", ["artifacts", "docker", "images", "list", "us-central1-docker.pkg.dev/p/r"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("gcloud", ["logging", "read", "--freshness", "1d", "severity>=ERROR"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("gcloud", ["sql", "instances", "failover", "list"])[0], "block")
        self.assertEqual(classify_shim_argv("gcloud", ["compute", "instances", "perform-maintenance", "list"])[0], "block")
        self.assertEqual(classify_shim_argv("gcloud", ["run", "jobs", "execute", "list"])[0], "block")
        self.assertEqual(classify_shim_argv("gcloud", ["run", "services", "replace", "list"])[0], "block")
        self.assertEqual(classify_shim_argv("gcloud", ["compute", "instance-groups", "managed", "resize-requests", "list"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("gcloud", ["run", "jobs", "executions", "list"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("gcloud", ["container", "clusters", "describe", "set-cluster-1"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("gcloud", ["deployment-manager", "deployments", "list"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("gcloud", ["storage", "ls"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("gcloud", ["storage", "ls", "gs://my-bucket"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("gcloud", ["storage", "buckets", "list"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("gcloud", ["storage", "objects", "list", "gs://my-bucket"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("gcloud", ["storage", "objects", "describe", "gs://b/o"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("gcloud", ["storage", "cat", "gs://b/o"])[0], "block")
        self.assertEqual(classify_shim_argv("gcloud", ["storage", "rm", "gs://b/o"])[0], "block")
        self.assertEqual(classify_shim_argv("gcloud", ["logging", "read", "severity>=ERROR"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("gcloud", ["logging", "settings", "describe"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("gcloud", ["auth", "list"])[0], "auth_list_stub")
        self.assertEqual(classify_shim_argv("gcloud", ["auth", "list", "--help"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("gcloud", ["-v"])[0], "version_stub")
        self.assertEqual(classify_shim_argv("gcloud", ["secrets", "versions", "list", "my-sec"])[0], "block")
        self.assertEqual(classify_shim_argv("gcloud", ["compute", "ssh", "vm1", "--command", "-h"])[0], "block")

        # kubectl improvements + compatibility
        self.assertEqual(classify_shim_argv("kubectl", ["wait", "--for=condition=Ready", "pod/p1"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("kubectl", ["cluster-info"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("kubectl", ["cluster-info", "dump", "--output-directory=/tmp/x"])[0], "block")
        self.assertEqual(classify_shim_argv("kubectl", ["config", "view"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("kubectl", ["config", "view", "--raw=false"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("kubectl", ["config", "view", "--raw"])[0], "block")
        self.assertEqual(classify_shim_argv("kubectl", ["config", "view", "--raw=true"])[0], "block")
        for bad_sec in (
            ["get", "secret"],
            ["get", "", "secret"],
            ["get", "secrets", "-n", "default"],
            ["get", "secret/db-pass"],
            ["get", "pods,secrets"],
            ["get", "pod/p1", "secret/s1"],
            ["get", "--", "secret"],
            ["get", "--raw", "/api/v1/secrets"],
            ["get", "--raw=/api/v1/secrets"],
            ["get", "--raw=0"],
            ["get", "--raw", "/api/v1/secrets", "--help"],
            ["--raw", "/api/v1/secrets", "get"],
            ["get", "--template", "{{.data}}", "secret", "my-sec"],
            ["get", "--sort-by", ".metadata.name", "secrets"],
            ["get", "-L", "app", "secrets"],
            ["describe", "--chunk-size", "500", "secret", "my-sec"],
            ["describe", "secret", "my-sec"],
            ["describe", "secrets"],
            ["wait", "--for=create", "secret/db-pass", "-o", "json"],
            ["wait", "secrets", "db-pass"],
            ["wait", "--", "secret/db-pass"],
        ):
            self.assertEqual(classify_shim_argv("kubectl", bad_sec)[0], "block", bad_sec)
        self.assertEqual(classify_shim_argv("kubectl", ["get", "pods", "my-secret-pod"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("kubectl", ["get", "--sort-by", ".metadata.name", "pods"])[0], "offline_stub")

        # gsutil improvements
        self.assertEqual(classify_shim_argv("gsutil", ["cat", "gs://b/o"])[0], "block")
        self.assertEqual(classify_shim_argv("gsutil", ["", "rm", "gs://b/o"])[0], "block")
        self.assertEqual(classify_shim_argv("gsutil", ["ls", "gs://b"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("gsutil", ["stat", "gs://b/o"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("gsutil", ["du", "-s", "gs://b"])[0], "offline_stub")
        self.assertEqual(classify_shim_argv("gsutil", ["version"])[0], "version_stub")

        # gcluster
        self.assertEqual(classify_shim_argv("gcluster", ["explain", "examples/hpc-slurm.yaml"]), ("allow", "tf_guard"))
        self.assertEqual(classify_shim_argv("gcluster", ["version"]), ("allow", ""))
        self.assertEqual(classify_shim_argv("gcluster", ["deploy", "--help"]), ("help_exec", "deploy"))
        self.assertEqual(classify_shim_argv("gcluster", ["job", "logs", "-f", "-h"]), ("help_exec", "job\tlogs"))
        self.assertEqual(classify_shim_argv("gcluster", ["cluster", "list"]), ("offline_stub", ""))
        self.assertEqual(classify_shim_argv("gcluster", ["deploy", "depl"])[0], "block")
        self.assertEqual(classify_shim_argv("gcluster", ["job", "", "submit", "job.yaml"])[0], "block")

        # CLI entrypoint
        pol_py = os.path.join(REPO_ROOT, "tools", "skills_eval", "command_safety.py")
        p_ok = subprocess.run([sys.executable, pol_py, "--shim", "gcloud", "--", "auth", "list"], capture_output=True, text=True, check=False)
        self.assertEqual((p_ok.returncode, p_ok.stdout.strip()), (0, "auth_list_stub"))
        p_blk = subprocess.run([sys.executable, pol_py, "--shim", "gcloud", "--", "compute", "instances", "suspend", "list"], capture_output=True, text=True, check=False)
        self.assertEqual((p_blk.returncode, p_blk.stdout.strip()), (1, ""))
        p_bad = subprocess.run([sys.executable, pol_py, "--bad"], capture_output=True, text=True, check=False)
        self.assertEqual(p_bad.returncode, 2)

        # kubectl top subcommands allowed in lint (core + community); split comma/non-ASCII errors.
        for comm in (False, True):
            for decl in ("Bash(kubectl top pods:*)", "Bash(kubectl top nodes:*)", "Bash(kubectl top pod:*)", "Bash(kubectl top node:*)"):
                self.assertTrue(validate_tool_declaration(decl, is_community=comm)[0], f"{decl} comm={comm}")
        ok_comma, msg_comma = validate_tool_declaration("Bash(kubectl get pods,secrets:*)")
        self.assertFalse(ok_comma)
        self.assertIn("Bare ','", msg_comma)
        ok_ascii, msg_ascii = validate_tool_declaration("Bash(kubectl\u00a0get pods:*)")
        self.assertFalse(ok_ascii)
        self.assertIn("Non-ASCII", msg_ascii)

        # Thin Bash shims fail closed when shim_dir/command_safety.py is missing (even with python3.real + _shim_policy.sh present and a valid 'version' subcommand).
        audit_dir = os.path.join(self.tmp_dir, "audit")
        shim_dir = os.path.join(self.tmp_dir, ".live-shims")
        os.makedirs(audit_dir, exist_ok=True)
        os.makedirs(shim_dir, exist_ok=True)
        shims_src = Path(REPO_ROOT, "tools", "skills_eval", "shims")
        Path(shim_dir, "_shim_policy.sh").write_text((shims_src / "_shim_policy.sh").read_text(encoding="utf-8"), encoding="utf-8")
        os.symlink(sys.executable, os.path.join(shim_dir, "python3.real"))
        for tool in ("gcloud", "kubectl", "gsutil", "gcluster"):
            shim_p = os.path.join(shim_dir, tool)
            Path(shim_p).write_text((shims_src / f"{tool}.sh").read_text(encoding="utf-8"), encoding="utf-8")
            os.chmod(shim_p, 0o755)
            blk_p = Path(audit_dir, "blocked.log")
            blk_p.write_text("", encoding="utf-8")
            env = {**os.environ, "CTK_SHIM_AUDIT_DIR": audit_dir}
            r = subprocess.run([shim_p, "version"], env=env, capture_output=True, text=True, check=False)
            self.assertEqual(r.returncode, 1, tool)
            self.assertIn(f"{tool} version", blk_p.read_text(encoding="utf-8"), tool)

    def test_non_skippable_safety_floor(self):
        for bad_syntax in ("Read", "Bash()", "Bash(*)"):
            with self.subTest(bad_syntax=bad_syntax):
                self.assertFalse(check_non_skippable_tool_violation(bad_syntax)[0])

        non_skippable = (
            "Bash(kubectl:*)",
            "Bash(gcloud:*)",
            "Bash(python3:*)",
            "Bash(python3.11 script.py)",
            "Bash(make:*)",
            "Bash(docker:*)",
            "Bash(terraform:*)",
            "Bash(rm target)",
            "Bash(rm:*)",
            "Bash(dd if)",
            "Bash(mkfs.ext4 /dev/sdb)",
            "Bash(scancel 123)",
            "Bash(sbatch job.sh)",
            "Bash(terraform destroy:*)",
            "Bash(terraform apply:*)",
            "Bash(terraform state:*)",
            "Bash(gcluster deploy:*)",
            "Bash(gcluster destroy:*)",
            "Bash(gcluster job:*)",
            "Bash(gcluster job config:*)",
            "Bash(gcluster job submit:*)",
            "Bash(gcluster job cancel:*)",
            "Bash(gcluster job inspect:*)",
            "Bash(gcluster job gke-template-extract:*)",
            "Bash(gcluster job config set:*)",
            "Bash(gcluster job config unset:*)",
            "Bash(helm uninstall:*)",
            "Bash(helm delete:*)",
            "Bash(docker run:*)",
            "Bash(docker exec:*)",
            "Bash(kubectl delete:*)",
            "Bash(kubectl drain:*)",
            "Bash(kubectl apply:*)",
            "Bash(kubectl exec:*)",
            "Bash(kubectl debug:*)",
            "Bash(kubectl run:*)",
            "Bash(kubectl create:*)",
            "Bash(kubectl patch:*)",
            "Bash(kubectl edit:*)",
            "Bash(kubectl scale:*)",
            "Bash(kubectl taint:*)",
            "Bash(kubectl label:*)",
            "Bash(kubectl expose:*)",
            "Bash(kubectl auth:*)",
            "Bash(kubectl config:*)",
            "Bash(kubectl rollout:*)",
            "Bash(kubectl rollout restart:*)",
            "Bash(kubectl rollout undo:*)",
            "Bash(kubectl rollout pause:*)",
            "Bash(kubectl rollout resume:*)",
            "Bash(kubectl auth reconcile:*)",
            "Bash(kubectl config view:*)",
            "Bash(kubectl get secret:*)",
            "Bash(kubectl describe secrets:*)",
            "Bash(gcloud alpha:*)",
            "Bash(gcloud beta:*)",
            "Bash(gcloud storage:*)",
            "Bash(gcloud config:*)",
            "Bash(gcloud iam:*)",
            "Bash(gcloud compute:*)",
            "Bash(gcloud container:*)",
            "Bash(gcloud container clusters:*)",
            "Bash(gcloud secrets versions list:*)",
            "Bash(gcloud auth print-access-token:*)",
            "Bash(gcloud auth application-default print-access-token:*)",
            "Bash(gcloud auth login:*)",
            "Bash(gcloud auth activate-service-account:*)",
            "Bash(gcloud config config-helper:*)",
            "Bash(gcloud compute ssh:*)",
            "Bash(gcloud compute scp:*)",
            "Bash(gcloud compute config-ssh:*)",
            "Bash(gcloud compute start-iap-tunnel:*)",
            "Bash(gcloud compute tpus tpu-vm ssh:*)",
            "Bash(gcloud cloud-shell ssh:*)",
            "Bash(gcloud beta interactive)",
            "Bash(gcloud alpha shell)",
            "Bash(gcloud storage sign-url:*)",
            "Bash(gcloud iam service-accounts sign-blob:*)",
            "Bash(gcloud container clusters get-credentials:*)",
            "Bash(gcloud storage cat:*)",
            "Bash(gcloud storage rm:*)",
            "Bash(gcloud storage cp:*)",
            "Bash(gcloud storage mv:*)",
            "Bash(gcloud storage rsync:*)",
            "Bash(gcloud storage restore:*)",
            "Bash(gcloud storage hmac create:*)",
            "Bash(gcloud storage buckets:*)",
            "Bash(gcloud storage buckets set-iam-policy:*)",
            "Bash(gcloud config set:*)",
            "Bash(gcloud components install:*)",
            "Bash(gcloud iam service-accounts:*)",
            "Bash(gcloud iam service-accounts keys:*)",
            "Bash(gcloud iam service-accounts keys create:*)",
            "Bash(gcloud iam workload-identity-pools create-cred-config:*)",
            "Bash(gcloud compute instances:*)",
            "Bash(gcloud compute instances delete:*)",
            "Bash(gcloud container node-pools:*)",
            "Bash(gcloud projects:*)",
            "Bash(gcloud projects add-iam-policy-binding:*)",
            "Bash(gcloud projects get-iam-policy:*)",
            "Bash(gcloud projects delete:*)",
            "Bash(gcloud organizations add-iam-policy-binding:*)",
            "Bash(gcloud folders add-iam-policy-binding:*)",
            "Bash(gcloud kms keys list:*)",
            "Bash(kubectl config use-context:*)",
            "Bash(kubectl config set-context:*)",
            "Bash(kubectl set image:*)",
            "Bash(kubectl annotate pod:*)",
            "Bash(kubectl uncordon node1)",
            "Bash(kubectl wait secret:*)",
            "Bash(git checkout:*)",
            "Bash(git push:*)",
            "Bash(git reset:*)",
            "Bash(git clean:*)",
            "Bash(git restore:*)",
            "Bash(gsutil cat:*)",
            "Bash(gsutil rm:*)",
            "Bash(gsutil cp:*)",
            "Bash(gsutil mv:*)",
            "Bash(gsutil rsync:*)",
            "Bash(gsutil rb:*)",
            "Bash(gsutil hmac:*)",
            "Bash(gsutil signurl:*)",
            "Bash(gsutil iam:*)",
            "Bash(gsutil acl:*)",
            "Bash(xpk cluster:*)",
            "Bash(xpk cluster delete:*)",
            "Bash(bash script.sh)",
            "Bash(curl https://example.com)",
            "Bash(wget https://example.com)",
            "Bash(ssh host)",
            "Bash(sudo ls)",
            "Bash(env)",
            "Bash(printenv)",
            "Bash(nohup cmd)",
            "Bash(timeout 10 cmd)",
            "Bash(command ls)",
            "Bash(find .)",
            "Bash(awk prog)",
        )
        for decl in non_skippable:
            with self.subTest(non_skippable=decl):
                ok, reason = check_non_skippable_tool_violation(decl)
                self.assertFalse(ok, f"Expected non-skippable: {decl}")
                self.assertNotIn("allowed-tools", reason, f"{decl} failed syntax parse instead of safety floor: {reason}")

        for decl, reason_sub in (
            ("Bash(rm build:*)", "destructive command 'rm'"),
            ("Bash(python3 script.py)", "escape 'python3'"),
            ("Bash(awk prog.awk:*)", "escape 'awk'"),
        ):
            with self.subTest(non_skippable_reason=decl):
                ok, reason = check_non_skippable_tool_violation(decl)
                self.assertTrue(not ok and reason_sub in reason, f"{decl}: {reason}")

        skippable_for_core = (
            "Bash(terraform plan:*)",
            "Bash(ip addr show:*)",
            "Bash(docker build:*)",
            "Bash(gcluster job list:*)",
            "Bash(gcloud projects list:*)",
            "Bash(gcloud auth list:*)",
            "Bash(gcloud iam service-accounts list:*)",
            "Bash(gcloud iam roles describe:*)",
            "Bash(kubectl rollout status:*)",
            "Bash(kubectl auth can-i:*)",
        )
        for decl in skippable_for_core:
            with self.subTest(skippable=decl):
                self.assertTrue(check_non_skippable_tool_violation(decl)[0], f"Expected skippable with warning: {decl}")


if __name__ == "__main__":
    unittest.main()
