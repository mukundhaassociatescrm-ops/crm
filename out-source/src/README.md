# Mukundha Billing

## First-run admin account

When starting with an empty data directory, configure the admin account with:

- `MB_ADMIN_EMAIL` — the admin's email address
- `MB_ADMIN_PASSWORD` — the admin's password, following the default password policy
- `MB_ADMIN_NAME` — optional; defaults to `Admin`

The password is hashed before it is saved. These variables are only used when the data directory has no users; they do not replace or reset accounts in an existing data store. Keep the password in the deployment platform's secret settings, not in source control.

For Coolify, add these variables to the Go application's environment. Also configure the Google Drive OAuth variables and `MB_SECRET_KEY` required by cloud mode, and use a separate Drive folder for this deployment.
