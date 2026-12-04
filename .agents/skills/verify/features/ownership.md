# Credential ownership

Tenancy users can upload and manage their own credentials. A second user has a separate credential list and cannot modify the owner's entries.

## Sub-features

- Upload a synthetic Claude credential and list it as the owner.
- Edit the owner's note and delete the credential as the owner.
- Check that the comparison user cannot list, update, or delete the owner's credential.

## How to get to it (user POV)

Use `POST /v0/user/credentials?name=<filename>` to upload a credential, `GET /v0/user/credentials` to list credentials, and `PATCH` or `DELETE /v0/user/credentials/<id>` to manage a credential. Authenticate as a tenancy user.

## Driving it with verify.py

Run doctor against the disposable proxy, then run the ownership journey.

```bash
.agents/skills/verify/verify.py --run-dir "$run" drive ownership
```

The owner uploads a credential, edits its note, and sees the note in the credential list. The comparison user's list omits the credential, and attempts to patch and delete it each return `404`. The owner's list still shows the credential until the owner deletes it.

## Gotchas

- The driver uploads a synthetic access token with no refresh token. Keep this credential on the user API path and use the routing tests for provider behavior.
- Ownership proof uses two authenticated tenancy users with different roles from the bootstrap admin. The credential list is scoped to the authenticated user even when sharing is on.
