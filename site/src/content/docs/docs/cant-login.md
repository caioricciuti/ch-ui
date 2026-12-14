---
title: Can't Login?
description: Fast recovery steps when CH-UI sign-in fails
---

Use this guide if the login screen appears but sign-in fails, local URL is wrong, or retry windows are blocking access.

## Quick Diagnosis

| What you see | Likely cause | What to do |
|---|---|---|
| `Authentication failed` / `Invalid credentials` | ClickHouse rejected the username or password | Retry with the correct username/password for the selected connection. Each rejected attempt counts toward the lockout |
| `Connector offline` under the connection picker, `Connection unavailable` with `Connection offline`, or `Connection "<name>" is offline` | The connector for this connection is not connected (the second form appears when the login page already knows the connection is offline) | Start the connector/agent for the connection, then retry. If the local URL is wrong, use **Set up ClickHouse connection** while [first-run setup](#first-run-setup-from-the-login-page) is open, or **Open setup guide**, update setup and restart CH-UI |
| `Connection unavailable` with `Connection to ClickHouse failed`, while the picker says `Connector online` | ClickHouse did not answer the credential check (timeout, connection refused, network or TLS error, tunnel dropped). `Connector online` only means the connector is connected; ClickHouse is checked when you sign in | Check that ClickHouse is up and reachable from the connector, start the connector if it is stopped, then retry. These attempts do not count toward the lockout |
| `Login temporarily blocked` / `Too many login attempts` | Temporary lockout after repeated failed logins (3 per user or 5 per IP within 15 minutes) | Wait for the retry window shown (`3m`, then `5m`, then capped at `10m`); if URL was wrong, fix setup and restart before retry |
| `No connections configured` | Embedded local connection not reachable/initialized | Use **Set up ClickHouse connection** with the setup code from the server log, or start CH-UI with explicit local URL and connection name |
| `Your ClickHouse user has admin privileges, but CH-UI admin is already assigned to another user` | You signed in fine, as a viewer. The CH-UI admin role went to the first ClickHouse admin who signed in, and only a CH-UI admin can grant it | Ask that admin to grant you the role in **Admin > Users**. If nobody can, [recover the admin role](#recover-the-admin-role) from the server |
| `Connections added from the login page cannot grant CH-UI admin` | You signed in with a ClickHouse URL. Such a connection never grants CH-UI admin, so you are an analyst there | Sign in on a saved connection to administer CH-UI |
| `ClickHouse usernames starting with "sso:" cannot sign in to CH-UI with a password` | That prefix is how CH-UI names SSO people | Sign in with a different ClickHouse user |
| Only **Sign in with SSO** on the login page, or `Password sign-in is turned off on this server` | [SSO only](/docs/sso#sso-only) is on | Sign in with SSO. If SSO itself is broken, set `CHUI_ALLOW_PASSWORD_LOGIN=true` on the server and restart, sign in with a ClickHouse password, fix SSO, then unset it |

## First-run setup from the login page

On a fresh install nobody has signed in yet, so nobody can fix a wrong
ClickHouse URL in Admin. For that case the login page can add a working
connection, gated by a one-time setup code that only someone with access to
the server log can read.

1. Find the setup code in the server log. While setup is open, the server
   prints it once at startup as a `WARN` line with a `setup_code` field
   (format `XXXX-XXXX-XXXX`). With Docker: `docker logs <container> 2>&1 | grep setup_code`.
2. On the login page, click **Set up ClickHouse connection**. It shows when
   there are no connections, under a connection whose connector is offline,
   and in the login error box.
3. Enter the setup code, a connection name and the ClickHouse URL
   (for example `http://clickhouse:8123`), then save.
4. The new connection is selected in the picker. Sign in with your ClickHouse
   username and password.

What setup does and does not do:

- It creates a new direct connection. It does not change the embedded
  connection, which is set from `clickhouse_url` / `CLICKHOUSE_URL` /
  `--clickhouse-url` on every start. Saving again while setup is still open
  updates the same setup connection instead of adding another one.
- The URL must be `http://` or `https://` with a host, and must not contain a
  username or password, a query string or a fragment. Link-local and cloud
  metadata addresses (such as `169.254.169.254` or `metadata.google.internal`)
  are refused. Loopback and private addresses are allowed.
- No ClickHouse credentials are stored. You enter them in the sign-in form.

When the code stops working:

- It expires 1 hour after startup.
- It is discarded after 10 wrong codes in total, from any client.
- It is discarded when the first admin signs in, with a password or SSO.
- One IP gets 5 wrong codes within 15 minutes before it is temporarily
  locked out, the same way as failed logins.

Restart CH-UI to get a new code. Setup closes for good after the first admin
signs in, and at startup when an admin already exists (for example after an
upgrade). Once closed, the button no longer shows and no code is printed; fix
the URL in **Admin > Connections** or with a restart as below.

:::note
The code lives in the memory of the server process that printed it. If you run
more than one CH-UI instance behind a load balancer, each prints its own code
and only accepts its own, so run setup against a single instance.
:::

## Recover the admin role

The first ClickHouse admin who signs in becomes the CH-UI admin. After that,
ClickHouse admin privileges alone are not enough: an existing CH-UI admin has
to grant the role in **Admin > Users**. If that person is gone, or you don't
know which ClickHouse user it was, run `ch-ui reset-admin` on the server:

```bash
# remove every CH-UI admin; the next ClickHouse admin who signs in gets it
ch-ui reset-admin

# or make one user an admin directly, leaving existing admins alone
ch-ui reset-admin --user alice
```

With Docker, run it inside the container:

```bash
docker exec <container> ch-ui reset-admin
```

- It is safe to run while the server is up. Sign out and back in afterwards.
- It reads the database from the same config as the server (`database_path`,
  `DATABASE_PATH`, `-c server.yaml`), or from `--database-path`.
- After a plain `reset-admin`, the next ClickHouse admin who signs in becomes
  the CH-UI admin, once. Do it right after running the command. Without it, a
  ClickHouse admin does not become a CH-UI admin once setup has closed.
- Access that AI clients got from removed admins drops to viewer too.
- Other roles (analyst, viewer) are kept. Sessions of removed admins drop to
  viewer right away.
- For someone who signs in with SSO, `--user` takes `sso:<email>`.
- A ClickHouse user becomes admin on every connection except those added from
  the login page. Add `--connection <id or name>` to pick one.
- It is recorded in the audit log as `user_role.reset_admin`.

All flags are in the [CLI reference](/docs/cli/#reset-admin).

## Sign in with a ClickHouse URL (trusted setups)

If CH-UI runs on your own laptop or desktop, or on a private LAN where
everyone who can reach it is trusted, you can start the server with
`--allow-login-url` (or `ALLOW_LOGIN_URL=true`). The connection picker then
has **Other ClickHouse URL**, where you type the URL along with your username
and password. It is off by default because the CH-UI server, not your
browser, connects to whatever URL is typed. For any shared or exposed server,
use [first-run setup](#first-run-setup-from-the-login-page) or a restart with
the right URL instead. Details in
[Configuration](/docs/configuration/#sign-in-with-a-clickhouse-url).

If a new URL is refused with `Too many connections were created from the login
page`, an admin needs to delete unused ones in **Admin > Connections**.

## Recovery From Login Screen

1. On login, click **Can't login?** to open the setup sheet directly.
2. Set:
   - `ClickHouse URL`
   - `Connection Name`
3. Restart CH-UI with one of these commands.

Primary (global install):

```bash
ch-ui server --clickhouse-url 'http://127.0.0.1:8123' --connection-name 'My Connection 1'
```

If running directly from the downloaded binary (no global install):

```bash
./ch-ui server --clickhouse-url 'http://127.0.0.1:8123' --connection-name 'My Connection 1'
```

## Docker Recovery

```bash
docker run --rm \
  -p 3488:3488 \
  -v ch-ui-data:/app/data \
  -e CLICKHOUSE_URL='http://127.0.0.1:8123' \
  -e CONNECTION_NAME='My Connection 1' \
  ghcr.io/caioricciuti/ch-ui:latest
```

## Environment and Config Alternatives

Environment variables:

```bash
CLICKHOUSE_URL='http://127.0.0.1:8123' CONNECTION_NAME='My Connection 1' ch-ui server
```

Config file (`server.yaml`):

```yaml
clickhouse_url: http://127.0.0.1:8123
connection_name: My Connection 1
```

Then:

```bash
ch-ui server -c /etc/ch-ui/server.yaml
```

## Notes

- Fixing the embedded connection's URL with a restart needs access to the server, not the CH-UI admin role. First-run setup needs the setup code from the server log, also not the admin role. So does `ch-ui reset-admin`.
- Multiple connections are part of the free core; adding them in Admin needs the admin role, not Pro.
- Setup commands intentionally never include passwords.
- Credentials are entered only in the Sign in form after restart.
- Connection display-name priority:
  - `--connection-name`
  - `CONNECTION_NAME`
  - `server.yaml` (`connection_name`)
  - default `Local ClickHouse`
