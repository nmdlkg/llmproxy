# CLIProxyAPI credential sharing verification map

Launch an isolated proxy, then run doctor using the commands in the [verification skill](../SKILL.md). The proxy starts with three synthetic tenancy users and no provider credentials. Each journey creates its own credential through the user API. Start a fresh run after a failed journey so partial changes cannot affect another check.

| Feature | Driver command |
| --- | --- |
| [Credential ownership](ownership.md) | `drive ownership` |
| [Sharing caps and routing](sharing.md) | `drive sharing` and `drive routing` |
| [Weekly contribution credit](credit.md) | `drive credit` |

In `$run/evidence.jsonl`, look for the HTTP action and the resulting credential or quota state. Verify routing against the named Go tests using the source checkout that built the binary. If a precondition fails, report the attempted command and the specific missing state.
