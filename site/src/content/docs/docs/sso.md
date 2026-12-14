---
title: Single Sign-On (SSO)
description: "OpenID Connect SSO for CH-UI: Okta, Microsoft Entra ID, Google Workspace, Keycloak, Auth0"
---

CH-UI supports **OpenID Connect (OIDC) SSO** against any compliant identity
provider: Okta, Microsoft Entra ID, Google Workspace, Keycloak, Auth0, and
others. SSO is a Pro feature.

SSO is configured once, server-wide, via environment variables (or the
matching `oidc_*` keys in `server.yaml`), or from **Admin → Settings** in the UI.

## How it works

OIDC authenticates the **person**. CH-UI never receives a ClickHouse password
from your IdP, so each connection decides who ClickHouse sees for an SSO
person. There are two modes, set per connection:

- **Shared account** (the default): every SSO session queries through one
  **ClickHouse service account** you configure. ClickHouse sees one user for
  everybody; CH-UI's own roles (admin / analyst / viewer) are the access
  control, and CH-UI tells people apart by email in its history, audit log and
  the [query tag](/docs/query-insights#query-tags) it puts on every query.
- **Per-person ClickHouse users**: every person gets their own ClickHouse
  user, created and kept in sync by a narrow provisioning account, with
  ClickHouse roles taken from their IdP groups. ClickHouse can then
  attribute, limit and audit each person. See
  [Per-person ClickHouse users](#per-person-clickhouse-users).

```
Person ── OIDC ──▶ CH-UI    (identity, role, audit are per person)
                   CH-UI ── service account ─────────▶ ClickHouse   shared
                   CH-UI ── sso:<email> (own user) ──▶ ClickHouse   per person
```

The person's identity (email) drives their CH-UI role either way. Password
login keeps working alongside SSO unless you turn on [SSO only](#sso-only).

## 1. Register CH-UI with your IdP

Create an OAuth/OIDC application in your IdP and set the redirect URI to:

```
https://ch-ui.yourcompany.com/api/auth/oidc/callback
```

Note the **issuer URL**, **client ID**, and **client secret**. To use role
mapping, configure the IdP to include a `groups` claim in the ID token.

## 2. Configure CH-UI

Set these via environment variables (or the matching `oidc_*` keys in
`server.yaml`), or fill in the same fields under **Admin → Settings → Configure SSO**:

```bash
OIDC_ISSUER_URL=https://accounts.google.com
OIDC_CLIENT_ID=your-client-id
OIDC_CLIENT_SECRET=your-client-secret
OIDC_REDIRECT_URL=https://ch-ui.yourcompany.com/api/auth/oidc/callback

# Optional
OIDC_CONNECTION_ID=                  # connection SSO uses (default: embedded connection)
OIDC_ALLOWED_DOMAINS=yourcompany.com # restrict by email domain (comma-separated)
OIDC_GROUPS_CLAIM=groups             # ID-token claim holding group memberships
OIDC_ADMIN_GROUPS=ch-ui-admins       # IdP groups → admin role (comma-separated)
OIDC_ANALYST_GROUPS=data-analysts    # IdP groups → analyst role
OIDC_ACCEPT_UNVERIFIED_EMAIL=false   # accept tokens without email_verified (see Verified email)
OIDC_SSO_ONLY=false                  # turn off password sign-in (see SSO only)
```

If `OIDC_CONNECTION_ID` is empty, SSO sessions use the oldest connection that
has an SSO account set up, or the oldest connection when none has one. The
embedded connection that first-run setup replaced, which the login page hides,
is skipped. With no connections at all, SSO sign-in fails.

On startup the server logs `OIDC SSO enabled` and a **Sign in with SSO** button
appears on the login page. If discovery fails (IdP unreachable, bad issuer),
CH-UI logs the error and starts with SSO disabled rather than refusing to boot.

### Configure from the UI (v2.6.0+)

Since v2.6.0 you can configure SSO entirely from the UI instead of the
environment. Since v2.11.0 it lives in **Admin → Settings**: a status panel
shows the current config, and **Configure SSO** opens the form in a side
sheet (`GET`/`PUT /api/admin/sso`):

- Settings are stored in the CH-UI database, with the client secret encrypted
  with `APP_SECRET_KEY`. The secret is never returned by the API, only a
  `has_secret` flag; leaving the field blank on save keeps the stored one, unless the issuer
  URL changes: then enter it again.
- Saves apply immediately: the OIDC provider is re-initialized in place, no
  server restart needed. If discovery fails, the config is saved and the
  response carries a `reload_error` so you can fix and retry.
- **Env/YAML always wins.** When OIDC is configured via environment variables
  or `server.yaml`, the Admin UI shows that config read-only and `PUT` is
  rejected; edit the server config instead.
- The DB config supports two fields with no env equivalent:
  `viewer_groups` (IdP groups explicitly mapped to the `viewer` role, the
  default for unmatched users anyway) and `redirect_base_url` (base URL used to
  build the callback URL, falling back to the server's app URL when empty).

Config changes are recorded in the audit log (`sso.config_update`), without any
secret material.

## 3. Set the ClickHouse service account

Configure the ClickHouse account that SSO sessions query through, on the target
connection: **Admin → Connections**, **SSO** on the row, then **Service
account**. In per-person mode this same account is the **provisioner** (see
below). The API equivalent (admin only):

```bash
curl -X PUT https://ch-ui.yourcompany.com/api/connections/<CONNECTION_ID>/sso-account \
  -H 'Content-Type: application/json' \
  --cookie 'chui_session=<admin session>' \
  -d '{"username": "ch_sso_reader", "password": "..."}'
```

The password is encrypted at rest with `APP_SECRET_KEY`. Until a service account
is set, SSO logins fail with "SSO is not finished being set up (no ClickHouse
service account on the connection)".

Each connection needs its own account, because each connection is its own
ClickHouse. Nothing is inherited: copying credentials to another server on its
own could open it to everyone who signs in through SSO. While SSO is enabled,
**Admin → Connections** marks connections without an account **SSO not set
up**, and creating a connection reminds you to set it up.

To set up another connection the same way (v2.31.0+), open its **SSO** sheet
and use **Start from another connection**. It copies the mode, the account,
the group mapping, the host rule and the lock and drop days in one step. The
account's password is copied on the server and never sent to the browser.
The same account must exist on the new connection's ClickHouse; in per-person
mode, **Verify** checks it. The API equivalent (admin only):

```bash
curl -X POST https://ch-ui.yourcompany.com/api/connections/<CONNECTION_ID>/sso-identity/copy-from \
  -H 'Content-Type: application/json' \
  --cookie 'chui_session=<admin session>' \
  -d '{"source_id": "<CONNECTION_ID_TO_COPY_FROM>"}'
```

## Per-person ClickHouse users

Per-person mode gives every SSO person their own ClickHouse user, named
`<prefix><email>` (`sso:ana@example.com` by default), so `system.query_log`,
quotas, row policies and grants work per person. It is a Pro feature, set per
connection, and existing installs stay on the shared account until an admin
switches.

### What happens at sign-in

Every sign-in, not just the first:

1. The OIDC callback verifies the ID token as usual.
2. CH-UI computes the ClickHouse roles from the token's groups and the
   connection's group to role mapping. No match and no fallback role: the
   sign-in is refused for that connection with "Your groups don't give you
   access to &lt;connection&gt;".
3. The person is keyed by the token's issuer and subject, never by email, so an
   email change at the IdP keeps the same ClickHouse user. A ClickHouse user
   with the person's name that CH-UI did not create is **refused**, never taken
   over.
4. CH-UI generates a random 32-byte password and, as the provisioner, runs
   `CREATE USER IF NOT EXISTS`, `ALTER USER … IDENTIFIED WITH sha256_hash`
   (rotation; only the hash appears in SQL), revokes managed roles the person
   lost, grants the ones they have, and sets `DEFAULT ROLE ALL`.
5. The password is stored encrypted with `APP_SECRET_KEY` and the session
   queries as that user. The audit log records `sso.user_provisioned` or
   `sso.user_synced` with the roles before and after.

A provisioning failure refuses SSO on that connection and is written to the
audit log as `user.login_failed`; there is no silent fall-back to a shared
account. Switching to another per-person connection provisions the person
there from the groups of their last verified token.

### Setup

Open **Admin → Connections**, click **SSO** on the connection, choose
**Per-person ClickHouse users**, fill in the group to role mapping, and click
**Show setup SQL**: it renders the statements below for your roles, prefix and
profile. Run them once as a ClickHouse admin, store `chui_provisioner` and its
password as the connection's account in the same sheet, then **Verify**: CH-UI
signs in as the provisioner, detects the address ClickHouse sees it from (host
`auto` only), checks it can read `system.users`, creates a probe user under the
prefix (`HOST NONE`, so it can never log in) and grants it each mapped role,
checks that it cannot create users outside the prefix or create roles, and
drops the probe, showing each check as pass or fail. The run is recorded as
`connection.sso_identity.verified`. **Save** turns the mode on
(`connection.sso_identity.updated`).

```sql
-- Roles SSO people can receive (or map to roles you already have).
CREATE ROLE IF NOT EXISTS chui_viewer;
CREATE ROLE IF NOT EXISTS chui_analyst;
-- Grants on those roles are yours to decide. Give them at least
--   GRANT SELECT ON system.processes, system.query_log TO chui_viewer, chui_analyst;
-- so query progress and Query Profile work for the people.

-- Optional caps for every SSO user.
CREATE SETTINGS PROFILE IF NOT EXISTS chui_sso_limits SETTINGS
    max_memory_usage = 4000000000, max_execution_time = 300;

-- The provisioner: manages users under the prefix only.
-- The wildcard goes OUTSIDE the backticks; `sso:*` would be a literal name.
CREATE USER IF NOT EXISTS chui_provisioner IDENTIFIED WITH sha256_password BY '<choose a password>';
GRANT CREATE USER, ALTER USER, DROP USER ON `sso:`* TO chui_provisioner;
-- It may hand out exactly these roles, and nothing else.
GRANT chui_viewer, chui_analyst TO chui_provisioner WITH ADMIN OPTION;
-- To refuse pre-existing users it did not create.
GRANT SHOW USERS ON *.* TO chui_provisioner;
-- Only with host "auto": to learn the address it connects from.
GRANT SELECT(address, query_id) ON system.processes TO chui_provisioner;
-- Roles stay off by default: its everyday connection reads no data.
SET DEFAULT ROLE NONE TO chui_provisioner;
```

On a cluster, add `ON CLUSTER <name>` to each statement unless users live in
replicated access storage.

Then set the connection's mode and mapping (admin only):

```bash
curl -X PUT https://ch-ui.yourcompany.com/api/connections/<CONNECTION_ID>/sso-identity \
  -H 'Content-Type: application/json' --cookie 'chui_session=<admin session>' \
  -d '{
    "mode": "per_person",
    "user_prefix": "sso:",
    "settings_profile": "chui_sso_limits",
    "host": "auto",
    "role_mappings": [
      {"group": "data-analysts", "roles": ["chui_analyst"]},
      {"group": "everyone", "roles": ["chui_viewer"]}
    ],
    "fallback_roles": [],
    "lock_after_days": 30,
    "drop_after_days": 90
  }'
```

| Field | Meaning |
|---|---|
| `mode` | `shared` (default) or `per_person` |
| `user_prefix` | Start of every created user name; the provisioner's grants are scoped to it |
| `settings_profile` | Profile assigned to every created user, optional |
| `host` | `auto` pins each user to the address ClickHouse sees the provisioner connect from (the agent's host for tunnel connections); `any` for `HOST ANY`; or a comma-separated list of IPs |
| `role_mappings` | IdP group to ClickHouse roles; a person gets the union over their groups, matched case-insensitively |
| `fallback_roles` | Granted when no group matches; empty refuses the sign-in |
| `lock_after_days`, `drop_after_days` | Lifecycle of users that stop signing in (see below); `0` turns either off |

`GET /api/connections/{id}/sso-identity` returns the config and whether a
provisioner is set. `POST …/sso-identity/setup-sql` renders the setup SQL for a
config, `POST …/sso-identity/verify` runs the probe and returns its checks.

### Leaving

CH-UI only learns someone left when they stop signing in, so an hourly sweep
over every per-person connection locks users not seen for `lock_after_days`
(`ALTER USER … HOST NONE`: no login, but `system.query_log` history stays
attributable) and drops them after `drop_after_days`. The sweep runs with a
Pro license only, skips connections whose agent is offline, and retries a
failed lock or drop on its next tick. It records `sso.user_locked` and
`sso.user_dropped` in the audit log with the actor `system`. **Remove access**
in **Admin → Users** drops the person's users on every connection right away,
revokes their MCP keys and OAuth tokens there, and signs them out
(`sso.access_removed`). A connection that is offline is reported in the
response, but the removal still takes effect in CH-UI at once: the user is
marked removed, so share links, run-as-me keys and OAuth refreshes stop
working, and the sweep drops it once the connection is back. A later sign-in
clears the mark. A sign-in after a
lock simply provisions them again with their current groups.

Dashboard share links, MCP OAuth tokens and MCP service keys that
[run as the person](/docs/mcp#keys-that-run-as-you) created while on a
per-person connection carry no password of their own: they follow the live
user, so the rotation at every sign-in does not break them, and they stop
working when the user is locked or dropped. A share link then answers
`410 Gone`, an OAuth access token or a run-as-me key `401`, and refreshing
the token ends the grant. See [public sharing](/docs/dashboards#public-sharing) and
[MCP OAuth](/docs/mcp#connect-a-client-with-oauth).

### Security

- The provisioner can only create, alter and drop users under the prefix and
  grant the roles it administers. If it leaks, the blast radius is "the
  strongest mapped role", never `default` or another user. Keep the mapped
  roles narrower than the server admin.
- Per-person passwords are random, rotated at every sign-in and stored
  encrypted with `APP_SECRET_KEY`. `host` pins the users to CH-UI's address,
  so a leaked password is useless from elsewhere.
- Background jobs keep their dedicated [background accounts](/docs/background-accounts);
  a job never runs as a person. In per-person mode the "borrow a session"
  fallback skips SSO sessions.

## Role mapping

| Condition | CH-UI role |
|---|---|
| Member of an `OIDC_ADMIN_GROUPS` group | `admin` |
| Member of an `OIDC_ANALYST_GROUPS` group | `analyst` |
| Otherwise | `viewer` |

Group matching is case-insensitive. A user in both an admin and an analyst group
gets `admin`.

An admin can override one person's role in **Admin, Users**. SSO people are
listed by email with an **SSO** badge and the service account they query as.
An override applies to that person only, on every connection, and wins over
the group mapping until it is removed. In the API, an SSO person's override is keyed `sso:<email>`
(URL-encode it in `PUT`/`DELETE /api/admin/user-roles/{username}`).

## What is per person

In shared mode SSO people share one ClickHouse account, but CH-UI keeps their
data and their actions apart by email either way:

- **Roles:** group mapping and overrides are per person.
- **Query history:** each person sees, deletes and clears only their own
  history, including queries their MCP clients ran. The 500-entry limit is
  per person and connection.
- **Brain chats** are private to the person who started them, and only that
  person can approve or decline a pending Brain action.
- **Dashboard stars** are per person. `created_by` on saved queries,
  dashboards, schedules, pipelines, models and saved views is the person.
- **Audit log:** the actor is the person's email; the ClickHouse account the
  action ran as is kept alongside it (`ch_user`).

- **Switching connection:** an SSO person can switch to any connection that
  has its own SSO service account, without typing anything. The session keeps
  the email and role; queries then run as that connection's service account,
  or, on a per-person connection, as the person's own user, provisioned on
  the switch from the groups of their last verified token. Connections
  without an account show **SSO not set up** in the switcher (for an admin,
  **Set up SSO**, which opens that connection's SSO sheet), and the API
  answers `409 sso_not_configured`. A per-person target answers
  `409 sso_reauth_required` for a session from before per-person mode (sign
  in again), `409 sso_no_roles` or `409 sso_user_exists` for the refusals
  above, `409 sso_user_rejected` when ClickHouse refuses the user CH-UI just
  provisioned, and `502 sso_provisioning_failed` for any other provisioning
  error. See [Switching connection](/docs/authentication#switching-connection).

In shared mode ClickHouse itself only sees the service account, so
`system.query_log` can tell SSO people apart only through the
[query tag](/docs/query-insights#query-tags) CH-UI adds; per-person mode
gives each person their own ClickHouse user.

### Upgrading from v2.13.1 or earlier

Before v2.13.2 these were keyed on the service account, so everyone on SSO
shared them. On upgrade:

- Query history written by SSO sessions before the upgrade is hidden from
  everyone, because it cannot be traced back to one person. Password users'
  history is unchanged.
- Brain chats and dashboard stars created by SSO people before the upgrade
  stay under the service account name and no longer appear for SSO people.
- A role override set on the service account name no longer applies to SSO
  people (only to password logins as that account). CH-UI logs a warning at
  startup for each one; set roles per person instead.
- Audit rows written before the upgrade keep the service account as the actor.

## Verified email

CH-UI uses the email in the ID token to check allowed domains and to identify
the person, including their role override. It only trusts an email the IdP has
verified, so someone who signs up at a self-service IdP with a colleague's
address cannot sign in as that colleague.

| `email_verified` in the ID token | Result |
|---|---|
| `true` | Sign-in continues |
| `false` (or any value that is not true) | Refused: "your identity provider says this email address is not verified" |
| Missing | Refused, unless **Accept emails without email_verified** is on |

Some IdPs never send `email_verified` (Microsoft Entra ID commonly does not).
For those, turn on **Accept emails without email_verified** in
**Admin → Settings → Configure SSO**, or set `OIDC_ACCEPT_UNVERIFIED_EMAIL=true`
(`oidc_accept_unverified_email: true` in `server.yaml`). Only do this when the
IdP itself controls which addresses its users can have. An explicit
`email_verified: false` is refused either way.

Each refusal is written to the audit log as `user.login_failed` with the
reason.

## SSO only

SSO only turns off ClickHouse username/password sign-in, so people can only get
in through your IdP. Turn it on with **SSO only** in
**Admin → Settings → Configure SSO**, or with `OIDC_SSO_ONLY=true`
(`oidc_sso_only: true` in `server.yaml`).

`OIDC_SSO_ONLY=true` turns it on even when SSO itself is configured in the
Admin page: the **SSO only** toggle then shows on and locked, marked as set by
`OIDC_SSO_ONLY`. With `OIDC_SSO_ONLY` unset or `false`, the Admin page setting
is in charge. When SSO is configured through env/YAML, the Admin page is
read-only anyway.

While it is in force:

- The login page shows only **Sign in with SSO**. `GET /api/auth/config`
  reports `sso_only: true` and `password_login: false`.
- `POST /api/auth/login` answers `403` "Password sign-in is turned off on this
  server. Sign in with SSO."
- Every session that signed in with a password is signed out when SSO only
  comes into force: on the Admin page save that turns it on, and at startup
  when it is on. The audit log records `sso.password_sessions_revoked` with
  the count. SSO sessions, including the admin who turned it on, stay signed
  in.
- `POST /api/auth/switch-connection` answers `403` for a password session, and
  SSO sessions switch as usual.

Not affected: MCP service keys, ingest keys, first-run setup and health checks.
MCP OAuth consent signs in through the normal login page, so it uses SSO too.

### Lockout protection

- **Prove it first.** The Admin page only lets you turn SSO only on from a
  session that signed in with SSO. From a password session the toggle is
  disabled and the API answers `400` "Sign in with SSO first to prove it
  works". Turning it off is always allowed.
- **SSO down means passwords back.** SSO only applies only while the provider
  is loaded. If discovery fails at startup or after a save, password sign-in
  stays available and the server logs a warning.
- **Break-glass.** Set `CHUI_ALLOW_PASSWORD_LOGIN=true` and restart to allow
  password sign-in whatever the SSO only setting says. The server logs a
  warning at startup and the Admin SSO page shows that break-glass is active.
  Sign in as a ClickHouse admin, fix or turn off SSO only, then unset the
  variable and restart.

SSO only needs a Pro license, like SSO itself. Without one, password sign-in is
available.

## Security

- The login flow uses a `state` parameter (CSRF protection), a `nonce`
  (replay protection), and **PKCE** (RFC 7636, S256 code challenge), all
  verified on callback via short-lived `HttpOnly` cookies scoped to
  `/api/auth/oidc`.
- The ID token's signature and audience are verified against the IdP's JWKS, and
  the nonce is checked before a session is issued.
- Use `OIDC_ALLOWED_DOMAINS` to restrict sign-in to your corporate email
  domain(s).
- The session shows the person's email (`via_sso: true` in `/api/auth/session`),
  while queries authenticate to ClickHouse as the service account, or as the
  person's own user on a per-person connection.

## Endpoints

| Method | Path | Description |
|---|---|---|
| `GET` | `/api/auth/config` | Reports `oidc_enabled`, `sso_only` and the SSO login URL (unauthenticated) |
| `GET` | `/api/auth/oidc/login` | Starts the SSO flow (redirects to the IdP) |
| `GET` | `/api/auth/oidc/callback` | IdP redirect target; creates the session |
| `POST` | `/api/auth/switch-connection` | Move the SSO session to another connection with its service account |
| `PUT` | `/api/connections/{id}/sso-account` | Set the connection's ClickHouse service account, the provisioner in per-person mode (admin) |
| `GET` | `/api/connections/{id}/sso-identity` | The connection's SSO identity mode and group to role mapping (admin) |
| `PUT` | `/api/connections/{id}/sso-identity` | Set the mode and mapping; `per_person` needs Pro (admin) |
| `POST` | `/api/connections/{id}/sso-identity/setup-sql` | Render the one-time admin setup SQL for a config (admin) |
| `POST` | `/api/connections/{id}/sso-identity/verify` | Probe the provisioner: sign in, create a user under the prefix with each role, confirm the grant scope, drop it (admin, Pro) |
| `DELETE` | `/api/admin/users/sso/{email}/access` | Drop the person's ClickHouse users on every connection and sign them out (admin) |
| `GET` | `/api/admin/sso` | Current SSO config, secret redacted (admin) |
| `PUT` | `/api/admin/sso` | Update DB-managed SSO config and hot-reload the provider (admin) |
