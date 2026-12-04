---
name: verify
description: Verify CLIProxyAPI credential ownership, sharing caps, and weekly credit through the real tenancy API. Use for changes to credential uploads, share settings, tenant routing, or contribution quota.
---

# Verify CLIProxyAPI credential sharing

Follow the [feature map](features/README.md) for the affected user journeys. The driver requires Linux with pidfd support and Python 3.11 or newer. Build the proxy from the checkout you want to verify.

## Launch

From the repository root, build the proxy, then launch it in a fresh run directory.

```bash
verify=.agents/skills/verify/verify.py
verify_dir=$(mktemp -d)
go build -o "$verify_dir/cliproxyapi" ./cmd/server
run="$verify_dir/run"
"$verify" --run-dir "$run" launch --binary "$verify_dir/cliproxyapi"
```

The driver starts a loopback proxy on a free port with a fresh SQLite tenancy database and auth directory. It uses `--local-model` and disables panel and pricing updates. The server runs in the disposable directory with its own environment. The driver creates the admin through `--create-admin-user` and creates the owner and comparison users through `POST /v0/user/admin/users` with locally generated SHA-256 key hashes. `Ready` means all three keys authenticated against `/v0/user/me` with the expected roles.

To drive the optional browser journey, build the matching CLIProxyAPI-User-Panel checkout with `npm run build`. Append `--panel-file` and the absolute path to its `dist/user.html` to the launch command. The driver copies that artifact into the run directory and serves it at `/user` in local dev mode. Use the [sharing feature map](features/sharing.md#driving-it-with-verifypy) for the browser steps.

## Doctor

```bash
"$verify" --run-dir "$run" doctor
```

Doctor checks the launched process, binary digest, and all three authenticated profiles. On a startup failure, inspect the private server log at `$run/work/server.log` before cleanup. Keep the run directory private while it holds the synthetic keys.

## Drive

```bash
"$verify" --run-dir "$run" drive all
"$verify" --run-dir "$run" drive routing
```

`drive all` runs the ownership, sharing cap, and weekly credit journeys against the running proxy. Pass `ownership`, `sharing`, or `credit` to run one. `drive routing` runs targeted Go tests with synthetic provider quota observations. Use `drive routing --source /path/to/checkout` if you built from a different checkout. Run commands for each instance in sequence because the sharing journey restarts the proxy.

## Evidence

```bash
"$verify" --run-dir "$run" evidence
```

The driver writes `$run/evidence.jsonl` with the binary digest, HTTP methods and statuses, selected credential and quota fields, restart outcomes, and test results. Verify a mutation with the credential list or quota profile after the write. Match persisted sharing settings against the list after restart. A failed or unreachable journey fails the command. The evidence records synthetic actor names and safe fields without keys, key hashes, tokens, or full responses.

## Cleanup

```bash
"$verify" --run-dir "$run" cleanup
test -s "$run/evidence.jsonl"
```

Run cleanup after each attempt. Cleanup signals the process started by this run, removes its disposable state, and keeps the evidence. The build at `$verify_dir/cliproxyapi` can be reused for another run or removed separately.

## Helpers

`verify.py` is the executable driver for all five commands. It uses Python's standard library for loopback HTTP, process lifecycle, and evidence. The routing command also uses Go.
