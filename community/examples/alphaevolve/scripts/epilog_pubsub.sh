#!/bin/bash
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
# epilog_pubsub.sh
# Slurm compute-node epilog that publishes AlphaEvolve evaluator completion
# events to Cloud Pub/Sub using the GCE metadata server token and Python stdlib.
# Always exits 0 on transient publish errors so Slurm does not drain nodes; the
# controller's 60s REST watchdog recovers any missed event from exit_status.txt.

set -euo pipefail
export PATH="/usr/local/bin:/usr/bin:/bin:${PATH:-}"

EPILOG_ENV_FILE="/etc/alphaevolve/slurm_epilog.env"

# 1. Nodeset guard: only per-experiment evaluator nodesets write slurm_epilog.env.
if [[ ! -f "${EPILOG_ENV_FILE}" || -L "${EPILOG_ENV_FILE}" ]]; then
	exit 0
fi

# 2. Multi-node guard: run only on the first allocated compute node.
if [[ -n "${SLURM_JOB_NODELIST:-}" ]] && command -v scontrol >/dev/null 2>&1; then
	FIRST_NODE="$(scontrol show hostnames "${SLURM_JOB_NODELIST}" 2>/dev/null | head -n 1 || true)"
	if [[ -n "${FIRST_NODE}" && "$(hostname -s)" != "${FIRST_NODE}" ]]; then
		exit 0
	fi
fi

# 3. Resolve job name (Slurm compute-node Epilog omits SLURM_JOB_NAME in many configs)
#    and enforce strict allowlist (prevents path traversal inside root epilog).
SLURM_NUMERIC_JOB_ID="${SLURM_JOB_ID:-}"
JOB_NAME="${SLURM_JOB_NAME:-}"
if [[ -z "${JOB_NAME}" && "${SLURM_NUMERIC_JOB_ID}" =~ ^[0-9]+(_[0-9]+)?$ ]] && command -v scontrol >/dev/null 2>&1; then
	JOB_NAME="$(timeout 5s scontrol show job "${SLURM_NUMERIC_JOB_ID}" -o 2>/dev/null | awk '{for (i = 1; i <= NF; i++) if ($i ~ /^JobName=/) {sub(/^JobName=/, "", $i); print $i; exit}}' || true)"
fi
if [[ ! "${JOB_NAME}" =~ ^[a-zA-Z0-9._-]+$ || "${JOB_NAME}" == "." || "${JOB_NAME}" == ".." ]]; then
	exit 0
fi

SLURM_USER="${SLURM_JOB_USER:-}"

timeout -k 3s 45s /usr/bin/python3 - "${EPILOG_ENV_FILE}" "${JOB_NAME}" "${SLURM_NUMERIC_JOB_ID}" "${SLURM_USER}" <<'PYEOF' || true
import base64
from datetime import datetime, timezone
import errno
import json
import os
from pathlib import Path
import re
import stat
import sys
import syslog
import time
import urllib.error
import urllib.request

SAFE_RE = re.compile(r"^[a-zA-Z0-9._-]+$")
MAX_FILE_BYTES = 1048576
METADATA_TOKEN_URL = (
    "http://metadata.google.internal/computeMetadata/v1/"
    "instance/service-accounts/default/token"
)


def log(msg: str, level: int = syslog.LOG_WARNING) -> None:
  sys.stderr.write(f"[ae-epilog] {msg}\n")
  try:
    syslog.syslog(level, f"[ae-epilog] {msg}")
  except OSError:
    pass


def is_safe_id(value: str) -> bool:
  return bool(value) and value not in (".", "..") and bool(SAFE_RE.match(value))


def read_regular_file_nofollow(path: Path, max_bytes: int = MAX_FILE_BYTES) -> str:
  fd = os.open(str(path), os.O_RDONLY | os.O_NOFOLLOW)
  try:
    st = os.fstat(fd)
    if not stat.S_ISREG(st.st_mode):
      raise OSError(errno.EINVAL, "Not a regular file", str(path))
    with os.fdopen(fd, "rb") as f:
      fd = -1
      raw = f.read(max_bytes + 1)
  finally:
    if fd >= 0:
      os.close(fd)
  if len(raw) > max_bytes:
    raise OSError(errno.EFBIG, "File exceeds maximum size", str(path))
  return raw.decode("utf-8")


def parse_env_file(path: Path) -> dict[str, str]:
  env: dict[str, str] = {}
  for raw_line in read_regular_file_nofollow(path).splitlines():
    line = raw_line.strip()
    if not line or line.startswith("#") or "=" not in line:
      continue
    key, val = line.split("=", 1)
    val = val.strip()
    if len(val) >= 2 and val[0] == val[-1] and val[0] in ('"', "'"):
      val = val[1:-1]
    env[key.strip()] = val
  return env


def fetch_access_token(timeout: int = 5) -> str:
  req = urllib.request.Request(
      METADATA_TOKEN_URL,
      headers={"Metadata-Flavor": "Google"},
      method="GET",
  )
  with urllib.request.urlopen(req, timeout=timeout) as resp:
    data = json.loads(resp.read().decode("utf-8"))
  token = data.get("access_token", "")
  if not token:
    raise RuntimeError("Metadata server returned empty access_token")
  return token


def publish_event(
    project_id: str,
    topic_id: str,
    attributes: dict[str, str],
    payload: dict[str, str],
    max_attempts: int = 3,
    timeout: int = 5,
) -> bool:
  url = (
      f"https://pubsub.googleapis.com/v1/projects/{project_id}"
      f"/topics/{topic_id}:publish"
  )
  encoded_data = base64.b64encode(
      json.dumps(payload).encode("utf-8")
  ).decode("ascii")
  body = json.dumps(
      {"messages": [{"data": encoded_data, "attributes": attributes}]}
  ).encode("utf-8")

  for attempt in range(1, max_attempts + 1):
    try:
      token = fetch_access_token(timeout=timeout)
      req = urllib.request.Request(
          url,
          data=body,
          headers={
              "Authorization": f"Bearer {token}",
              "Content-Type": "application/json",
          },
          method="POST",
      )
      with urllib.request.urlopen(req, timeout=timeout) as resp:
        if resp.status == 200:
          return True
        log(f"Pub/Sub publish returned HTTP {resp.status} (attempt {attempt})")
    except (urllib.error.URLError, TimeoutError, OSError, RuntimeError) as exc:
      log(f"Pub/Sub publish error on attempt {attempt}/{max_attempts}: {exc}")
    if attempt < max_attempts:
      time.sleep(attempt)
  return False


def _run() -> int:
  env_path = Path(sys.argv[1])
  job_name = sys.argv[2]
  slurm_job_id = sys.argv[3]
  slurm_user = sys.argv[4]

  cfg = parse_env_file(env_path)
  mount_path = cfg.get("AE_MOUNT_PATH", "").strip()
  exp_name = cfg.get("AE_EXPERIMENT_NAME", "").strip()
  project_id = cfg.get("AE_PROJECT_ID", "").strip()
  pubsub_topic = cfg.get("AE_PUBSUB_TOPIC", "").strip()
  programs_dir = (
      cfg.get("AE_PROGRAMS_DIR", "program_candidates").strip()
      or "program_candidates"
  )
  if not (mount_path and is_safe_id(exp_name) and is_safe_id(job_name)):
    return 0
  if not (
      is_safe_id(project_id)
      and is_safe_id(pubsub_topic)
      and is_safe_id(programs_dir)
  ):
    log(
        "Missing or invalid AE_PROJECT_ID / AE_PUBSUB_TOPIC / AE_PROGRAMS_DIR "
        f"in {env_path}; skipping publish."
    )
    return 0

  exp_root = (Path(mount_path) / exp_name).resolve()
  meta_dir = (exp_root / ".ae_slurm_meta").resolve()
  meta_file = meta_dir / f"{job_name}.json"
  if meta_file.parent != meta_dir:
    return 0

  try:
    meta = json.loads(read_regular_file_nofollow(meta_file))
  except FileNotFoundError:
    # Not an AlphaEvolve evaluator job (e.g., interactive session).
    return 0
  except (OSError, UnicodeDecodeError, json.JSONDecodeError) as exc:
    log(f"Failed to read marker {meta_file}: {exc}")
    return 0

  if not isinstance(meta, dict):
    log(f"Invalid marker payload type in {meta_file}; skipping publish.")
    return 0

  # Trust only root-owned slurm_epilog.env for project_id and pubsub_topic;
  # ignore any overrides in the GCS marker JSON.
  job_id = str(meta.get("job_id") or "").strip()
  candidate_dir_raw = str(meta.get("candidate_dir") or "").strip()

  if not is_safe_id(job_id) or job_id != job_name:
    log(f"Invalid or mismatched job_id in {meta_file}; skipping publish.")
    return 0

  programs_root = (exp_root / programs_dir).resolve()
  expected_candidate_dir = (programs_root / job_id).resolve()
  candidate_dir = (
      Path(candidate_dir_raw).resolve()
      if candidate_dir_raw
      else expected_candidate_dir
  )
  if (
      candidate_dir != expected_candidate_dir
      or candidate_dir.parent != programs_root
  ):
    log(
        f"Marker candidate_dir {candidate_dir} does not match expected "
        f"{expected_candidate_dir}; skipping."
    )
    return 0

  exit_status_file = candidate_dir / "exit_status.txt"
  exit_code = ""
  try:
    exit_code = read_regular_file_nofollow(exit_status_file, max_bytes=64).strip()
  except (OSError, UnicodeDecodeError):
    exit_code = ""
  state = "SUCCEEDED" if exit_code == "0" else "FAILED"

  attributes = {
      "JobName": f"slurm/{job_id}",
      "NewJobState": state,
      "Backend": "slurm",
      "SlurmJobId": slurm_job_id,
  }
  payload = {
      "jobId": job_id,
      "slurmJobId": slurm_job_id,
      "user": slurm_user,
      "exitCode": exit_code or "missing",
      "state": state,
      "endTime": datetime.now(timezone.utc).isoformat(),
  }

  if publish_event(project_id, pubsub_topic, attributes, payload):
    log(
        f"Published {state} event for {job_id} (slurm_job_id={slurm_job_id})",
        syslog.LOG_INFO,
    )
    # Best-effort cleanup; on read-only eval_meta_fs mounts this hits EROFS and
    # controller-side cleanup handles marker removal instead.
    try:
      meta_file.unlink(missing_ok=True)
    except OSError as exc:
      if exc.errno not in (errno.EROFS, errno.EACCES, errno.EPERM):
        log(f"Published event for {job_id} but failed to remove marker: {exc}")
  else:
    log(
        f"Failed to publish completion for {job_id} after retries; "
        "leaving marker for controller watchdog."
    )
  return 0


def main() -> int:
  try:
    return _run()
  except Exception as exc:
    log(f"Unhandled error in epilog: {exc}")
    return 0


if __name__ == "__main__":
  sys.exit(main())
PYEOF
exit 0
