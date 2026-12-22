# gpu-health-recovery golden outputs

Each file is the stdout of one run of the real `gpu-health-recovery` binary with its shipped `health_recovery_spec.yaml`.
The sidecar tests parse them, so a change in what the binary prints shows up as a test failure here when
the files are captured again.

The runs used `--platform=gb300 --instance-name=gke-a4x-pool-node-1 --zone=us-central1-b`. NVIDIA
health-validation was gpu-health-recovery's test double (`spec/plugin/dsx_hv/e2etest/fakehv`) replaying gpu-health-recovery's capture of
health-validation, with the named checks switched to their failing capture on one GPU. The
maintenance check read its state from a file. The log directory in `log_path` was rewritten to
`/var/log/gpu-health-recovery`.

| File | Run | Result |
| :-- | :-- | :-- |
| `pass_no_result.json` | First run; health-validation left out `gpu_xid_79` and `rdma_linkflap_fatal` | `PASS_REPORT` with `no_result_count: 2` |
| `reboot.json` | First run, `gpu_xid_119` fails | `reboot-os` |
| `report_faulty_host.json` | Resume with `reboot-os`; `gpu_xid_119`, `gpu_power_limit` and `nvlink_fabric_health` still fail | `report-faulty-host`, three fault behaviors |
| `hold.json` | Resume with `reboot-os`, `nvlink_fabric_health` still fails | `hold-node` |
| `emergent_maintenance.json` | First run, emergent maintenance pending | `approve-emergent-maintenance` |
