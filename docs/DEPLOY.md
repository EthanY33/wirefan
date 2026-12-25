# wirefan deployment runbook

Linear, copy-pasteable runbook for getting wirefan from "I just rented a
server" to a public `wss://` URL with TLS. Target: a **fresh Ubuntu 24.04
LTS VPS** with SSH and a public IPv4, on **amd64 or arm64**. Any provider
that rents you that works: Hetzner, DigitalOcean, Oracle Cloud, Lightsail,
Vultr. Nothing below touches a provider API.

Placeholder used throughout: `wirefan.example.com`. Substitute your real
hostname.

## What cannot run this (read before renting anything)

**Vercel, Netlify, Cloudflare Pages, GitHub Pages, and other serverless or
static hosts cannot run wirefan.** The reasons are structural, not
configuration problems:

- wirefan is one long-lived process holding thousands of open WebSocket
  connections. Serverless platforms run short-lived request handlers and
  kill anything that lingers.
- API keys live in a SQLite file on local disk. Serverless filesystems are
  ephemeral or read-only, so the keys would vanish on every cold start.
- Fanout state (channels, subscriptions) is in-process memory shared by all
  connections. That requires every client to hit the same single process,
  the opposite of what serverless scaling does.

You need a plain Linux box where a systemd service can run indefinitely.
A single-vCPU VPS is enough to start: `docs/BENCHMARKS.md` records
measured behavior with the server capped at one CPU of quota
(`docker run --cpus=1`). Those runs set a generous 6 GB memory limit,
so they say nothing about how little memory wirefan needs. What an idle
connection costs has not been published yet;
[Idle connections](BENCHMARKS.md#idle-connections) has the commands that
measure it. Caddy holds a TLS connection for each of the same clients on
the same box, and its memory comes on top and is not part of that
measurement. The smallest tier your provider sells is the natural
starting point.

Three facts the whole runbook leans on:

- **`--allowed-origins` is required.** wirefan refuses to start without it,
  and refuses `*`, or any other pattern that matches every origin (such as
  `https://*`), outside `--dev`.
- **The admin token is a file, not a log line.** On first boot wirefan
  writes a token to `/var/lib/wirefan/admin.token` (mode 0600) and reuses
  it on every later boot. It is never printed or logged.
- **The admin listener is separate from the public one.** `/v1/keys`,
  `/metrics`, and `/debug/pprof/*` live on `--admin-addr`
  (`127.0.0.1:6060`), which Caddy never exposes. Key minting and metric
  scraping happen from the host itself.

---

## 1. What to buy

- **A VPS**: Ubuntu 24.04 LTS image, 1 vCPU or more (see the memory note
  above), amd64 or arm64, public IPv4, SSH key auth. Examples that fit:
  Hetzner CX22,
  DigitalOcean Basic Droplet, Oracle Always Free A1, Lightsail 1 GB,
  Vultr Cloud Compute, Google Cloud e2-micro (the live demo runs on one).
  On the e2-micro, Google's free tier covers one instance in `us-west1`,
  `us-central1` or `us-east1` with a **Standard** persistent disk of up to
  30 GB; the console's default "Balanced" disk is billed. The demo box
  also carries a 1 GB swap file as headroom next to its 1 GB of RAM.
- **A domain** (or a subdomain on one you own). Caddy gets a free
  Let's Encrypt certificate for it automatically; no cert purchase.

Create an SSH keypair if you don't have one:

```bash
ssh-keygen -t ed25519 -f ~/.ssh/wirefan_vps
```

Give the provider the public key at instance creation, then:

```bash
ssh -i ~/.ssh/wirefan_vps ubuntu@<public-ip>   # user may be root/debian/etc. depending on provider
```

---

## 2. DNS

At your DNS provider, add an **A record** pointing your hostname at the
VPS:

```
wirefan.example.com  A  <public-ip>
```

If your DNS provider is Cloudflare, you have a choice here:

- **DNS only (gray cloud)** keeps the direct-to-origin setup this runbook
  documents. Caddy does its ACME challenge and clients connect straight to
  the VPS. This is the simpler default; the rest of the runbook assumes it.
- **Proxied (orange cloud)** puts Cloudflare's network in front of the
  origin: DDoS absorption, WAF, and the origin IP hidden from the public
  DNS answer. This changes TLS, the firewall, and one wirefan setting that
  causes an outage if missed. Do NOT just flip the cloud orange; follow
  **Appendix C** instead.

Verify before proceeding (Caddy cannot get a certificate until this
resolves):

```bash
dig +short wirefan.example.com
# expect: <public-ip>
```

---

## 3. Firewall

Three inbound TCP ports: **22** (SSH), **80** (ACME challenge + redirect),
**443** (TLS, where WebSockets live). Everything else stays closed. The
admin listener (`127.0.0.1:6060`) and the plaintext app listener
(`127.0.0.1:8080`, reached only through Caddy) bind IPv4 loopback and
need no firewall rule.

Two layers to check:

**Provider firewall / security group / security list.** Most providers
block inbound by default (Oracle and Lightsail do; Hetzner and Vultr
default open). In the provider console, allow inbound TCP 22, 80, 443 from
`0.0.0.0/0`.

**Host firewall (ufw), on the server:**

```bash
sudo ufw allow 22/tcp
sudo ufw allow 80/tcp
sudo ufw allow 443/tcp
sudo ufw enable
sudo ufw status
```

(If you are going Cloudflare-proxied per Appendix C, these open-world 80
and 443 rules get replaced in C.3; set them up as above first so the
initial provisioning in step 5 works, then tighten.)

---

## 4. Get a release binary

CGO note: wirefan's SQLite driver requires cgo, so binaries are
platform-specific. Releases ship `linux/amd64` and `linux/arm64` binaries
built natively on Ubuntu 24.04 runners, so they link the runner's glibc
and match an Ubuntu 24.04 target; the release workflow's smoke-test step
prints `ldd --version` so the exact glibc is on record in every build
log.

Every option below leaves the binary in your home directory on the
server under the release's own name, `wirefan_<version>_linux_<arch>`
(for example `wirefan_v1.0.0_linux_amd64`), and the later steps refer to
it by that name. Set the two parts once in each shell you run the
snippets in, laptop or server:

```bash
VER=v1.0.0    # the release tag you are deploying
ARCH=amd64    # the SERVER's arch: amd64 if its `uname -m` prints x86_64, arm64 if aarch64
```

**Option A: download from a GitHub release** (on the server). Binaries
are attached from `v1.0.0` onward; the `v0.1.0` and `v0.2.0` releases
carry none, so for those tags these URLs return 404 and Option B is the
path:

```bash
cd ~
curl -fL -o wirefan_${VER}_linux_${ARCH} \
    https://github.com/EthanY33/wirefan/releases/download/${VER}/wirefan_${VER}_linux_${ARCH}
curl -fL -o SHA256SUMS \
    https://github.com/EthanY33/wirefan/releases/download/${VER}/SHA256SUMS
sha256sum -c --ignore-missing SHA256SUMS
# expect: wirefan_v1.0.0_linux_amd64: OK
```

**Option B: build locally and copy up.** From a checkout of the tag on a
machine with Docker. `make release-local` writes
`dist/wirefan_<version>_linux_amd64`, `dist/wirefan_<version>_linux_arm64`
and `dist/SHA256SUMS`, the same names the release workflow uses, where
`<version>` is `git describe --tags --always --dirty`: exactly the tag on
a clean tag checkout. (Built from any other commit, the name carries the
describe output, such as `v1.0.0-3-gabc1234`; set `VER` to that.)

```bash
git checkout ${VER}
make release-local
scp -i ~/.ssh/wirefan_vps dist/wirefan_${VER}_linux_${ARCH} dist/SHA256SUMS ubuntu@<public-ip>:
# then on the server, in ~: sha256sum -c --ignore-missing SHA256SUMS
```

**Option C: build on the server** (needs ~1 GB RAM free, gcc, and Go
1.26 or newer). Ubuntu 24.04's `golang-go` package is Go 1.22, too old
for this module, so install the official build from
<https://go.dev/dl/> (any 1.26.x; 1.26.12 below). Alternatively keep a
distro Go of 1.21 or later and put `GOTOOLCHAIN=auto` in front of the
`go build` line: Go then downloads the toolchain `go.mod` asks for.

```bash
sudo apt-get install -y gcc git
sudo rm -rf /usr/local/go    # the official install replaces any previous one
curl -fL https://go.dev/dl/go1.26.12.linux-${ARCH}.tar.gz | sudo tar -C /usr/local -xz
export PATH=/usr/local/go/bin:$PATH
go version                   # expect: go version go1.26.12 linux/<arch>
cd ~ && git clone https://github.com/EthanY33/wirefan.git && cd wirefan
git checkout ${VER}
CGO_ENABLED=1 go build -trimpath -ldflags="-s -w -X main.version=${VER}" \
    -o ~/wirefan_${VER}_linux_${ARCH} ./cmd/wirefan
cd ~
```

Whichever option you used, confirm the binary runs on this server and is
the version you meant. `--version` works without any other flag:

```bash
chmod +x ~/wirefan_${VER}_linux_${ARCH}
~/wirefan_${VER}_linux_${ARCH} --version
# expect: wirefan v1.0.0 (go1.26.x, linux/amd64)
```

---

## 5. Provision

Copy the repo's `deploy/` directory to the server (skip if you cloned the
repo in Option C; its copy is `~/wirefan/deploy`):

```bash
scp -i ~/.ssh/wirefan_vps -r deploy ubuntu@<public-ip>:
```

On Windows, run that in Git Bash. The `scp` that comes with Windows drops the
execute permission of the scripts, and `sudo ./provision.sh` then ends with
`command not found`. If you have already used it, run
`chmod +x ~/deploy/*.sh` on the server.

If a script ends with `env: 'bash\r': No such file or directory`, the files have
Windows line endings. Git for Windows puts them into a checkout of v1.0.2 or
older, and updating the checkout leaves some of them. To remove them, run
`find ~/deploy -type f -exec sed -i 's/\r$//' {} +` on the server.

Then on the server, with `VER` and `ARCH` set as in step 4, one command:

```bash
cd ~/deploy    # Option C: cd ~/wirefan/deploy
sudo ./provision.sh --domain wirefan.example.com --binary ~/wirefan_${VER}_linux_${ARCH}
```

The script is idempotent (safe to re-run) and stops at the first error.
Re-runs rewrite the derived files (systemd unit, Caddyfile), saving a
`.bak` of any previous version they change, and restart wirefan so a
changed unit or binary takes effect; `/etc/wirefan/env` is never
overwritten. If the box hosts other Caddy sites, know that the Caddyfile
is wholly owned by this script: merge other sites back from the `.bak`.
It:

1. creates the `wirefan` system user (no shell, no home)
2. creates `/var/lib/wirefan` (admin token + SQLite db), `wirefan:wirefan`,
   mode 0700
3. installs `/etc/wirefan/env` from `.env.example` (mode 0600, never
   overwritten on re-run) and sets `WIREFAN_TRUSTED_PROXIES=127.0.0.1`,
   because Caddy proxies from loopback. Without that, wirefan's per-IP
   connection cap would attribute every connection to Caddy's IP and
   silently become a global 200-connection ceiling.
4. installs Caddy from its official apt repo
5. writes `/etc/caddy/Caddyfile` and `/etc/systemd/system/wirefan.service`
   with your domain substituted (public listener `127.0.0.1:8080`, which
   Caddy proxies to; admin listener `127.0.0.1:6060`), plus
   `/etc/systemd/system/caddy.service.d/harden.conf`, which drops the stock
   unit's `CAP_NET_ADMIN` and gives Caddy's admin API a private unix socket
   instead of `127.0.0.1:2019`
6. installs the binary at `/usr/local/bin/wirefan`
7. `systemctl enable wirefan`, restarts it if a binary is installed, and
   restarts Caddy either way so the new Caddyfile and drop-in replace
   Caddy's stock setup

It generates and prints no secrets. Caddy requests the Let's Encrypt
certificate as soon as it loads the new Caddyfile (the restart at the end
of the script), typically done well under a minute later, provided DNS
(step 2) and the firewall (step 3) are done; check with
`sudo journalctl -u caddy -n 50 --no-pager` and look for
`certificate obtained successfully`.

### The systemd sandbox

The unit gives wirefan no capabilities, a file system that is read-only
apart from `/var/lib/wirefan` and a private `/tmp`, only IPv4 and IPv6
sockets, and only the system calls an ordinary service needs.
`systemd-analyze security wirefan.service` rates a unit from 0 to 10, where
lower is better. With systemd 255, the version in Ubuntu 24.04, it gives:

| Unit | Score |
|---|---|
| up to 1.0.2 | 5.8 |
| after 1.0.2 | 1.3 |

The `systemd-unit` job in CI runs this unit under load on Ubuntu 24.04 and
fails if its score gets worse.

A server that is already set up keeps its old unit, because `deploy.sh`
(step 7) replaces only the binary. To get the new one, copy the current
`deploy/` directory to the server and run
`sudo ./provision.sh --domain wirefan.example.com` in it again. That keeps
the installed binary and saves the old unit as `wirefan.service.bak`. Changes
you made to the unit itself, such as added flags (step 10) or another
`--admin-addr` (step 9), have to be made again.

The run also replaces `/etc/caddy/Caddyfile` and saves the old one as
`Caddyfile.bak`. If you changed it, for example for Appendix C, make those
changes in the new file again and run `sudo systemctl reload caddy`. wirefan
and Caddy both restart, which disconnects every client.

The filter makes any other system call fail with `operation not permitted`.
If that error turns up in the log, turn the filter off with
`sudo systemctl edit wirefan`, and please open an issue:

```ini
[Service]
SystemCallFilter=
```

Then run `sudo systemctl restart wirefan`, which disconnects every client. A
running server keeps the filter it was started with.

---

## 6. Verify and mint the first API key

From your laptop:

```bash
curl -i https://wirefan.example.com/v1/health
# expect: HTTP/2 200, body: ok
curl -i https://wirefan.example.com/v1/ready
# expect: HTTP/2 200, body: ready (404 means the binary is older than this check)
```

If you use an uptime monitor, point it at `/v1/ready`. `/v1/health` only
says that the process is running. `/v1/ready` also fails when wirefan cannot
read its API keys, and while that lasts no new client can connect. It fails
too when reading them takes longer than a second (step 10).

Mint a key, on the server:

```bash
sudo /usr/local/bin/wirefan keys create --state-dir=/var/lib/wirefan --name=production-app
# expect: id      01...
#         secret  <64 hex characters>
```

The command asks the running wirefan, over the admin listener, which is
loopback-only by design. It needs `sudo` to read the admin token that wirefan
wrote on first boot. If you set `WIREFAN_ADMIN_TOKEN` in `/etc/wirefan/env`,
wirefan uses that token instead, so pass the variable on to the command:

```bash
sudo sh -c 'set -a; . /etc/wirefan/env; /usr/local/bin/wirefan keys create --name=production-app'
```

Releases up to v1.0.2 do not have `wirefan keys` and answer with an error
about `--allowed-origins`. With one of those, send the request yourself, as
"Requests to the admin API" below explains:

```bash
sudo sed 's/^/Authorization: Bearer /' /var/lib/wirefan/admin.token |
    curl -s -H @- -X POST http://127.0.0.1:6060/v1/keys \
    -H "Content-Type: application/json" \
    -d '{"name":"production-app"}'
# expect: {"id":"01...","name":"production-app","secret":"<hex>"}
```

The `secret` is shown **once**; store it in the config of your app server,
which needs it to sign tokens for `private-`/`presence-` channels
(`POST /v1/auth/sign`) and to publish without a WebSocket
(`POST /v1/publish`, which releases up to v1.0.2 do not have). Browsers
connect with the key `id` alone and must never get the secret. With the `id`
of this key a browser can publish as well. "A key that can only listen" below
shows how to prevent that. Keys persist in SQLite at
`/var/lib/wirefan/wirefan.db` and survive restarts and upgrades.

To list the keys, without their secrets, and to revoke one:

```bash
sudo /usr/local/bin/wirefan keys list --state-dir=/var/lib/wirefan
sudo /usr/local/bin/wirefan keys revoke --state-dir=/var/lib/wirefan <key-id>
# expect: revoked
```

(Up to v1.0.2: `GET /v1/keys` and `DELETE /v1/keys/<key-id>`, with the same
header as above.)

Revocation takes effect at once: new connections, sign requests and publishes
over HTTP with that key are refused with `401`, and sockets already open under
it are closed with WebSocket close code `1008`, reason `key revoked` (the
closes run in the background, so they can finish just after the command does).
To give a key a new secret and keep the key, see "Replace the secret of a key"
below.

End-to-end pub/sub check from your laptop:

1. Open `https://wirefan.example.com/?key=<key-id>` in two browser tabs.
2. In each tab: connect, then subscribe to the demo channel.
3. Publish in tab A; tab B receives it.

Or from a shell, on any machine that has a wirefan binary:

```bash
wirefan publish --url wss://wirefan.example.com --key <key-id> demo '{"hello":"world"}'
# expect: {"channel":"demo","data":{"hello":"world"},"id":"01...","type":"event"}
```

The command subscribes to the channel, publishes, and waits until the server
sends the message back to it. Exit status 0 means that it did. Otherwise the
command says why and exits with 1.

`wirefan tail` with the same `--url`, `--key` and channel prints every event
on the channel, one per line, until Ctrl-C.

For a `private-` or `presence-` channel, both commands also need the secret of
the key, in a variable, so that it does not show up in the process list. This
keeps it out of the shell history too:

```bash
read -rs WIREFAN_KEY_SECRET   # paste the secret, then press Enter
export WIREFAN_KEY_SECRET
```

Releases up to v1.0.2 have neither command.

The wire protocol for real clients is in `docs/PROTOCOL.md`.

### Requests to the admin API

`wirefan keys` does not cover everything that the admin listener can do. The
rest takes a request that you send with `curl`, on the server. The commands
below start with this line:

```bash
sudo sed 's/^/Authorization: Bearer /' /var/lib/wirefan/admin.token |
```

It hands the admin token to `curl -H @-` on standard input. In an argument of
`curl`, every user of the server could read it in the process list. The answer
`unauthorized` means that this was not the right token. Then use one of these
lines instead:

- If you set `WIREFAN_ADMIN_TOKEN` in `/etc/wirefan/env`, the token is there and
  not in `admin.token`. With Docker, put in the full path of the file that you
  gave to `--env-file`:

  ```bash
  sudo sh -c '. /etc/wirefan/env; echo "Authorization: Bearer $WIREFAN_ADMIN_TOKEN"' |
  ```

- If wirefan runs in Docker (Appendix A) without that variable, `admin.token` is
  in the container, here one named `wirefan`:

  ```bash
  docker cp wirefan:/var/lib/wirefan/admin.token - | tar -xOf - | sed 's/^/Authorization: Bearer /' |
  ```

### A key that can only listen

Everybody who opens a web page can read the key id in it. If that key has full
access, as the one above has, they can also publish to every channel they can
subscribe to, and your other visitors cannot tell those events from yours. If
the visitors of your page only have to listen, use two keys:

1. Make a key for the page that cannot publish. `wirefan keys create` has no
   option for that, so send the request yourself, on the server. "Requests to
   the admin API" above explains its first line:

   ```bash
   sudo sed 's/^/Authorization: Bearer /' /var/lib/wirefan/admin.token |
       curl -s -H @- -X POST http://127.0.0.1:6060/v1/keys \
       -H "Content-Type: application/json" \
       -d '{"name":"web-page","scopes":{"publish":false,"channel_prefixes":["public-news-","private-user-"]}}'
   # expect: {"id":"01...","name":"web-page","secret":"<hex>"}
   ```

   The page only gets the `id`. Nobody needs the secret of this key.
2. Make a key with full access for your app server, as above. It publishes
   with `POST /v1/publish` and signs the tokens for `private-` and `presence-`
   channels, which work on the connections of the page's key too.
3. If the page had a key with full access until now, revoke that key as soon as
   the page has the new `id` and the app server has a key of its own.

Keep the `id` of the app server's key out of everything that a browser loads,
not only its secret. Channel names belong to the whole server and not to a key,
so whoever knows the `id` of any key with full access can publish to every
channel that your page lets them read. That is also why the old key has to be
revoked: its `id` was public.

`channel_prefixes` lists how the names of the channels start that the key may
use. End each prefix with a separator, because `public-news` would allow
`public-newsletter` too. Leave the list out to allow every channel, or leave
`publish` out for a key that may publish to the channels in the list. Scopes
cannot be changed later, so make another key if you need other ones.
`wirefan keys list --json` shows the scopes of each key, and section 13.2 of
`docs/PROTOCOL.md` has the rules.

Releases up to v1.0.2 answer `400` to a request with `scopes`.

### Replace the secret of a key

A key can get a new secret and keep its `id`. The web page then stays as it is
and nobody is disconnected; only your app server needs the new secret.
`wirefan keys` has no command for this, so send the request yourself, on the
server. `wirefan keys list` shows the `<key-id>`. If you set
`WIREFAN_ADMIN_TOKEN` or use Docker, "Requests to the admin API" above has the
first line that you need instead.

**If you want to change it, and nothing has leaked:**

```bash
sudo sed 's/^/Authorization: Bearer /' /var/lib/wirefan/admin.token |
    curl -s -H @- -X POST "http://127.0.0.1:6060/v1/keys/<key-id>/rotate"
# expect: {"id":"01...","name":"production-app","secret":"<hex>","previous_valid_until":"2026-12-26T09:15:04.123Z"}
```

The new secret is shown **once**. The old one works for another 24 hours, until
`previous_valid_until`, so give your app server the new one before then.
`/rotate?grace=72h` makes that three days, and `720h` is the most. Do not
rotate again before the app server has the new secret. Only the last two secrets
of a key work, so the one it still uses would stop at once.

**If the secret has leaked,** whoever has it can publish to your channels and
let themselves into the private ones:

1. If a web page uses the `id` of this key, replace the secret with `?grace=0`,
   so that the leaked one stops now and not in 24 hours:

   ```bash
   sudo sed 's/^/Authorization: Bearer /' /var/lib/wirefan/admin.token |
       curl -s -H @- -X POST "http://127.0.0.1:6060/v1/keys/<key-id>/rotate?grace=0"
   # expect: {"id":"01...","name":"production-app","secret":"<hex>"}
   ```

   If the answer has a `previous_valid_until`, the leaked secret still works.

   If only your app server uses this key, as in "A key that can only listen",
   its `id` was not public and has leaked too, and with that alone anybody can
   still connect and publish. Make a new key for the app server instead, and
   revoke this one.
2. Give your app server the new secret, or the new key. Until it has that, it
   gets `401`, so it cannot publish and nobody new gets into a `private-` or
   `presence-` channel. Open connections and public channels carry on.
3. Then restart wirefan, also if you revoked the key:

   ```bash
   sudo systemctl restart wirefan
   ```

   Whoever had the secret can still be in a private channel. Replacing a secret
   closes no connection, and revoking a key closes only those opened with its
   `id`, while a token works on a connection opened with any key. The restart
   disconnects everybody and voids every token signed so far. Your visitors'
   clients reconnect and get new tokens from your app server.

   If this cannot wait for step 2, restart right after step 1 instead. Private
   channels then fail for everybody until your app server has the new secret.

Releases up to v1.0.2 answer `404` to this request.

---

## 7. Upgrade

Get the new binary and its checksum onto the server (step 4, with `VER`
set to the new tag), then:

```bash
sudo ~/deploy/deploy.sh ~/wirefan_${VER}_linux_${ARCH} ~/SHA256SUMS
```

(Option C builds have no `SHA256SUMS`; pass the digest instead:
`"$(sha256sum ~/wirefan_${VER}_linux_${ARCH} | awk '{print $1}')"`. With
an Option C checkout the script is `~/wirefan/deploy/deploy.sh`.)

`deploy.sh` verifies the SHA-256 (refusing on mismatch), stops the
service, snapshots the database, keeps the current binary at
`/usr/local/bin/wirefan.prev`, swaps in the new one, starts, and polls
`http://127.0.0.1:8080/v1/health` for up to 30 seconds. **If the health
check fails it automatically rolls back**: it restores the database
snapshot, puts the previous binary back, restarts, and exits non-zero.
The database is part of the rollback because a new version may migrate
the schema on its first start, and an older binary refuses to open a
database whose schema is newer than it knows.

The snapshot is `/var/lib/wirefan/wirefan.db.prev`, plus
`wirefan.db-wal.prev` and `wirefan.db-shm.prev` when those sidecars
existed at stop time. Each `deploy.sh` run replaces it. Otherwise state
carries over: the admin token and API keys stay in `/var/lib/wirefan`.
One behavior to know: subscribe tokens for `private-`/`presence-`
channels are signed with a per-process secret, so any restart invalidates
already-issued tokens; clients must fetch a fresh one from
`POST /v1/auth/sign` and reconnect.

To see which version is installed, run `/usr/local/bin/wirefan --version`.
By default, every start also logs it:
`sudo journalctl -u wirefan | grep 'wirefan starting'` shows lines ending in
`version=v1.0.0 go=go1.26.x`.

### Manual rollback

If a problem surfaces after a green health check, first find out whether
the upgrade migrated the database schema. Compare the `schema version`
line of the current database with that of the snapshot:

```bash
sudo /usr/local/bin/wirefan db check /var/lib/wirefan/wirefan.db
sudo /usr/local/bin/wirefan db check /var/lib/wirefan/wirefan.db.prev
```

(v1.0.0 to v1.0.2 do not have this command, but they all use the same
schema version.)

If there is a `wirefan.db-wal.prev` too, the database was not closed cleanly
before the upgrade, for example because wirefan was killed, and part of the
snapshot is in that file. The second command does not read it, and may even
say that there is no `keys` table. Copy the two files to `/root/old.db` and
`/root/old.db-wal`, and check `/root/old.db` instead.

In both cases below, first take out of the unit any flag from step 10 that
the older version does not have, because it would not start with it, and run
`sudo systemctl daemon-reload`.

**Same number:** the schema did not change and swapping the binary back
is enough. API keys minted since the upgrade are kept:

```bash
sudo ~/deploy/deploy.sh /usr/local/bin/wirefan.prev \
    "$(sha256sum /usr/local/bin/wirefan.prev | awk '{print $1}')"
```

This command both reads and rewrites `wirefan.prev` (the bad binary you
are rolling away from becomes the new `.prev`). It is safe because
`deploy.sh` copies the verified binary to a staging file before it
touches `wirefan.prev`.

**Different numbers:** the new version migrated the schema, so the
previous binary refuses the current database (it logs
`database schema version N is newer than this binary supports`) and the
database has to go back too. Do not use `deploy.sh` for this: it would
snapshot the migrated database over `wirefan.db.prev`, fail its health
check, and roll forward again. Restore by hand, as root (the state dir
is mode 0700):

```bash
sudo -i
systemctl stop wirefan
cd /var/lib/wirefan
mkdir -p /root/wirefan-migrated-db
for f in wirefan.db wirefan.db-wal wirefan.db-shm; do
    [ ! -f "$f" ] || cp -p "$f" /root/wirefan-migrated-db/
    rm -rf "$f"    # first, because cp would follow a link or copy into a directory left there
    [ ! -f "$f.prev" ] || cp -p "$f.prev" "$f"
done
install -m 0755 /usr/local/bin/wirefan.prev /usr/local/bin/wirefan
systemctl start wirefan
curl -fsS http://127.0.0.1:8080/v1/health    # expect: ok
exit
```

This rolls back data, not just code. Every API key minted since the
upgrade is lost (its clients get `401` until you mint a replacement),
and every key revoked since the upgrade is valid again, so revoke those
once more. A key whose secret was replaced since then has its old secret
again, so your app server gets `401` until it uses that one. If the old
secret had leaked, revoke the key instead. The migrated database stays in
`/root/wirefan-migrated-db` for reference.

---

## 8. Backup and restore

Two files matter, both in `/var/lib/wirefan`: `wirefan.db` (SQLite, the
API keys) and `admin.token`. Everything else is rebuilt from `deploy/`.

`wirefan db backup` writes a copy of the key database to a new file. It is
safe while wirefan is running, checks the copy, and deletes it again if
anything went wrong:

```bash
# on the server
sudo -u wirefan /usr/local/bin/wirefan db backup \
    --db-path=/var/lib/wirefan/wirefan.db /var/lib/wirefan/backup.db
```

It prints nothing when it works, and refuses to overwrite a file. Do not
copy `wirefan.db` with `cp` instead while wirefan is running: recent
changes can still be in `wirefan.db-wal`.

Keep the `-u wirefan`, here and in the script below. That user owns the
directory, so somebody who has broken into wirefan could trick a command that
runs as root into writing a file somewhere else.

Releases up to v1.0.2 do not have `wirefan db` and answer with an error about
`--allowed-origins`. With one of those, stop wirefan while you copy
`wirefan.db`. After a clean stop there is no `wirefan.db-wal`, and that one
file holds everything.

A copy on the server's own disk is lost with the server, so let another
machine take one every night. Save this on that machine as
`~/wirefan-backup.sh`:

```bash
#!/bin/sh
set -eu
umask 077
mkdir -p ~/wirefan-backups
cd ~/wirefan-backups
ssh -i ~/.ssh/wirefan_vps ubuntu@<public-ip> '
    sudo -u wirefan rm -f /var/lib/wirefan/backup.db &&
    sudo -u wirefan /usr/local/bin/wirefan db backup \
        --db-path=/var/lib/wirefan/wirefan.db /var/lib/wirefan/backup.db &&
    sudo -u wirefan cat /var/lib/wirefan/backup.db' > incomplete.db
mv incomplete.db "wirefan-$(date +%Y%m%d).db"
```

Each run takes a new backup and copies that one. If a step fails, the job
fails, and the files from earlier nights stay as they are. On the server
the backup stays in `/var/lib/wirefan`, where other users cannot read it.

Run it once by hand with `sh ~/wirefan-backup.sh`. It has to finish
without asking for a password, for `sudo` on the server too. Then schedule
it with `crontab -e`:

```
0 3 * * * sh ~/wirefan-backup.sh
```

Restore (also the full-host-loss story: provision a fresh box via steps
1-5, then restore). First copy the backup up to the server:

```bash
# on the backup machine
scp -i ~/.ssh/wirefan_vps ~/wirefan-backups/wirefan-20260801.db ubuntu@<public-ip>:
```

Check it there. This prints how many keys it holds, or an error if the
file is damaged or needs a newer wirefan:

```bash
# on the server
/usr/local/bin/wirefan db check ~/wirefan-20260801.db
```

Then swap it in:

```bash
# on the server
sudo systemctl stop wirefan
sudo install -T -o wirefan -g wirefan -m 0600 \
    ~/wirefan-20260801.db /var/lib/wirefan/wirefan.db
sudo rm -f /var/lib/wirefan/wirefan.db-wal /var/lib/wirefan/wirefan.db-shm
sudo systemctl start wirefan
curl -fsS https://wirefan.example.com/v1/health
```

The `rm -f` of the `-wal`/`-shm` sidecars matters: the database runs in
WAL mode, and sidecars left over from the replaced database would be
replayed on top of the restored file. `install -T` matters too: it puts a new
file in place of `wirefan.db`, while `cp` would follow a link that somebody
who has broken into wirefan left there, and overwrite another file as root.
`install` without `-T` would follow a link to a directory.

A restore puts the keys back to the moment of the backup. Every API key
minted since then is lost (its clients get `401` until you mint a
replacement), and every key revoked since then is valid again, so revoke
those once more (step 6). A key whose secret was replaced since then has its
old secret again, and your app server gets `401` with the new one, so replace
it once more too.

Back up `admin.token` once (or set `WIREFAN_ADMIN_TOKEN` in
`/etc/wirefan/env` and treat that file as the secret to manage). If you
lose it, delete `/var/lib/wirefan/admin.token` and restart: wirefan mints
a fresh token; existing API keys are unaffected.

---

## 9. Metrics

Prometheus metrics are on the **admin listener**, never the public one:

```bash
# on the server
curl -s http://127.0.0.1:6060/metrics | grep '^wirefan_' | head -20
```

The series wirefan defines (source of truth: `internal/metrics/prom.go`),
next to the standard `go_*` and `process_*` series of the Prometheus Go
client:

- `wirefan_connections` (gauge): open WebSocket connections right now.
- `wirefan_channels` (gauge): channels in the registry, read from the
  live registry at scrape time, so it cannot drift as channels are
  created lazily and reaped by the once-a-minute sweep. It includes the
  `_wirefan-stats` system channel, which the stats publisher creates on
  every 5-second tick if it is missing, whether or not anyone
  subscribes. An idle server therefore reads 1, except for up to 5
  seconds after each sweep has removed the unsubscribed stats channel.
- `wirefan_messages_published_total` (counter): messages accepted for
  fanout, over a WebSocket or with `POST /v1/publish`. A message to a
  channel without subscribers counts too.
- `wirefan_messages_dropped_total{reason}` (counter): messages not
  delivered because a subscriber's send buffer was full. Nonzero is the
  documented at-most-once behavior, not a bug. The reason follows from
  `--slow-consumer-policy` (section 10): `slow_consumer` (the default; the
  subscriber is then disconnected), `drop_oldest` or `drop_newest` (it
  stays connected and is not told). `drop_oldest` can include answers to
  the subscriber's own requests, which wait in the same buffer.
- `wirefan_broadcast_latency_seconds` (histogram): how long a publish
  spends in the fanout call. With the default `--fanout=per-conn` that is
  queueing the event on every subscriber's send buffer (not the network
  write). With `--fanout=sharded` it is only the handoff to a worker
  queue, so the per-subscriber work is not included. A `POST /v1/publish` to a
  channel that nobody has joined skips that call, so there can be fewer samples
  than published messages.
- `wirefan_upgrade_rejected_total{reason}` (counter): refused WebSocket
  upgrades. Four reasons exist: `bad_key` (missing, unknown, or revoked
  key; the client gets `401`), `store_error` (the key store could not
  be read, so the key was not judged; `503`, with an `upgrade: lookup
  key` error in the log), `phantom_cap` (the per-IP connection cap;
  `429`) and `draining` (an upgrade attempted during shutdown; `503`).
  Origin mismatches are not counted here: they get `403` and a
  `ws upgrade failed` warning in the log. After the first ten since it
  started, wirefan writes at most one of those warnings a second, so that
  they cannot push other lines out of the journal. From the second failed
  dial in a row on, the JavaScript client also sends a plain GET to learn
  the reason, so expect up to two counts for each of its attempts.
- `wirefan_auth_failures_total` (counter): failed subscribe-token checks
  on `private-`/`presence-` channels.
- `wirefan_rate_limited_total{scope, op}` (counter): requests a rate
  limit refused; the client gets `RATE_LIMITED` or `RATE_LIMITED_CONN`, or
  `429` from `POST /v1/publish`, which only the `key` limit can refuse.
  `scope` is whose limit it was: `conn` (one connection), `key_ip` (one
  client address on one API key; stays 0 unless you set
  `WIREFAN_KEY_IP_RATE`) or `key` (a whole API key, so every client on
  that key is refused until its budget refills). `op` is `publish`, or
  `control` for a subscribe or unsubscribe.
- `wirefan_conn_closed_total{reason}` (counter): WebSocket connections
  that have ended, each counted once, by what ended it:
  - `client`: the client closed it, its TCP connection broke, or it broke
    the WebSocket protocol (`1002`).
  - `message_too_big`: it sent a message over the size limit (`1009`),
    which is 64 KiB unless you set `--max-frame-bytes`.
  - `slow_consumer`: its send buffer was full (`1008`).
  - `key_revoked`: its API key was revoked (`1008`).
  - `shutdown`: the server was stopping (`1001`). A scrape rarely shows
    it, because `/metrics` goes away right after the last connection.
  - `liveness`: it did not answer a ping within 10 seconds. A phone that
    goes to sleep or loses its network without closing usually ends here.
  - `write_timeout`: it stopped taking data. A message could not be
    written to it within 10 seconds, or the answer to a ping of its own
    within 5.

Nothing in this guide installs Prometheus. If you do scrape wirefan, these
three queries are worth an alert:

```promql
# A key has used up its budget, so every client on it is being refused.
sum(increase(wirefan_rate_limited_total{scope="key"}[5m])) > 0

# Subscribers cannot keep up and are disconnected. 10 is only an example:
# set it above what is normal for your traffic.
increase(wirefan_conn_closed_total{reason="slow_consumer"}[10m]) > 10

# The API keys cannot be read, so new connections get 503.
increase(wirefan_upgrade_rejected_total{reason="store_error"}[5m]) > 0
```

Releases up to v1.0.2 do not have these series, so the alerts never fire
there.

The read-only `_wirefan-stats` channel publishes a subset of these over
WebSocket every 5 seconds: `connections`, `channels`, `published`
(also sent as `messages_published_total`), and `dropped` (summed across
reasons). They are read from the same collectors, so they match a scrape
taken at the same moment.

For external scraping, do not open 6060 to the internet. Either run
Prometheus/Grafana Agent on the VPS itself, or reach the admin listener
over a private network: change `--admin-addr` in the unit from
`127.0.0.1:6060` to the VPS's WireGuard/Tailscale address and scrape
that. Only peers on that network can then connect, but they reach
`/v1/keys` (admin-token protected) and `/debug/pprof` as well, so treat
the network as trusted. A `provision.sh` re-run rewrites the unit, so
re-apply the change afterwards. The commands of step 6 then need the new
address too: `wirefan keys` as a flag, for example
`--admin-addr=10.8.0.1:6060`, and the `curl` requests in their URL.

That bind also makes wirefan's startup depend on the tunnel. If the
tunnel address does not exist yet when wirefan starts, typically at
boot, the admin listener fails with `bind: cannot assign requested
address`, the whole process exits (the public listener with it), and
systemd retries every 5 seconds until the address appears. The unit
only orders itself after `network.target`, so add the tunnel with a
drop-in, which `provision.sh` leaves alone:

```bash
sudo systemctl edit wirefan
# in the editor, add:
#   [Unit]
#   After=wg-quick@wg0.service
# (or After=tailscaled.service for Tailscale)
```

Ordering waits only for the tunnel's unit to start. If the address still
arrives a moment later, expect one or two of those 5-second restarts at
boot before wirefan stays up.

An address that names its interface, such as `fe80::1%wg0`, needs two more
things. Write the percent sign twice in the unit (`[fe80::1%%wg0]:6060`),
because systemd reads `%w` as one of its own specifiers. For `wirefan keys`
write it once. And allow netlink sockets, which Go needs to look up the
interface. The unit blocks them, so wirefan would exit with
`bind: invalid argument` on every start. This goes into the same drop-in and
adds to what the unit already allows:

```ini
[Service]
RestrictAddressFamilies=AF_NETLINK
```

Ad-hoc profiling uses the same listener:

```bash
curl -s http://127.0.0.1:6060/debug/pprof/heap > /tmp/heap.pprof
go tool pprof -top /tmp/heap.pprof
```

---

## 10. Day-to-day operations

```bash
sudo systemctl status wirefan            # is it up
sudo systemctl restart wirefan           # restart (keys + token survive)
sudo journalctl -u wirefan -f            # follow logs
sudo journalctl -u wirefan --since "10 min ago"
sudo journalctl -u caddy -n 50 --no-pager   # TLS/proxy issues live here
top -p "$(pgrep -x wirefan)"             # resource usage
```

The most common first-boot failure is a missing or invalid
`--allowed-origins`. wirefan refuses to start insecurely: it logs a
single line and exits with status 1, and systemd (`Restart=on-failure`)
retries every 5 seconds, so the journal repeats that line and
`systemctl status` shows `activating (auto-restart)`. The line names the
problem in `err`:

```
ERROR fatal err="--allowed-origins is required (use --allowed-origins=https://your.host or pass --dev with --allowed-origins=*)"
```

Every other startup error (an unreadable state dir, a database from a
newer wirefan) produces the same `ERROR fatal err=...` shape. During
graceful shutdown `/v1/health` flips to `503` with body `draining` so
load balancers can drain; steady state is `200` `ok`.

`/v1/ready` is the one to monitor. It answers `200` `ready` in steady state
and `503` `draining` during shutdown like `/v1/health`, and also `503`
`key store unavailable` when the key database cannot be read. New
connections, sign requests and publishes over HTTP are then refused with the
same words, while `/v1/health` stays `200`. The cause is in the log:

```bash
sudo journalctl -u wirefan --since "10 min ago" | grep 'lookup key'
# ... ERROR ready: lookup key err="disk I/O error"
```

`context deadline exceeded` as the cause means that the database did not
answer within a second, for example because the disk is busy. Only `/v1/ready`
has that limit, so the other requests can still succeed then.

`/v1/ready` reads one key and not the whole database, so damage that only
affects other keys can go unnoticed. `wirefan db check` reads all of it
(step 8).

`deploy.sh` checks `/v1/health` on purpose: after a rollback it has to check
an older binary, which may not have `/v1/ready`.

### API key changes and failed admin logins

Each change to the API keys, and each `/v1/keys` request without the right
admin token, leaves one log line that carries `audit=true`, the name of the
event and the address of the caller (`remote_addr`). With the shipped unit
that address is always `127.0.0.1`, because only the server itself can reach
the admin listener:

| Event | Level | Other fields | Logged when |
|---|---|---|---|
| `key.create` | info | `key_id`, `name` | a key was created |
| `key.rotate` | info | `key_id`, `grace` | a key got a new secret; the old one works for the time in `grace` (`0s`: it stopped) |
| `key.revoke` | info | `key_id`, `connections_closed` | a key was revoked |
| `admin.auth_failed` | warn | `method`, `path` | a request got `401`: its admin token was missing or wrong |

```bash
sudo journalctl -u wirefan | grep audit=true
# ... INFO key.create audit=true remote_addr=127.0.0.1:41234 key_id=01... name=production-app
sudo journalctl -u wirefan | grep admin.auth_failed   # failed admin logins only
```

Releases up to v1.0.2 log none of this, so an empty result proves nothing
there.

A key's secret, the admin token and a wrong token somebody presented are
never logged. Neither are credentials refused on the public listener, since
anybody can send those; refused upgrades are counted in
`wirefan_upgrade_rejected_total` instead (step 9).

### Log level and format

Two flags change what wirefan logs. Add them to `ExecStart` in
`/etc/systemd/system/wirefan.service`, then run
`sudo systemctl daemon-reload && sudo systemctl restart wirefan`. A
`provision.sh` re-run rewrites the unit, so re-apply them afterwards.
Releases up to v1.0.2 do not have the flags in this step and do not start
with them.

- `--log-level=debug|info|warn|error` (default `info`): the lowest level
  that is logged. `debug` adds a `conn closed` line when a connection ends,
  with the error that ended it. `warn` and `error` hide the `key.create`,
  `key.rotate` and `key.revoke` lines above, and the `wirefan starting`
  line with the version (step 7). `error` also hides every warning:
  `admin.auth_failed`, `ws upgrade failed` (step 9) and those about a bad
  value in `/etc/wirefan/env`, such as a `WIREFAN_TRUSTED_PROXIES` entry or
  `WIREFAN_KEY_IP_RATE`, so the check in C.1 needs `warn` or lower.
- `--log-format=text|json` (default `text`): `json` writes one JSON object
  per line, for a log collector. The events above are then found with
  `grep '"audit":true'`. A mistake in the flags themselves is reported
  before they apply, so that line is always text.

Event names, field names and the rest of the wording are not covered by the
1.x promise in `docs/COMPATIBILITY.md`; the two flags are. If you alert on a
log line, check it after an upgrade.

### Tuning limits

The limits on what one client or one API key may do have flags. The
defaults fit an app whose browsers publish for themselves. The usual reason
to raise one is a backend that publishes for everybody. With
`POST /v1/publish` it gets `429` above 100 messages a second until you raise
`--key-rate`, and no other rate applies. Everything that uses the same API key
draws on that budget, so a backend may need a key of its own.

A backend that publishes over a single WebSocket gets `RATE_LIMITED_CONN`
above 50 messages a second until you raise `--conn-publish-rate`, and then
`RATE_LIMITED` above 100 until you raise `--key-rate` too.
`WIREFAN_KEY_IP_RATE`, if you set it, has to be as high as well, because it
applies to every API key.

| Flag | Default | Accepts | What it limits |
| --- | --- | --- | --- |
| `--key-rate` | 100 | 1 to 1000000 | Publishes, subscribes and unsubscribes per second for one API key, all its connections and `POST /v1/publish` together. |
| `--key-burst` | 200 | 1 to 4096 | How many of those may come at once. |
| `--conn-publish-rate` | 50 | 1 to 1000000 | Publishes per second for one connection. |
| `--conn-publish-burst` | 100 | 1 to 4096 | How many of those may come at once. |
| `--max-channels-per-conn` | 64 | 1 to 4096 | Channels one connection may be subscribed to. |
| `--max-subscribers-per-channel` | 10000 | 1 to 1000000 | Connections that may be subscribed to one channel. |
| `--max-frame-bytes` | 65536 | 1024 to 1048576 | Size in bytes of one message from a client, or of the body of one `POST /v1/publish`. |

Add the ones you need to the end of the `ExecStart` command in
`/etc/systemd/system/wirefan.service`, for example:

```
    --db-path=/var/lib/wirefan/wirefan.db \
    --conn-publish-rate=500 --key-rate=500 --key-burst=1000
```

Then run `sudo systemctl daemon-reload && sudo systemctl restart wirefan`.
wirefan does not start with a value outside the range, and the error names
the flag and the range. A `provision.sh` re-run rewrites the unit, so add
the flags again afterwards. Releases up to v1.0.2 do not start with these
flags and do not have `POST /v1/publish`.

What raising one costs:

- **Any rate.** Every subscriber has to keep up with what is published. On a
  small server or a slow link, more of them will be disconnected.
  `wirefan_conn_closed_total{reason="slow_consumer"}` (section 9) shows it.
  If a client sends many messages at once, raise `--key-burst` to that number
  too, and on a WebSocket also `--conn-publish-burst`. The send buffer grows
  with the bursts, not with the rates, and a longer batch can disconnect
  clients that are reading.
- **`--key-burst`, or `--conn-publish-burst` and `--max-channels-per-conn`
  together.** The send buffer of each connection grows with the larger of the
  two, and once more with `--conn-publish-burst`, because a publish can bring
  its sender two messages. So a burst does not disconnect clients that are
  reading. Only the last two flags make room for more answers to refused
  requests (264 can wait by default), so raising `--key-burst` alone does not
  get more of them answered. Every request above the default costs 24 bytes per
  open connection, used or not, and up to 48 for `--conn-publish-burst`. At
  4096 that is about 100 KB for each connection, or 200 KB for
  `--conn-publish-burst`. The
  buffer still takes no more than 1 MiB once 64 messages are waiting.
- **`--max-channels-per-conn`.** Each channel that a connection joins and
  nobody else is in also takes about 1 KB of memory. At 4096 that is about
  4 MB for one connection, and close to 1 GB for the 200 connections that one
  address may open. Choose a lower number, or lower `WIREFAN_IP_CAP`, if the
  server does not have that much.
- **`--max-channels-per-conn` above `--key-burst`.** A client that
  reconnects and rejoins all of its channels at once gets `RATE_LIMITED` for
  some of them. `@wirefan/client` tries those again; another client has to do
  so itself. `WIREFAN_KEY_IP_BURST`, if you set it, has the same effect when
  it is lower than the number of channels.
- **`--max-subscribers-per-channel`.** More than 10000 is untested.
- **`--max-frame-bytes`.** Slow readers are easier to disconnect. About
  4 MiB can wait for one connection, which is 64 messages of 64 KiB but only
  four of 1 MiB, and a message that cannot be written within 10 seconds ends
  the connection. For a message of 1 MiB a client has to read at least about
  100 KB per second, and twice that if it sends pings of its own, which
  browsers do not: the answer to one waits behind the message for at most 5
  seconds.

### Clients that fall behind

A client that reads more slowly than messages arrive is disconnected once
its send buffer is full. `--slow-consumer-policy` can keep it connected and
drop messages instead. Set it like the flags above, for example
`--slow-consumer-policy=drop-oldest`:

| Value | When a client's send buffer is full |
| --- | --- |
| `disconnect` (default) | The client is closed with code `1008`. |
| `drop-oldest` | The message that has waited longest is dropped, so the client stays close to the present. |
| `drop-newest` | The new message is dropped. |

**With a drop policy no client is told that it missed something**, not even
`wirefan tail` (step 6), and the policy applies to every channel of the
server. Use one only if the latest value is all that matters everywhere, as
on a live dashboard. The only trace is `wirefan_messages_dropped_total`
(section 9).

A drop policy helps clients that are slow, not clients that are stuck. One
that takes nothing for 10 seconds, or does not answer a ping within 10
seconds, is disconnected under every policy. That includes a client that
reads very slowly, because a ping waits behind what was sent before it. In a
test through a proxy on the same host, clients that read 50 KB per second
stayed connected, with messages up to 20 seconds old under `drop-oldest` and
up to 40 under `drop-newest`, and clients that read 30 KB did not. A proxy
that buffers more moves that limit up.

`drop-oldest` can also drop the answer to a subscribe, an unsubscribe or a
publish with a `ref`. `@wirefan/client` treats that as a timeout; another
client needs one of its own.

---

## Appendix A: Docker instead of a binary

The systemd-plus-binary path above is the recommended one (smallest moving
parts, full unit hardening). A container path exists too:
`deploy/Dockerfile` builds a distroless image; `deploy/README.md` shows
how to run and smoke-test it. Two container-specific requirements:

- **Admin listener.** Pass `--admin-addr=0.0.0.0:6060` (loopback inside
  the container is unreachable through a port mapping) and publish it
  bound to the host's loopback only: `-p 127.0.0.1:6060:6060`.
- **State volume.** The admin token and key database live in
  `/var/lib/wirefan`. The image declares it a volume, but unless you name
  one, Docker gives each new container a fresh anonymous volume, so the
  token and keys are lost when the container is replaced. The image runs
  as distroless's `nonroot` user (uid 65532) and ships that directory
  owned by it. A named volume (`-v wirefan-state:/var/lib/wirefan`)
  copies that ownership when Docker creates it, so it works as is. A bind
  mount of a host directory keeps the host's ownership instead: create
  it and `sudo chown 65532:65532` it first. Otherwise wirefan exits at
  startup with SQLite's unhelpful wording for a directory it cannot
  write:
  `ERROR fatal err="open /var/lib/wirefan/wirefan.db: read schema version: unable to open database file: no such file or directory"`.

Mint and revoke keys as in step 6, and take backups as in step 8, but from
inside the container. The image has no shell, so take a backup out with
`docker cp`. For a container named `wirefan`:

```bash
docker exec wirefan /wirefan keys create --name=production-app

f=wirefan-$(date +%Y%m%d-%H%M%S).db
docker exec wirefan /wirefan db backup /tmp/$f && docker cp wirefan:/tmp/$f .
```

`--state-dir` and `--db-path` are not needed here, because the image sets
`WIREFAN_STATE_DIR`. The copies in the container's `/tmp` go away when the
container is replaced.

The image has no `curl` either. So send the requests of step 6 that need it from
the host. "Requests to the admin API" there has the line that reads the admin
token out of the container.

## Appendix B: no public IP? Cloudflare Tunnel

If you are running on a home machine behind NAT instead of a VPS,
Cloudflare Tunnel works: run `cloudflared` pointing
`wirefan.example.com` at `http://127.0.0.1:8080` (not `localhost`, which
may resolve to `::1` and then not match the trusted proxy), run wirefan with
`WIREFAN_TRUSTED_PROXIES=127.0.0.1` and
`--allowed-origins=https://wirefan.example.com`, and skip Caddy entirely
(Cloudflare terminates TLS at its edge). Tradeoffs: availability tracks
the home machine, and Cloudflare sees decrypted traffic.

## Appendix C: Cloudflare proxy in front (orange cloud)

The runbook's default is direct-to-origin: gray-cloud DNS, Caddy fetching
its own Let's Encrypt certificate, clients connecting straight to the VPS.
That stays the recommended simple path. This appendix is the alternative:
the DNS record set to **Proxied (orange cloud)**, so every client
connection passes through Cloudflare's network first. What you gain: DDoS
absorption at Cloudflare's edge, the WAF, and an origin IP that no longer
appears in public DNS. What changes: three things below, in order of how
badly they hurt when missed. Cloudflare sees decrypted traffic in this
topology (it terminates TLS at its edge before re-encrypting to the
origin); if that is unacceptable, stay on the direct path.

### C.1 Trusted proxies (skip this and you get an outage)

With the orange cloud on, **every** TCP connection reaching the origin
comes from a Cloudflare edge address, not from the client. wirefan caps
concurrent connections per client IP (`WIREFAN_IP_CAP`, default 200), and
it attributes a connection to the `X-Forwarded-For` client IP **only**
when the directly connected peer is listed in `WIREFAN_TRUSTED_PROXIES`.
The provision script sets that variable to `127.0.0.1` because Caddy
proxies from loopback. Out of the box Caddy trusts no upstream proxy, so
it discards the `X-Forwarded-For` it receives and sends wirefan the
address of whoever connected to it, which is now a Cloudflare edge. The
net effect: all of your users collapse into a handful of Cloudflare IPs,
the per-IP cap fills up, and connection 201 is refused no matter who it
is. Traffic ramps, then legitimate users start getting rejected, and
nothing in the wirefan logs says "Cloudflare" anywhere.

The fix is to trust the Cloudflare ranges in **both** layers:

1. In `/etc/wirefan/env`, set
   `WIREFAN_TRUSTED_PROXIES=127.0.0.1,<cloudflare-ipv4-cidrs>,<cloudflare-ipv6-cidrs>`
   (comma-separated).
2. In the Caddyfile, add the same ranges as `trusted_proxies` inside
   `reverse_proxy` (C.2 shows the block). Caddy then keeps the
   `X-Forwarded-For` chain Cloudflare sent and appends the edge address,
   instead of replacing the chain with the edge address.

How the client address travels, and why each layer is needed. wirefan
walks `X-Forwarded-For` from the right and takes the first hop that is
not in `WIREFAN_TRUSTED_PROXIES`, and only when the connection itself
comes from a trusted address (here always Caddy, `127.0.0.1`):

| Topology | `WIREFAN_TRUSTED_PROXIES` | Caddy `trusted_proxies` | `X-Forwarded-For` reaching wirefan | wirefan picks |
|---|---|---|---|---|
| Direct (gray cloud) | `127.0.0.1` | none (shipped Caddyfile) | `<client>` | `<client>` |
| Cloudflare (orange cloud) | `127.0.0.1,<cloudflare ranges>` | `<cloudflare ranges>` | `<client>, <edge>` | `<client>` (`<edge>` is trusted, skipped) |
| Cloudflare, only wirefan updated | `127.0.0.1,<cloudflare ranges>` | none | `<edge>` | `<edge>` (every hop trusted, falls back to it) |
| Cloudflare, only Caddy updated | `127.0.0.1` | `<cloudflare ranges>` | `<client>, <edge>` | `<edge>` (first untrusted hop) |

Spoofing does not get through either correct setup. Direct: Caddy drops
whatever `X-Forwarded-For` a client sends. Cloudflare: Cloudflare appends
the address that connected to it, so anything a client prepends ends up
left of the real `<client>` hop, which wirefan reaches first.

The ranges themselves are published at <https://www.cloudflare.com/ips/>
(machine-readable at `https://www.cloudflare.com/ips-v4/` and
`https://www.cloudflare.com/ips-v6/`). They are deliberately not
reproduced here: a hardcoded copy in a runbook rots, and a stale list
silently reintroduces the exact failure described above for whatever
slice of traffic arrives via a newer range. Fetch them at setup time:

```bash
CF_V4=$(curl -fsS https://www.cloudflare.com/ips-v4/ | paste -sd, -)
CF_V6=$(curl -fsS https://www.cloudflare.com/ips-v6/ | paste -sd, -)
echo "WIREFAN_TRUSTED_PROXIES=127.0.0.1,${CF_V4},${CF_V6}"
# paste that line into /etc/wirefan/env, then:
sudo systemctl restart wirefan
# the same ranges, space-separated, for the Caddyfile (C.2):
echo "trusted_proxies $(echo "${CF_V4},${CF_V6}" | tr ',' ' ')"
```

**The list must be refreshed.** Cloudflare changes it rarely but does
change it. Re-run the fetch on a schedule (a monthly cron that regenerates
the line and the Caddyfile's `trusted_proxies`, then restarts wirefan and
reloads Caddy, is enough) or whenever Cloudflare announces a range change.
wirefan ignores an entry that is not an IP address or CIDR and keeps
starting, with a warning that names the entry, so look for one after every
edit and restart:

```bash
sudo journalctl -u wirefan --since "10 min ago" | grep WIREFAN_TRUSTED_PROXIES
# expect: no output (--log-level=error would hide the warning)
```

Releases up to v1.0.2 ignore such an entry without a warning. A list that is
valid but incomplete or out of date produces none in any release, so also
check that `wirefan_upgrade_rejected_total{reason="phantom_cap"}` (the per-IP
cap) is not climbing with real traffic, and neither is
`wirefan_rate_limited_total{scope="key_ip"}` if you set
`WIREFAN_KEY_IP_RATE`.

### C.2 TLS: origin certificate, Full (Strict), no ACME

Once the proxy is on, HTTP-01 ACME on the origin gets awkward: the
challenge traffic arrives through Cloudflare, and certificate renewal now
depends on the proxy behaving. The clean answer is to stop doing ACME on
the origin entirely and use a **Cloudflare Origin Certificate**: free,
issued in the dashboard (SSL/TLS, then Origin Server), valid for up to 15
years, and trusted by Cloudflare's edge (only by Cloudflare, which is fine
because Cloudflare is now the only thing connecting to 443).

Set the zone's SSL/TLS mode to **Full (Strict)**: Cloudflare connects to
the origin over TLS and validates the certificate.

**Do not use Flexible mode.** Flexible makes Cloudflare talk plain HTTP
to the origin: the browser sees HTTPS but the Cloudflare-to-origin leg is
cleartext across the public internet, which defeats the point, and the
origin receives `http://` traffic on a listener expecting TLS, which
breaks `wss://` upgrades. If clients can reach the site over HTTPS but
WebSocket connections fail or the origin sees plaintext on 443, check the
SSL/TLS mode first.

Install the origin certificate and key on the server, then switch Caddy
from ACME to serving the provided pair. Replace the site block that
`provision.sh` wrote in `/etc/caddy/Caddyfile` with:

```caddyfile
wirefan.example.com {
    tls /etc/caddy/cf-origin.pem /etc/caddy/cf-origin.key
    encode gzip

    reverse_proxy 127.0.0.1:8080 {
        trusted_proxies <cloudflare-ranges>   # the trusted_proxies line printed in C.1
        flush_interval -1
    }

    @internal path /debug/pprof*
    respond @internal "Not Found" 404
}
```

Two lines differ from the shipped Caddyfile. `tls <cert> <key>`: with it
present, Caddy serves that certificate instead of requesting one.
`trusted_proxies`: C.1. Do not add `header_up X-Forwarded-For ...` or
similar; overwriting the header throws away the client address
Cloudflare sent. Caddy runs as the `caddy` user, so make the key
readable by that group and nobody else
(`sudo chown root:caddy /etc/caddy/cf-origin.key && sudo chmod 0640 /etc/caddy/cf-origin.key`),
then reload with `sudo systemctl reload caddy`. Remember that re-running
`provision.sh` rewrites the Caddyfile, so re-apply this block (the
previous version is saved as a `.bak`).

### C.3 Firewall: 443 accepts only Cloudflare

Hiding the origin IP from DNS is cosmetic on its own: the IP leaks through
old DNS history, certificate transparency logs, or plain scanning, and an
attacker who finds it can bypass Cloudflare entirely and hit the origin
direct. Origin hiding becomes real when the host firewall refuses 443 from
anywhere that is not Cloudflare:

```bash
# remove the open-to-the-world rules from step 3
sudo ufw delete allow 80/tcp
sudo ufw delete allow 443/tcp

# allow 443 only from Cloudflare's published ranges
for r in $(curl -fsS https://www.cloudflare.com/ips-v4/) \
         $(curl -fsS https://www.cloudflare.com/ips-v6/); do
    sudo ufw allow proto tcp from "$r" to any port 443
done
sudo ufw status numbered
```

Port 80 can stay closed: it existed for the HTTP-01 challenge, and C.2
removed ACME. Port 22 stays open as before (or restrict it to your own
IP, which is unrelated to Cloudflare). Mirror the same restriction in the
provider firewall if it supports source ranges.

The maintenance cost is the same as C.1, doubled: the ufw rules pin
today's Cloudflare ranges, and when Cloudflare adds a range, traffic from
it is dropped at the firewall before wirefan ever sees it. Refresh the
rules on the same schedule as the env variable, and treat "some users
suddenly cannot connect at all" as a prompt to diff the live list at
<https://www.cloudflare.com/ips/> against `ufw status`.

### C.4 Why WebSockets survive the proxy

Cloudflare proxies WebSocket connections but reaps ones that sit idle at
its edge; Cloudflare documents the proxy idle timeout as being on the
order of 100 seconds. wirefan never lets a healthy connection go idle
that long: the server sends a WebSocket ping on every open connection
every 30 seconds (`pingInterval` in `internal/conn/conn.go`) and drops a
peer that does not answer within 10 seconds. Browsers and WebSocket
libraries answer pings on their own, so a healthy client that is only
listening stays connected, the proxy sees traffic in both directions
every 30 seconds, and a dead peer is cleaned up within about 40 seconds.
No Cloudflare timeout tuning, keepalive configuration, or client-side
heartbeat is needed. If you ever change `pingInterval`, keep it
comfortably under Cloudflare's idle timeout or proxied connections will
start dying quietly during quiet periods.

---

## Appendix D: a public demo

A deployment whose API key is public, like the live demo, lets anyone make
the server fan out traffic, and cloud egress is billed per byte. The demo
runs on a Google Cloud e2-micro on the Standard network tier (200 GB of
egress free per month per region), with a reserved static IP and no
service account, and adds the two controls in
[`deploy/demo/`](../deploy/demo/README.md): a 550 kbit/s egress rate cap,
which bounds a month's egress under that free allowance, and a backstop
that restores the cap if it disappears and stops Caddy and wirefan if a
month's egress still passes a limit. It also sets `WIREFAN_IP_CAP=60`.

A public key also has one message budget that all its visitors share, and
one of them could use up all of it. Set `WIREFAN_KEY_IP_RATE=20` and
`WIREFAN_KEY_IP_BURST=64` in `/etc/wirefan/env` to limit what each client
address can take. `deploy/.env.example` says what to check first. Releases up
to v1.0.2 ignore both variables without a warning.

## Cross-references

- `deploy/provision.sh`: the fresh-box script (step 5).
- `deploy/deploy.sh`: the upgrade/rollback script (step 7).
- `deploy/wirefan.service`: systemd unit with hardening flags.
- `deploy/Caddyfile`: reverse-proxy + auto-TLS config.
- `deploy/caddy-hardening.conf`: drop-in that tightens Caddy's own unit.
- `deploy/demo/`: the public demo's egress controls (Appendix D).
- `deploy/.env.example`: documents `WIREFAN_TRUSTED_PROXIES`,
  `WIREFAN_STATE_DIR`, `WIREFAN_IP_CAP`, `WIREFAN_ADMIN_TOKEN`,
  `WIREFAN_KEY_IP_RATE`, `WIREFAN_KEY_IP_BURST`.
- `.github/workflows/release.yml`: builds the release binaries on tag push.
- `docs/PROTOCOL.md`: wire protocol clients implement.
- `docs/DESIGN.md`: runtime architecture, fanout, backpressure.
- `docs/BENCHMARKS.md`: benchmark methodology and published numbers.
