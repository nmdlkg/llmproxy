# Sharing caps and routing

A user can share an owned credential and set its initial share cap to 50%, 75%, or 100%. The remaining owner reserve declines as the provider's weekly or five-hour window approaches reset.

## Sub-features

- Read a legacy shared credential as 100% after restart.
- Set and read back each supported cap and reject an unsupported cap.
- Turn sharing off, restart, and enable it again with the saved cap.
- Check eligible surplus, owner access, and weekly and five-hour quota protection in the scheduler.

## How to get to it (user POV)

Use `PATCH /v0/user/credentials/<id>` with `shared` or `share_cap_percent`. Read the saved setting with `GET /v0/user/credentials`. Sharing affects model requests from other tenants on provider routes such as `POST /v1/messages` for Claude or `POST /v1/responses` for Codex.

## Driving it with verify.py

Run doctor against the disposable proxy. Run the sharing journey and the scheduler tests from the source used for that binary.

```bash
.agents/skills/verify/verify.py --run-dir "$run" drive sharing
.agents/skills/verify/verify.py --run-dir "$run" drive routing
```

The sharing journey enables sharing without sending a cap and checks that the stored file has no cap field. It restarts the proxy and reads back 100%. It then saves and reads back 50%, 75%, and 100%. It restarts with sharing off and a cap of 75%, then re-enables sharing and reads back 75%. An invalid cap returns `400` and the saved settings stay in place.

The routing tests cover built-in selection, plugin fallback, and the local credits pool. The provider fixtures exercise the weekly and five-hour reserve boundaries, stale observations, and observed resets. To diagnose a failure, run the named tests directly from the source checkout.

```bash
go test -count=1 -v ./sdk/cliproxy/auth -run 'Test(OwnedCredentialSharing|LocalCreditsPool|CredentialOwnerReserve|ClaudeSharing|CodexSharing)'
```

For the browser journey, launch with the built panel as described in the skill. Open the loopback URL printed at launch with `/user` appended. In a private browser tab, connect using the synthetic owner key in `$run/work/verify-state.json`. Open **Credentials** and upload a file named `panel-test.json` with these contents.

```json
{"type":"claude","email":"panel@verify.example.invalid","access_token":"synthetic-panel-fixture"}
```

Focus **Initial sharing cap**. Press Home to save 0%. Check that the card has an inset shadow and shows **Only you**, then refresh to confirm 0% is saved. Press Right Arrow twice and End to save 50%, 75%, and 100%, waiting for confirmation after each key. In **Overview**, expand **How this limit is composed** after each save. Expect **Shared credential contribution** of `$0.00`, `$4.00`, `$6.00`, and `$8.00` for the four values. Capture the slider and quota result without including the API key. Close the browser tab before cleanup.

## Gotchas

- Use the scheduler tests for provider observations. The API journey has a synthetic credential and makes no model requests to Claude or Codex.
- A stale or incomplete provider observation does not establish fresh quota. The scheduler tests report the expected behavior for each provider.
