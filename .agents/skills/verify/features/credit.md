# Weekly contribution credit

An owner who shares a credential gets additional rolling weekly quota. The credit is the configured contribution for that provider and plan multiplied by the selected share cap.

## Sub-features

- Read the base quota and contribution in the owner profile.
- Check the contribution at 50%, 75%, and 100%.
- Turn sharing off, restore it at the saved cap, and delete the credential.
- Check that the comparison user's quota receives no owner credit.

## How to get to it (user POV)

Use `GET /v0/user/me` to read the rolling quota, effective limit, and contribution. Use `PATCH /v0/user/credentials/<id>` to change the credit through the share cap or sharing toggle.

## Driving it with verify.py

Run doctor against the disposable proxy, then run the credit journey.

```bash
.agents/skills/verify/verify.py --run-dir "$run" drive credit
```

The fixture configures a $5 base and an $8 full contribution for the default Claude plan. The owner sees $0 when private, $4 at 50%, $6 at 75%, and $8 at 100%. The profile also shows the combined limit and the rolling `168h0m0s` window. The comparison user keeps the $5 base. Turning sharing off removes the contribution. Re-enabling it restores $8, and deleting the credential returns the owner to the base quota.

## Gotchas

- Start with zero contributing credentials. A previous failed journey may have left a credential in the test database.
- The initial cap determines the weekly credit. Time remaining in a provider quota window affects routing eligibility.
