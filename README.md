# Dashboard

A web dashboard for a fleet of [gopcorn kernels](https://github.com/gopcorn/kernel). It shows every
kernel in one place, live, and sends a change to several kernels at once. It is a Go service that
renders its pages on the server. It needs kernel **v1.7.0 or later**.

**Docs:** [set up the dashboard](https://gopcorn.github.io/dashboard/install/), then
[connect your kernels](https://gopcorn.github.io/dashboard/kernels/). The whole guide is at
[gopcorn.github.io/dashboard](https://gopcorn.github.io/dashboard/).

- **Fleet**: a health banner, tiles with trends, the kernels table (kernels that run another version or config are marked), a "Needs attention" list, the latest changes and a metrics strip.
- **Kernel page**: status, version, config, tiles, a history card, features, failed calls and audit events of one kernel.
- **Logs**: one list, newest first, of failed calls, kernel and dashboard audit entries, and the log lines of the kernels (debug, info, warn, error). Filter by level, kernel, feature, time and text, with the numbers in the fields panel, or with a query such as `severity>=WARNING AND feature="orders"` (see [Log queries](#log-queries)). Open an entry to see its fields, and show or hide the entries that match one. **Pause** stops the live stream. Kernel log lines are for operators and admins. The dashboard reads them only while someone views the page, keeps them 3 seconds in memory and never stores them. A dev kernel serves them from a memory buffer. A production kernel serves the end of its log file when it writes one.
- **Live**: the kernels send their numbers over a server-sent events stream every second, and the
  dashboard sends HTML to your browser over a second stream. There is no page to reload.
- **Features and operations**: switch a feature on or off, set a share of callers, give a tenant its own switch, and switch an operation, on the kernels that you tick. You see each kernel's answer. Each kernel records **your name** in its audit log. The Operations pages show calls, errors, latency, checks and callers of each operation.
- **History** (live, 15 minutes to 24 hours) and **Metrics** (latency percentiles from stored buckets, error rate, alerts, restarts, top error codes, compare with yesterday and between kernels, CSV export). The dashboard polls each kernel once a minute and keeps minute rows in PostgreSQL.
- **Settings › Runtime**: the log level, the policy and the rate limits of the kernels, with typed forms. A change to the limits shows a review first.
- **Failed calls, alerts and silences, kernel audit events, storage, events, workflows, tokens, keys, security** and the other admin views of every kernel, side by side. The events, workflows, tokens and keys pages have the forms for their changes.
- **Sign-in** with a user name and password, and with passkeys. Roles: viewer, operator, admin.
- **Look**: two themes in the colors of the gopcorn logo to choose in Settings › Appearance (the light Butter and the dark Dark roast, saved in the browser), short animations for buttons, switches, menus and live values (none with reduced motion), a left rail (on a small screen a bar at the bottom), a compact density, a command palette (Ctrl K), toasts, and small-screen and keyboard support. The page rules of the strict Content-Security-Policy hold: no inline script or style.

## Try it

This is the quick start. The [setup guide](https://gopcorn.github.io/dashboard/install/) covers a real
installation.

```sh
docker compose up --build
```

Open http://localhost:8090 (not `127.0.0.1`: the dashboard refuses a form from any address other than
`DASHBOARD_ORIGIN`) and sign in as `admin` with `change-me-please-0123`. The dashboard asks
for a new password at once. `kernels.example.yaml` lists the kernel to watch: a kernel on this computer
at port 8080 with the development admin token.

## Set up a kernel for the dashboard

1. Kernel **v1.7.0 or later**.
2. An admin token for the dashboard. Give it a name of its own and these scopes (or `*`):
   `read`, `metrics`, `actor:assert`, and for the changes that you want to allow: `flags:write`,
   `policy:write`, `events:write`, `workflows:read`, `workflows:write`, `runners:read`, `limits:write`,
   `log:write`, `tokens:read`, `tokens:write`, `keys:read`, `keys:write`.
   Add `log:read` if you want kernel log lines on the Logs page. It is optional. It needs kernel **v1.8.0 or later**.

   `actor:assert` lets the dashboard tell the kernel which person made a change. The kernel then writes
   `on_behalf_of` in its audit log. A token without this scope cannot name a person.
3. Put the admin API on its own address with TLS, and ask for a client certificate:

   ```sh
   KERNEL_ADMIN_ADDR=10.0.1.11:8443
   KERNEL_TLS_CERT=/etc/kernel/tls.pem
   KERNEL_TLS_KEY=/etc/kernel/tls-key.pem
   KERNEL_TLS_CLIENT_CA=/etc/kernel/dashboard-ca.pem   # the CA that signed the dashboard's certificate
   KERNEL_ADMIN_TOKENS_FILE=/etc/kernel/admin-tokens.json
   ```

   The kernel reads admin tokens only from this file. It ignores `KERNEL_ADMIN_TOKEN`. An entry for the
   dashboard (`token` needs 16 or more characters, `expires` is optional):

   ```json
   [
     {
       "name": "dashboard",
       "token": "<a long random secret>",
       "scopes": ["read", "metrics", "actor:assert", "flags:write", "policy:write", "events:write",
                  "workflows:read", "workflows:write", "runners:read", "limits:write", "log:read",
                  "log:write", "tokens:read", "tokens:write", "keys:read", "keys:write"],
       "expires": "2027-12-31"
     }
   ]
   ```

   See [Admin tokens file](https://gopcorn.github.io/operate/admin-api/#admin-tokens-file).

## Log queries

The **Query** field of the Logs page takes a small version of the Logging query language of Google Cloud:

| Write | To find |
| --- | --- |
| `severity>=WARNING` | Warnings and errors. The order is DEBUG, INFO, WARNING, ERROR. |
| `feature="orders"`, `kernel!=eu-2` | The whole value. Upper and lower case are the same. |
| `message:"timeout"`, `attrs.err:*` | A part of the value. `:*` finds entries that have the field. |
| `message=~"^ledger"`, `!~` | A regular expression (RE2). |
| `status>=500 AND duration_ms>1000` | Numbers, and `timestamp>="2027-01-31T15:04:05Z"`. |
| `severity=(ERROR OR WARNING)` | One of the values. |
| `NOT source=log`, `-source=log` | Everything else. |
| `"ledger down"` | Text anywhere in the entry. |

`AND`, `OR` and `NOT` are in capitals, and `OR` binds before `AND`. The fields are `severity`, `source` (`log`, `call`, `kernel`,
`dashboard`), `kernel`, `feature`, `op`, `message`, `request_id`, `trace_id`, `actor`, `status`, `duration_ms`, `timestamp` and
`attrs.NAME`. A query searches what the dashboard has: the newest 200 log lines of each process, not the whole log file.

### Log lines of a features process

Features that run in their own process do not send their log lines to the kernel. Serve them on `GET /admin/logs` of that
process (the shop example has the code: `internal/featurelog`), and name the address under `feature_logs` in the kernels file,
as in `kernels.example.yaml`. Use HTTPS. When a process does not answer, the page says so.

## The secure channel to the kernels

The dashboard talks to each kernel over **mutual TLS plus an admin token**:

- it checks the kernel's certificate against `ca_file`,
- it shows its own certificate (`client_cert`, `client_key`), which the kernel checks against
  `KERNEL_TLS_CLIENT_CA`. The pair is read again at each connection, so a renewed certificate needs no restart,
- and it sends the admin token of that kernel.

The tokens are stored in the dashboard's database **encrypted** (AES-256-GCM, each one bound to the
name of its kernel) with `DASHBOARD_SECRET_KEY`, which is never stored there. An `http://` kernel address
is refused unless the kernel says `insecure_plain_http: true`, which is for development.

## Settings

The dashboard is set with environment variables. Any `NAME_FILE` variable reads the value from a file.

| Variable | Meaning |
| --- | --- |
| `DATABASE_URL` | PostgreSQL. **Required.** The dashboard creates its tables and migrates them itself. |
| `DASHBOARD_SECRET_KEY` (`_FILE`) | 32 bytes as 64 hex characters or base64: `openssl rand -hex 32`. **Required.** Keep it. Without it the stored kernel tokens cannot be opened. |
| `DASHBOARD_ORIGIN` | The address people open, for example `https://dashboard.example.com`. **Required** (unless `DASHBOARD_DEV=true`). Passkeys and the checks on forms use it. |
| `DASHBOARD_RP_ID` | The host name for passkeys. The default is the host of the origin. It cannot be an IP address. |
| `DASHBOARD_ADDR` | Where to listen. Default `:8090`. |
| `DASHBOARD_TLS_CERT`, `DASHBOARD_TLS_KEY` | Serve HTTPS. Without them put the dashboard behind a proxy that does, with an `https://` origin. |
| `DASHBOARD_TRUSTED_PROXIES` | Addresses or networks of your proxy. Only then is `X-Forwarded-For` read, from the right, for the address in logs and sign-in limits. |
| `DASHBOARD_KERNELS_FILE` | A YAML file with the kernels, as in `kernels.example.yaml`. |
| `DASHBOARD_KERNELS` | `name=https://host:port,...`. The token of a kernel is in `DASHBOARD_KERNEL_TOKEN_<NAME>` (or `_FILE`), with the name in capitals and `-` changed to `_`. |
| `DASHBOARD_KERNEL_CA`, `DASHBOARD_CLIENT_CERT`, `DASHBOARD_CLIENT_KEY` | The CA and the client certificate for every kernel that does not set its own. |
| `DASHBOARD_ADMIN_USER` | The first admin. Default `admin`. |
| `DASHBOARD_ADMIN_PASSWORD` (`_FILE`) | The password of the first admin. Used only when the database has no users. It must be changed at the first sign in. |
| `DASHBOARD_SESSION_IDLE`, `DASHBOARD_SESSION_MAX` | Sign out after this long without use (default `30m`) and at the most (default `12h`). |
| `DASHBOARD_PASSWORD_BLOCKLIST` | A file with more passwords to refuse (for example a list of leaked passwords), one on a line. |
| `DASHBOARD_HISTORY`, `DASHBOARD_HISTORY_DAYS` | `off` to keep no history; days of one minute detail (default 30). |
| `DASHBOARD_DEV` | `true` for a trial on your computer: plain HTTP and cookies without the `Secure` flag. |

The kernels in the file or the list are the truth: the registry in the database is made equal to them
at each start.

## People

- The first admin comes from the config and **must change the password** at the first sign in.
- An admin adds users (**Users**) with a password of their own or a generated one. Each person must
  change it at the first sign in. An admin can reset a password, which gives a one-time password again.
- **viewer** reads. **operator** also changes features, the log level and the policy, sends events again and
  controls workflows. **admin** also manages users, revokes tokens and keys, and changes limits.
- Passwords are hashed with argon2id, need 12 characters, and are checked against common passwords
  (and your own list). There is no forced rotation. After 5 failed sign-ins in a row, a user name is locked,
  for twice as long each time, up to an hour. An address is limited too.
- **Passkeys**: add them in **Account**. A passkey signs you in with your device (user verification is
  required), and you can still use your password.
- Locked out of every admin account? On the machine that runs the dashboard, with the same
  environment: `dashboard reset-admin [user]` prints a one-time password and makes the user an enabled admin.
- Sessions live in the database, are cookies with `HttpOnly`, `Secure` and `SameSite=Strict`, and every
  form carries a token. Changing your password ends your other sessions.

Everything that people do (sign-ins, changes, user changes) goes to the **Audit** page.

## Changes to the kernels

Each change has a typed form on the page of the data that it changes. You do not type JSON, except the payload
of a workflow signal. The dashboard builds the body and sends it to the kernels that you tick.

- **Log level** and **Reload policy** (Settings › Runtime) go at once. A toast tells the result.
- **Rate limits** (Settings › Runtime) go through a review. The review shows the old and the new value of each
  setting, the kernels and your name. Nothing goes to a kernel before you click **Confirm**.
- **Send events again** (Events) and **Send a signal** (Workflows) show the answer of each kernel.
- **End a workflow** (Workflows) and **Revoke** (Tokens, API keys) need the name typed again. The dashboard refuses
  to revoke the token that it uses itself.
- The danger zone of Settings › Runtime links to the changes that you cannot undo.

Each kernel writes your name in its audit log, and the dashboard writes the change in its own. The old Actions page
redirects to Settings › Runtime. The [admin API reference](https://gopcorn.github.io/operate/admin-api/) tells what
each change does.

## What to know

- **One dashboard instance** is the supported setup. The database makes it possible to run more later,
  but each instance would keep its own streams, so history would be written by all of them.
- Pages of the admin API data (alerts, storage, events and so on) refresh every 5 seconds. The fleet,
  one kernel, features, failed calls and kernel audit events are live.
- A **silence** of an alert hides the warning in the dashboard only. The kernel still fires it.
- A kernel keeps 200 failed calls and 1,000 audit events. The dashboard shows what arrived while it was connected.
- The dashboard stores no request bodies and no error text.

## Build and test

```sh
make test          # the tests that need PostgreSQL skip themselves without DASHBOARD_TEST_DATABASE_URL
make db            # a PostgreSQL for the tests, on port 55432
make build
```
