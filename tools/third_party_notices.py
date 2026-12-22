#!/usr/bin/env python3
# Copyright 2026 "Google LLC"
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
"""Writes THIRD_PARTY_NOTICES.txt for gcluster binaries.

Lists the Go toolchain and every third-party Go module compiled into the given
binaries, with the full text of each one's license and notice files. The module
list comes from the build info Go records in each binary, so it matches what was
actually compiled for each platform. The license texts come from the Go module
cache: run it where the binaries were built, or anywhere `go mod download` can
fetch the modules.

Ship the output with every binary (release bundles and wheels), as Google's
license review policy requires
(https://opensource.google/documentation/reference/using/license-review).
tools/build_wheels.py checks that it lists every module in the binaries it
packages.

Usage:
  python3 tools/third_party_notices.py --out THIRD_PARTY_NOTICES.txt \\
      gcluster_linux_amd64 gcluster_linux_arm64 gcluster_darwin_amd64 gcluster_darwin_arm64
"""

import argparse
import json
import os
import re
import subprocess
import sys

import build_wheels

# Files at the top of a module that hold its license or notices, e.g. LICENSE,
# LICENSE.txt, LICENSE-APACHE, MIT-LICENSE, COPYING.md, COPYRIGHT, NOTICE(S), PATENTS.
_LICENSE_FILE_RE = re.compile(
    r"^((licen[cs]e|copying|copyright|notices?|patents|unlicense)|[a-z0-9]+[-_]licen[cs]e)"
    r"([._-].*)?$", re.I)
# Source files whose names happen to match, e.g. license.go.
_SOURCE_SUFFIXES = (".go", ".py", ".sh", ".json", ".yaml", ".yml", ".tmpl", ".s", ".c", ".h")

RULE = "=" * 80
THIN_RULE = "-" * 80

HEADER = """\
THIRD-PARTY SOFTWARE NOTICES FOR GCLUSTER

gcluster (Cluster Toolkit) is licensed under the Apache License 2.0; see the
LICENSE file. gcluster includes the third-party software listed below. The
license and notice files of each one follow the list. The source code of each
Go module, at the exact version included, can be downloaded from the Go module
mirror (proxy.golang.org) at the address shown for it.
"""


def proxy_zip_url(path, version):
    """Returns the address of a module's source zip on the Go module mirror.

    The mirror escapes upper-case letters as "!" plus the lower-case letter,
    e.g. github.com/Microsoft/go-winio -> github.com/!microsoft/go-winio.
    """
    def escape(s):
        return re.sub(r"[A-Z]", lambda m: "!" + m.group(0).lower(), s)
    return f"https://proxy.golang.org/{escape(path)}/@v/{escape(version)}.zip"


def license_files(module_dir):
    """Returns the names of the license and notice files at the top of a module."""
    names = []
    for name in os.listdir(module_dir):
        if (_LICENSE_FILE_RE.match(name) and not name.lower().endswith(_SOURCE_SUFFIXES)
                and os.path.isfile(os.path.join(module_dir, name))):
            names.append(name)
    return sorted(names)


def collect_deps(binaries):
    """Returns the Deps compiled into any of the binaries, sorted and deduplicated."""
    deps = set()
    for binary in binaries:
        deps.update(build_wheels.read_build_deps(binary))
    return sorted(deps, key=lambda d: tuple(f or "" for f in d))


def go_versions(binaries):
    return sorted({build_wheels.read_build_info(b)["go"] for b in binaries})


def _source_module(dep):
    """Returns the (path, version) whose code was compiled in for a Dep."""
    if dep.replace_path:
        # Go records a replacement by a local directory with version (devel).
        if not dep.replace_version or dep.replace_version == "(devel)":
            raise ValueError(f"{dep.path} is replaced by the local directory {dep.replace_path}; "
                             "release binaries must use published modules")
        return dep.replace_path, dep.replace_version
    return dep.path, dep.version


def _run_go(go, args, cwd, allow_nonzero=False):
    """Runs go and returns its output.

    allow_nonzero accepts a failed run that still printed output, for
    `go mod download -json`, which reports each module's error in its output.
    """
    proc = subprocess.run([go, *args], cwd=cwd, capture_output=True, text=True,
                          encoding="utf-8", errors="replace")  # go prints UTF-8
    if proc.returncode != 0 and not (allow_nonzero and proc.stdout):
        raise ValueError(f"{go} {' '.join(args[:3])} failed: {proc.stderr.strip()}")
    return proc.stdout


def module_dirs(modules, go, cwd):
    """Returns {(path, version): directory} for modules, using `go mod download`.

    The modules are usually in the module cache already, from building the
    binaries; otherwise go downloads them from GOPROXY.
    """
    out = _run_go(go, ["mod", "download", "-json", *[f"{p}@{v}" for p, v in modules]], cwd,
                  allow_nonzero=True)
    dirs, errors, failed = {}, [], set()
    decoder, pos = json.JSONDecoder(), 0
    while True:
        while pos < len(out) and out[pos].isspace():
            pos += 1
        if pos >= len(out):
            break
        info, pos = decoder.raw_decode(out, pos)
        if info.get("Error") or not info.get("Dir"):
            failed.add((info.get("Path"), info.get("Version")))
            errors.append(f"{info.get('Path')}@{info.get('Version')}: "
                          f"{info.get('Error') or 'no directory'}")
        else:
            dirs[(info["Path"], info["Version"])] = info["Dir"]
    # Modules go reported nothing for, if any.
    errors += [f"{p}@{v}: not reported by go mod download" for p, v in modules
               if (p, v) not in dirs and (p, v) not in failed]
    if errors:
        raise ValueError("cannot find these Go modules: " + "; ".join(errors))
    return dirs


def _read_text(path):
    with open(path, "rb") as f:
        text = f.read().decode("utf-8", "replace")
    return text.replace("\r\n", "\n").rstrip() + "\n"


def _section(lines, title_lines, files):
    """Appends one component: its title lines, then each file's text."""
    for name, text in files:
        lines += ["", RULE, *title_lines, f"File: {name}", THIN_RULE, "", text.rstrip()]


def render(versions, goroot_files, entries):
    """Returns the notices text.

    versions is the Go versions the binaries were built with; goroot_files and
    each entry's files are [(name, text)]; entries is [(Dep, source path,
    source version, files)].
    """
    lines = [HEADER.rstrip(), ""]
    lines.append(f"Go (standard library and runtime) {', '.join(versions)}")
    for dep, _, _, _ in entries:
        lines.append(f"{dep.path} {dep.version}")
    _section(lines, [f"Component: Go (standard library and runtime) {', '.join(versions)}",
                     "Source: https://go.dev/dl/"], goroot_files)
    for dep, path, version, files in entries:
        title = [f"Module: {dep.path} {dep.version}"]
        if dep.replace_path:  # even a replacement by the same path and version
            title.append(f"Replaced by: {path} {version}")
        title.append(f"Source: {proxy_zip_url(path, version)}")
        _section(lines, title, files)
    return "\n".join(lines) + "\n"


def notices(binaries, go="go", cwd=None, go_license=None):
    """Returns the notices text for the binaries.

    The Go license files come from the local Go install ($GOROOT); their text is
    the same for every Go release. go_license is the Go license file to use
    instead of $GOROOT/LICENSE, for Go installs that don't have one (some Linux
    distributions' packages).
    """
    if not binaries:
        raise ValueError("give at least one binary")
    if go_license and not os.path.isfile(go_license):
        raise ValueError(f"--go-license file not found: {go_license}")
    versions = go_versions(binaries)
    deps = collect_deps(binaries)
    sources = {dep: _source_module(dep) for dep in deps}
    dirs = module_dirs(sorted(set(sources.values())), go, cwd) if deps else {}

    entries, unlicensed = [], []
    for dep in deps:
        path, version = sources[dep]
        module_dir = dirs[(path, version)]
        names = license_files(module_dir)
        if not names:
            unlicensed.append(f"{path}@{version}")
        entries.append((dep, path, version,
                        [(n, _read_text(os.path.join(module_dir, n))) for n in names]))
    if unlicensed:
        raise ValueError("no license file found at the top of these modules; check their "
                         "licenses by hand before releasing: " + ", ".join(unlicensed))

    goroot = _run_go(go, ["env", "GOROOT"], cwd).strip()
    # An empty GOROOT would make the paths below relative to the current
    # directory, where the repository's own LICENSE is.
    if not goroot or not os.path.isabs(goroot) or not os.path.isdir(goroot):
        raise ValueError(f"go env GOROOT returned {goroot!r}, not a Go install directory")
    goroot_files = [(n, os.path.join(goroot, n)) for n in ("LICENSE", "PATENTS")]
    if go_license:
        goroot_files[0] = ("LICENSE", go_license)
    goroot_files = [(n, p) for n, p in goroot_files if os.path.isfile(p)]
    if not goroot_files or goroot_files[0][0] != "LICENSE":
        raise ValueError(f"no LICENSE file in GOROOT {goroot}; use a Go release from "
                         "go.dev/dl (or the golang container image), or pass --go-license")
    goroot_files = [(n, _read_text(p)) for n, p in goroot_files]
    return render(versions, goroot_files, entries)


def main(argv=None):
    ap = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("binaries", nargs="+", metavar="BINARY",
                    help="gcluster binaries to list the third-party software of")
    ap.add_argument("--out", required=True, help="file to write, e.g. THIRD_PARTY_NOTICES.txt")
    ap.add_argument("--go", default="go", help="go command (default: go)")
    ap.add_argument("--go-license", metavar="PATH",
                    help="Go's LICENSE file, if $GOROOT/LICENSE doesn't exist")
    ap.add_argument("--repo-root",
                    default=os.path.join(os.path.dirname(os.path.abspath(__file__)), ".."),
                    help="cluster-toolkit checkout the binaries were built from (go runs here)")
    args = ap.parse_args(argv)
    try:
        for binary in args.binaries:
            if not os.path.isfile(binary):
                raise ValueError(f"binary not found: {binary}")
        text = notices(args.binaries, args.go, args.repo_root, args.go_license)
        with open(args.out, "w", encoding="utf-8", newline="\n") as f:
            f.write(text)
    except (ValueError, OSError) as e:
        print(f"error: {e}", file=sys.stderr)
        return 1
    count = len(set(build_wheels.NOTICES_MODULE_RE.findall(text)))
    print(f"{args.out}: Go and {count} modules")
    return 0


if __name__ == "__main__":
    sys.exit(main())
