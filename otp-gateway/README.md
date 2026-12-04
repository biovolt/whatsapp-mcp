# otp-gateway

Sends a 6 digit one-time code to a phone over WhatsApp (through the local
whatsapp-bridge) and checks the code later. A cPanel website calls it over the
internet. It runs on the bridge host next to `whatsapp-bridge`.

Status of the Cloudflare facts below: each one cites the Cloudflare docs page
it came from (fetched 2026-12-04). Anything the docs did not confirm says
"not verified".

## What it does

- `POST /v1/otp/send` with `{"phone": "...", "client_ip": "..."}`. Returns
  `{"request_id": "..."}`. The code goes to the phone by WhatsApp. Before
  sending, it asks the bridge (`POST /api/check-number` with `{"phone":"<digits>"}`,
  answers `{"on_whatsapp":true|false}`) whether the number is on WhatsApp, so the
  bridge must be updated before this gateway is.
- `POST /v1/otp/verify` with `{"request_id": "...", "code": "..."}`. Returns
  `{"valid": true|false}`. An unknown, expired or used `request_id` gives
  `{"valid":false}` (never 404).
- `GET /healthz` returns 200.

Error codes (JSON `{"error": "<code>"}`): `unauthorized` 401, `invalid_request`
400, `invalid_phone` 400, `rate_limited` 429 (with `retry_after` seconds),
`request_too_large` 413 (body over 4096 bytes), `method_not_allowed` 405,
`send_failed` 502 (bridge down or slow, or the WhatsApp lookup failed, including
when WhatsApp leaves the number out of its reply), `not_on_whatsapp` 400 (the number has
no WhatsApp; nothing is sent; at most 10 of these per hour in total, see below), `internal_error` 500.

A failed lookup (`send_failed`) only uses up the global hourly limit. It does not
count against the per-phone or per-IP limits.

A `not_on_whatsapp` reply has its own shared budget of 10 per hour
(`OTP_LIMIT_NOT_ON_WA_1H`), counted over all visitors together. It does not use
up the global send limit, the per-phone limits or the per-IP limit. When that
budget is full, the reply is `rate_limited` 429 with `retry_after` seconds
instead, and nothing is counted. Numbers that are on WhatsApp are never held
back by this budget.

A new send for the same phone makes the older `request_id` stop working. A
code lives 5 minutes (`OTP_TTL`), is killed after 5 wrong tries, and is deleted
on success. Only a hash of the code is kept, in memory. A restart forgets all
pending codes.

### The three security layers

1. Cloudflare Access: a Service Auth policy on the public hostname. A request
   without the service token headers never reaches the bridge host.
2. HMAC signature: every request carries `X-Timestamp`, `X-Nonce` and
   `X-Signature`. The gateway refuses a bad signature, a timestamp more than
   300 s off, and a reused nonce, with `401 {"error":"unauthorized"}`.
3. Limits: per phone 3 per 15 min and 10 per 24 h, per client IP 10 per hour (IPv6 counts per /64),
   200 sends per hour overall, and 10 "not on WhatsApp" answers per hour overall (a separate budget, `OTP_LIMIT_NOT_ON_WA_1H`, default 10). Phones must start with an allowed prefix (default 27).

The gateway only listens on `127.0.0.1` (it refuses to start otherwise). The
tunnel is the only way in.

## Settings (`/etc/otp-gateway.env`)

| Name | Default | Rule |
|---|---|---|
| `OTP_LISTEN` | `127.0.0.1:8090` | must start with `127.0.0.1:` |
| `OTP_SIGNING_SECRET` | none | required, at least 32 bytes |
| `OTP_BRIDGE_URL` | `http://127.0.0.1:8080` | |
| `OTP_MESSAGE_TEMPLATE` | none | required, must contain `{code}` |
| `OTP_DEFAULT_COUNTRY` | `27` | digits |
| `OTP_ALLOWED_PREFIXES` | `27` | comma-separated digits |
| `OTP_TTL` | `5m` | Go duration |
| `OTP_MAX_ATTEMPTS` | `5` | positive integer |
| `OTP_LIMIT_PHONE_15M` | `3` | positive integer |
| `OTP_LIMIT_PHONE_24H` | `10` | positive integer |
| `OTP_LIMIT_IP_1H` | `10` | positive integer |
| `OTP_LIMIT_GLOBAL_1H` | `200` | positive integer |
| `OTP_LIMIT_NOT_ON_WA_1H` | `10` | positive integer |

## Install on the bridge host

The unit runs as user `whatsapp`, the same user as `whatsapp-bridge`
(install.sh sets `SERVICE_USER=whatsapp`). Run as root on the bridge host (git runs as `whatsapp`, which owns the checkout; git as root
would fail with "dubious ownership"):

```
cd /opt/whatsapp/whatsapp-mcp
runuser -u whatsapp -- git pull --ff-only
cp otp-gateway/otp-gateway.env.example /etc/otp-gateway.env
chmod 600 /etc/otp-gateway.env
nano /etc/otp-gateway.env        # set OTP_SIGNING_SECRET and OTP_MESSAGE_TEMPLATE
```

`OTP_SIGNING_SECRET` is empty in the example on purpose: the gateway refuses to
start while it is empty, shorter than 32 bytes, or contains `REPLACE`.

The env file holds the signing secret and is read by systemd as root, so
`chmod 600` with owner root is right. Make the secret with
`openssl rand -hex 32`.

Build once and start:

```
cd /opt/whatsapp/whatsapp-mcp/otp-gateway
runuser -u whatsapp -- env CGO_ENABLED=0 /usr/local/go/bin/go build -buildvcs=false -o otp-gateway .
cp otp-gateway.service /etc/systemd/system/otp-gateway.service
systemctl daemon-reload
systemctl enable --now otp-gateway
curl -s http://127.0.0.1:8090/healthz
```

The last command prints `{"ok":true}`. If the service does not start:
`journalctl -u otp-gateway -n 30 --no-pager`.

The unit has `StartLimitIntervalSec=60` and `StartLimitBurst=5`. After a crash
loop, `systemctl restart otp-gateway` (also from `update.sh`) is refused until
the interval has passed. Run `systemctl reset-failed otp-gateway`, then start
it again. (systemd.unit: "systemctl reset-failed will cause the restart rate
counter for a service to be flushed".)

After this, `/opt/whatsapp/whatsapp-mcp/update.sh` also pulls, rebuilds and
restarts the gateway (it does so only when the `otp-gateway` unit exists) and
fails with the last 30 log lines if `/healthz` does not return 200.

## Cloudflare setup

Do these in order. Create the service token and the Access application before the tunnel route, so
the hostname is never public without Access (Cloudflare recommends this order:
https://developers.cloudflare.com/cloudflare-one/access-controls/applications/http-apps/self-hosted-public-app/ ).

Plan note: whether the Zero Trust free plan includes service tokens is
not verified. The service token page
(https://developers.cloudflare.com/cloudflare-one/access-controls/service-credentials/service-tokens/)
and https://www.cloudflare.com/plans/zero-trust-services/ do not say.
Check the plan limits in your dashboard before relying on it.

### 1. Move the domain's DNS to Cloudflare

Not verified. This was not looked up in the docs. Use Cloudflare's own
"add a site" flow in the dashboard. The domain must be an active zone in your
account (the Access application page says the domain "must belong to an active
zone in your account").

### 2. Install cloudflared on the bridge host

Debian or Ubuntu, from https://pkg.cloudflare.com/index.html ("Any Debian Based
Distribution", stable):

```
sudo mkdir -p --mode=0755 /usr/share/keyrings
curl -fsSL https://pkg.cloudflare.com/cloudflare-main.gpg | sudo tee /usr/share/keyrings/cloudflare-main.gpg >/dev/null
echo 'deb [signed-by=/usr/share/keyrings/cloudflare-main.gpg] https://pkg.cloudflare.com/cloudflared any main' | sudo tee /etc/apt/sources.list.d/cloudflared.list
sudo apt-get update && sudo apt-get install cloudflared
```

(https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/downloads/
points to that repository.)

### 3. Create the tunnel and run it as a service

From https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/get-started/create-remote-tunnel/ :

1. In the Cloudflare dashboard go to **Networking** > **Tunnels**.
2. Select **Create Tunnel** and name the tunnel.
3. Choose your operating system, then copy the installation command and run it
   in a terminal on the bridge host.

The service install command with a token is
`sudo cloudflared service install <TOKEN>`. This exact form is shown on
https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/configure-tunnels/remote-tunnel-permissions/
(in the token rotation steps). The create-tunnel page itself only says to copy
the command the dashboard shows, so prefer the dashboard's command. Run it on
the bridge host, not on your laptop.

### 4. Create the service token

From https://developers.cloudflare.com/cloudflare-one/access-controls/service-credentials/service-tokens/ :

1. Go to **Zero Trust** > **Access controls** > **Service credentials** >
   **Service Tokens**, then select **Create Service Token**.
2. Copy the Client ID and the Client Secret. The docs say: "This is the only
   time Cloudflare Access will display the Client Secret." If you lose it you
   must make a new token.

Callers send these two headers on every request (same service token page):

```
CF-Access-Client-Id: <CLIENT_ID>
CF-Access-Client-Secret: <CLIENT_SECRET>
```

The PHP client already sends them from the config file.

### 5. Create the Access application and its Service Auth policy (before the route)

From https://developers.cloudflare.com/cloudflare-one/access-controls/applications/http-apps/self-hosted-public-app/ :

1. Go to **Zero Trust** > **Access controls** > **Applications**.
2. Select **Create new application**.
3. Select **Self-hosted and private**.
4. Select **Add public hostname** and choose the **Domain** (and the
   subdomain, for example `otp`). The domain must be in an active zone in your
   account.
5. Under **Access policies**, add a policy and set its action to
   **Service Auth**. From the service token page: "Make sure to set the policy
   action to Service Auth; otherwise, Access will prompt for an identity
   provider login." Add an Include rule that selects the token from step 4
   (the **Service Token** selector).
6. In the **Additional settings** tab there is a setting named **401 Response
   for Service Auth policies**. The docs say it returns a `401` when a request
   lacks a valid service token. Turn it on if you want that.
7. Select **Create**.

Not verified: the dashboard menu path for managing reusable policies on their
own (the policies page,
https://developers.cloudflare.com/cloudflare-one/access-controls/policies/ ,
does not give one). Create the policy from the application page as above.

### 6. Add the public hostname route to the tunnel

From the create-remote-tunnel page (URL in step 3):

1. Select your tunnel from **Networking** > **Tunnels**, then open the
   **Routes** tab.
2. Select **Add route**, then **Published application**.
3. Enter the subdomain and select the **Domain** (the same as in step 5).
4. In **Service URL** enter `http://127.0.0.1:8090`.
5. Select **Add route**.

The docs call this a "published application route". Older material calls it a
"public hostname". The label **Published application** is the one on the
current page.

### Optional: only allow the cPanel server's IP

The policies page lists an **IP ranges** selector (IPv4 and IPv6, CIDR) but
does not say which policy actions accept it. Whether a Service Auth policy can
also require the cPanel server's IP is not verified. Do not rely on it until
you have tried it and run the three checks below.

### What Cloudflare returns without a valid token

The docs say the **401 Response for Service Auth policies** setting returns a
`401` when a request lacks a valid service token. What a request gets with that
setting off is not verified (the service token page does not state it, and says
an Access prompt for an identity provider login appears if the action is not
Service Auth). So check with the live test below and do not assume a status
code.

## Upload to cPanel

1. Upload `otp-gateway/php/otp-client.php` to the website, for example next to
   the form. Do not upload `test-otp-client.php`.
2. Copy `otp-config.example.php` to a path outside `public_html`, for example
   `/home/CPANELUSER/otp-config.php`, and fill in:
   - `base_url`: `https://otp.your-domain.example` (the hostname from step 5)
   - `cf_client_id`, `cf_client_secret`: from step 4
   - `signing_secret`: the same value as `OTP_SIGNING_SECRET` on the bridge host
3. `chmod 600` the config file. Never commit it. That only keeps the secrets
   private if PHP runs as the cPanel user (not verified for your host). If PHP
   runs as another user, `600` would stop PHP reading the file: use `640` with
   the web server's group, or ask the host how PHP is run.

Sample use in a form handler (PHP 7.4 or 8, curl extension needed). Send and
verify are two separate steps of the form, and the phone that was sent the code
is stored in the session so only that phone is registered after the code checks
out.

```php
<?php
define('OTP_CONFIG_PATH', '/home/CPANELUSER/otp-config.php');
require __DIR__ . '/otp-client.php';

session_start();

if (isset($_POST['phone'])) {
    // Send step: the user typed a phone number.
    $res = otp_send($_POST['phone']);
    if ($res['ok']) {
        $_SESSION['otp_request_id'] = $res['request_id'];
        $_SESSION['otp_phone'] = $_POST['phone'];
        // show the "enter your code" form
    } else {
        // $res['error'] is one of: invalid_phone, not_on_whatsapp (tell the
        // visitor to check the number: it is not on WhatsApp), rate_limited
        // (see $res['retry_after'] seconds), send_failed, unauthorized,
        // invalid_request, request_too_large, internal_error, unavailable
    }
} elseif (isset($_POST['code'], $_SESSION['otp_request_id'], $_SESSION['otp_phone'])) {
    // Verify step: the user typed the code.
    $phone = $_SESSION['otp_phone'];
    if (otp_verify($_SESSION['otp_request_id'], $_POST['code'])) {
        unset($_SESSION['otp_request_id'], $_SESSION['otp_phone']);
        // register $phone and ONLY $phone, never a phone from this request
    }
}
```

`unavailable` is the client's own code for a network failure or an unexpected
reply. The client sends `$_SERVER['REMOTE_ADDR']` as `client_ip`. If the site
sits behind a proxy, that is the proxy's address and the per-IP limit then
applies to all visitors together.

## Live checks

Run these after install. Replace `otp.your-domain.example` with the real
hostname.

### A. On the bridge host, direct to the gateway, signed

This builds the signature the same way the code does:
HMAC-SHA256 over `ts \n nonce \n METHOD \n path \n body`, lowercase hex.
Use your own phone number. This sends a real WhatsApp message.

```
S='PASTE_OTP_SIGNING_SECRET'; TS=$(date +%s); N=$(openssl rand -hex 16); B='{"phone":"0821234567","client_ip":"203.0.113.7"}'; SIG=$(printf '%s\n%s\n%s\n%s\n%s' "$TS" "$N" POST /v1/otp/send "$B" | openssl dgst -sha256 -hmac "$S" | awk '{print $NF}'); curl -s -i -m 20 -X POST http://127.0.0.1:8090/v1/otp/send -H 'Content-Type: application/json' -H "X-Timestamp: $TS" -H "X-Nonce: $N" -H "X-Signature: $SIG" --data "$B"
```

Expect `HTTP/1.1 200` and `{"request_id":"..."}`, and the code arrives on the
phone. The signature recipe was checked against the shared test vector
(secret `test-secret-0123456789abcdef0123456789`, ts `1700000000`, nonce
`n0nce123`): it gives `7e88a2ae70799e4eeb9b99b511751f30677680b0ab269581d3aee3a03b44d1ea`.

Number not on WhatsApp: run the same command with a number that has no
WhatsApp (use a number you know is not registered). Expect `HTTP/1.1 400` and
`{"error":"not_on_whatsapp"}`, and no message sent.

The secret is on the `openssl` command line, so any other user logged in to
the bridge host could read it with `ps` while the command runs. Use this only while you
are the only person logged in. (A form that reads the key from a file was not
checked against Debian's openssl, so it is not offered.)

Do not paste the secret into shell history you keep. Clear it afterwards
(`history -c`) or put a space before the command if your shell ignores
space-prefixed lines.

### B. From the internet (any machine)

1. No Access headers. Cloudflare must refuse; the request must not reach the
   gateway (look in `journalctl -u otp-gateway`: no new line).

   ```
   curl -s -i -m 20 -X POST https://otp.your-domain.example/v1/otp/send --data '{}'
   ```

   The exact status is not verified in the docs (see above). The check is that
   it is not a gateway reply, and nothing appears in the gateway log.

2. Access headers, bad signature. Expect `401` with `{"error":"unauthorized"}`
   from the gateway.

   ```
   curl -s -i -m 20 -X POST https://otp.your-domain.example/v1/otp/send -H 'CF-Access-Client-Id: <CLIENT_ID>' -H 'CF-Access-Client-Secret: <CLIENT_SECRET>' -H 'X-Timestamp: 1700000000' -H 'X-Nonce: n0nce12345678901' -H 'X-Signature: 00' --data '{}'
   ```

3. Access headers, a path that does not exist. Expect `404` from the gateway.

   ```
   curl -s -i -m 20 https://otp.your-domain.example/api/send -H 'CF-Access-Client-Id: <CLIENT_ID>' -H 'CF-Access-Client-Secret: <CLIENT_SECRET>'
   ```

### C. From cPanel, with a temporary test page

1. Upload `otp-client.php` and a file `otp-test.php` next to it:

   ```php
   <?php
   define('OTP_CONFIG_PATH', '/home/CPANELUSER/otp-config.php');
   require __DIR__ . '/otp-client.php';
   header('Content-Type: text/plain');
   if (isset($_GET['phone'])) {
       var_dump(otp_send($_GET['phone']));
   } elseif (isset($_GET['id'], $_GET['code'])) {
       var_dump(otp_verify($_GET['id'], $_GET['code']));
   }
   ```

2. Open `https://your-site.example/otp-test.php?phone=0821234567`. Expect
   `'ok' => true` and a `request_id`; the code arrives on the phone.
3. Open `https://your-site.example/otp-test.php?id=<request_id>&code=<code>`.
   Expect `bool(true)`. Opening it again gives `bool(false)` (code is used).
4. Delete `otp-test.php` from the server straight away. It lets anyone send
   WhatsApp messages while it exists.
