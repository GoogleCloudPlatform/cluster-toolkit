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
"""Checks that each rule in .semgrep/rules.yaml matches bad code only."""

import json
import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

RULES = Path(__file__).resolve().parents[2] / ".semgrep" / "rules.yaml"
OFE = "community/front-end/ofe/website/ghpcfe"

# rule id -> (file path, code that must match, code that must not match)
CASES = {
    "world-writable-permissions": (
        "a/setup.sh",
        ["chmod 777 /data", "chmod -R 0777 /data", "os.makedirs(p, 0o777)", "defaultMode: 0777"],
        ["chmod 755 /data", "chmod 1777 /data", "mount_options: allow_other,dir_mode=777"],
    ),
    "response-text-inserted-as-html": (
        "a/log.html",
        ["$('#log').append(xhr_{{logfile.id}}.responseText);", "$('#log').html(xhr.responseText);"],
        ["$('#log').text(xhr.responseText);", "$('#log').append(row);"],
    ),
    "ofe-view-without-access-mixin": (
        f"{OFE}/views/a.py",
        ["class A(generic.DetailView):\n    pass", "class A(\n    generic.ListView\n):\n    pass"],
        ["class A(LoginRequiredMixin, generic.DetailView):\n    pass"],
    ),
    "download-to-fixed-tmp-path": (
        "a/setup.sh",
        [
            'gcloud storage cp "gs://b/config" /tmp/config',
            "curl -fsSL https://x.dev/a -o /tmp/a.deb",
            "- get_url:\n    url: https://x.dev/a.deb\n    dest: /tmp/a.deb",
        ],
        ['gcloud storage cp "gs://b/config" "${tmpdir}/config"', "# curl https://x.dev/a -o /tmp/a"],
    ),
    "download-over-plain-http": (
        "a/setup.sh",
        ["curl -O http://example.com/a.tgz", "IP=$(curl ifconfig.me)"],
        [
            "curl -O https://example.com/a.tgz",
            'curl -H "Metadata-Flavor: Google" http://metadata.google.internal/x',
        ],
    ),
    "download-piped-to-shell": (
        "a/setup.sh",
        ["curl -fsSL https://x.dev/i.sh | bash", "wget -qO- https://x.dev/i.sh | sudo sh"],
        ["curl -fsSL https://x.dev/a.json | jq .", "curl https://x.dev/k | sha256sum"],
    ),
    "ofe-print-in-server-code": (f"{OFE}/a.py", ["print(state)"], ["logger.info('ok')"]),
    "ofe-access-token-in-python": (
        f"{OFE}/a.py",
        ['run(["gcloud", "auth", "print-access-token"])'],
        ['run(["gcloud", "auth", "list"])'],
    ),
    "subprocess-with-shell": (
        "a/run.py",
        ["import subprocess\nsubprocess.run(cmd, shell=True)"],
        ["import subprocess\nsubprocess.run(['ls', path])"],
    ),
    "go-binary-not-stripped": (
        "a/Dockerfile",
        ["RUN CGO_ENABLED=0 go build -o /app .", "RUN go build -ldflags=\"-X 'main.v=1'\" main.go"],
        [
            'RUN go build -ldflags="-s -w" -o /app .',
            'RUN go build \\\n  -ldflags="-s -w" \\\n  -o /app .',
            "# go build -o /app .",
        ],
    ),
}


@unittest.skipUnless(shutil.which("semgrep"), "semgrep is not installed")
class SemgrepRulesTest(unittest.TestCase):
    """Runs every example in a single scan and compares it with CASES."""

    def test_rules_match_only_bad_code(self):
        expected = set()
        with tempfile.TemporaryDirectory() as tmp:
            for rule, (path, bad, good) in CASES.items():
                for kind, snippets in (("bad", bad), ("good", good)):
                    for i, code in enumerate(snippets):
                        rel = Path(path)
                        rel = rel.parent / f"{rule}-{kind}-{i}" / rel.name
                        target = Path(tmp) / rel
                        target.parent.mkdir(parents=True, exist_ok=True)
                        target.write_text(code + "\n", encoding="utf-8")
                        if kind == "bad":
                            expected.add((rule, str(rel)))
            proc = subprocess.run(
                ["semgrep", "scan", "--config", str(RULES), "--json", "--no-git-ignore", "."],
                cwd=tmp,
                env={**os.environ, "SEMGREP_SEND_METRICS": "off"},
                capture_output=True,
                text=True,
                check=False,
            )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        output = json.loads(proc.stdout)
        self.assertEqual(output["errors"], [])
        # Only compare a rule with its own examples: rules may overlap.
        actual = {
            (r["check_id"].split(".")[-1], r["path"])
            for r in output["results"]
            if f"/{r['check_id'].split('.')[-1]}-" in f"/{r['path']}"
        }
        self.assertEqual(actual, expected)

    def test_every_rule_has_examples(self):
        ids = {
            line.split("id:", 1)[1].strip()
            for line in RULES.read_text(encoding="utf-8").splitlines()
            if line.startswith("- id:")
        }
        self.assertEqual(ids, set(CASES))


if __name__ == "__main__":
    unittest.main()
