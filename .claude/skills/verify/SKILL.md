---
name: verify
description: Check a wirefan change by running the real server on a loopback port and sending messages through it with real clients. Use after changing cmd/, internal/, clients/js/ or web/, before committing.
---

`bash scripts/check.sh` runs the tests. This is the other half: start the server the way an operator does, connect to it, and read what comes back. It needs Go, gcc, Node 22, jq and, for the demo page, Chrome. No accounts, and the only API keys are ones this server makes up.

Run every block from the repo root.

## Start the server

```bash
mkdir -p /tmp/wirefan-verify && cat > /tmp/wirefan-verify/start.sh <<'SH'
# Builds everything and starts the server, or restarts it if it is running.
pid=/tmp/wirefan-verify/pid log=/tmp/wirefan-verify/server.log
[ -f $pid ] && kill "$(cat $pid)" && while kill -0 "$(cat $pid)" 2> /dev/null; do sleep 0.1; done
[ -d clients/js/node_modules ] || npm --prefix clients/js ci
npm --prefix clients/js run --silent build && go build -o bin/ ./... || exit 1
WIREFAN_STATE_DIR=/tmp/wirefan-verify WIREFAN_ADMIN_TOKEN=test-admin nohup bin/wirefan \
  --listen=127.0.0.1:18080 --admin-addr=127.0.0.1:16060 --allowed-origins=http://127.0.0.1:18080 >> $log 2>&1 &
echo $! > $pid
curl -s --retry 20 --retry-connrefused --retry-delay 1 http://127.0.0.1:18080/v1/health && echo || tail $log
SH
bash /tmp/wirefan-verify/start.sh
```

It prints `ok`. Run `bash /tmp/wirefan-verify/start.sh` again after every edit, in `web/` too, because the page is built into the binary.

## Send messages through it

```bash
cat > /tmp/wirefan-verify/talk.mjs <<'JS'
// A speaks the raw protocol and prints every frame. B is the JS client.
import { WirefanClient } from "./clients/js/dist/index.js";

const api = (method, url, token, body) =>
  fetch(`http://127.0.0.1:${url}`, { method, headers: { Authorization: `Bearer ${token}` }, body: JSON.stringify(body) });
const { id, secret } = await (await api("POST", "16060/v1/keys", "test-admin", { name: "verify" })).json();
const wait = (ms) => new Promise((r) => setTimeout(r, ms));

const a = new WebSocket(`ws://127.0.0.1:18080/v1/connect?key=${id}`);
a.onmessage = (m) => console.log("A <", m.data);
a.onclose = (e) => console.log("A closed", e.code, e.reason);
await new Promise((r) => (a.onopen = r));
const send = async (frame) => {
  console.log("A >", JSON.stringify(frame));
  a.send(JSON.stringify(frame));
  await wait(200);
};

// What an app's backend does: sign a private channel for one socket.
const sign = async ({ socketId, channel }) =>
  (await (await api("POST", "18080/v1/auth/sign", `${id}:${secret}`, { socket_id: socketId, channel })).json()).token;
const b = new WirefanClient({ url: "ws://127.0.0.1:18080", key: id, authorize: sign });
b.on("error", (e) => console.log("B error", e.message));
for (const name of ["disconnected", "reconnecting", "resubscribed", "closed"]) b.on(name, (e) => console.log("B", name, e));
await b.connect();
for (const channel of ["news", "private-room"]) await b.subscribe(channel, (e) => console.log("B got", e.channel, e.data));

await send({ type: "subscribe", channel: "news" });
await send({ type: "publish", channel: "news", data: "hello from A" });
b.publish("news", "hello from B");
b.publish("private-room", "members only");
await wait(200);

// Your change goes here.

console.log("--- everything after this has to be refused");
await send({ type: "subscribe", channel: "private-room" });
await send({ type: "publish", channel: "private-room", data: "let me in" });
console.log("revoke the key:", (await api("DELETE", `16060/v1/keys/${id}`, "test-admin")).status);
await wait(1000);
b.close();
JS
node --input-type=module < /tmp/wirefan-verify/talk.mjs
```

A and B both get both `hello` messages, and only B gets `members only`. Then A gets `AUTH_FAILED` and `NOT_SUBSCRIBED`, and revoking the key prints 204 and closes both with 1008 `key revoked`. B does not dial again: it prints `closed` with reason `key-revoked`.

## Go through the part you changed

**Frames, channels, tokens and limits** (`internal/conn`, `internal/auth`, `internal/server`): put the frames for it in `talk.mjs` where the comment says. If you changed a limit, also send one more than it allows.

**Restarts** (`internal/store`, shutdown, reconnecting in `clients/js`): restart the server while both are connected.

```bash
sed 's|^// Your change goes here.*|await wait(60_000);|' /tmp/wirefan-verify/talk.mjs |
  node --input-type=module > /tmp/wirefan-verify/restart.log 2>&1 &
sleep 3; bash /tmp/wirefan-verify/start.sh; wait; cat /tmp/wirefan-verify/restart.log
```

Both are closed with 1001 `shutdown`. B comes back by itself, prints `resubscribed` with both channels, and the key still works, because it is in SQLite.

**Fan-out** (`internal/hub`, `internal/fanout`, `internal/registry`, `internal/ratelimit`): 100 connections on 10 channels.

```bash
KEY=$(curl -s -X POST http://127.0.0.1:16060/v1/keys -H 'Authorization: Bearer test-admin' -d '{"name":"load"}' | jq -r .id)
bin/loadtest --addr ws://127.0.0.1:18080 --keys "$KEY" --conns 100 --channels 10 --rate 1 --rampup 2s --dur 10s; echo "exit $?"
```

It exits 0 with no failed or dead connections and no server errors. `recv/sent` is a bit over 9, because ten connections share each channel and some join late. The sharded versions only run with `--registry=sharded --fanout=sharded` added to `start.sh`.

**The demo page** (`web/`, `clients/js`)

```bash
npm install --silent --prefix /tmp/wirefan-verify puppeteer-core
cat > /tmp/wirefan-verify/page.mjs <<'JS'
import puppeteer from "puppeteer-core";

const headers = { Authorization: "Bearer test-admin" };
const { id } = await (await fetch("http://127.0.0.1:16060/v1/keys", { method: "POST", headers, body: '{"name":"page"}' })).json();
const browser = await puppeteer.launch({ executablePath: process.env.CHROME_PATH || "/usr/bin/google-chrome", args: ["--no-sandbox"] });
const errors = [];
// Every visitor has their own browser profile, so a pulse can only arrive through the server.
const visit = async (key) => {
  const page = await (await browser.createBrowserContext()).newPage();
  page.on("pageerror", (e) => errors.push(e.message));
  await page.setViewport({ width: 1280, height: 900 });
  await page.goto(`http://127.0.0.1:18080/?key=${key}`);
  return page;
};
const [one, two] = [await visit(id), await visit(id)];
for (const page of [one, two]) await page.waitForSelector("#btnPulse:enabled");
await one.click("#btnPulse");
await two.waitForSelector("#feed li:not(.feed-empty)");
console.log("visitor two got:", await two.$eval("#feed", (e) => e.innerText));
await new Promise((r) => setTimeout(r, 1500));
await two.screenshot({ path: "/tmp/wirefan-verify/page.png" });
const stranger = await visit("nope");
await stranger.waitForSelector("#status[data-state=error]");
console.log("wrong key:", await stranger.$eval("#overlayTitle", (e) => e.innerText));
await fetch(`http://127.0.0.1:16060/v1/keys/${id}`, { method: "DELETE", headers });
await one.waitForSelector("#status[data-state=error]", { timeout: 5000 });
console.log("revoked key:", await one.$eval("#overlayTitle", (e) => e.innerText));
console.log("page errors:", errors);
await browser.close();
process.exit(errors.length ? 1 : 0);
JS
node /tmp/wirefan-verify/page.mjs; echo "exit $?"
```

Visitor two gets visitor one's pulse, the wrong key is turned away, the open page says its key is no longer valid once it is revoked, and there are no page errors. Open `page.png` and look at it. The fonts come from Google, so a session that can't reach them shows a fallback.

**Deploy scripts** (`deploy/`): they change a real server, so don't run them here. Run `bash -n` on the file and say in the PR that it hasn't been run.

## Try something that should be refused

```bash
KEY=$(curl -s -X POST http://127.0.0.1:16060/v1/keys -H 'Authorization: Bearer test-admin' -d '{"name":"refuse"}' | jq -r .id)
curl -s -w '%{http_code}\n' "http://127.0.0.1:18080/v1/connect?key=nope"
curl -s -w '%{http_code}\n' -H 'Origin: https://evil.example' -H 'Connection: Upgrade' -H 'Upgrade: websocket' \
  -H 'Sec-WebSocket-Version: 13' -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' "http://127.0.0.1:18080/v1/connect?key=$KEY"
curl -s -w '%{http_code}\n' http://127.0.0.1:16060/v1/keys
bin/wirefan --allowed-origins='*'; echo "exit $?"
```

The wrong key gets 401, a page on another site gets 403, the key list without the admin token gets 401, and the server won't start open to every site without `--dev`.

Show the commands you ran with their output, and the screenshot if the page could look different. Then stop the server and clean up with `kill $(cat /tmp/wirefan-verify/pid); rm -rf /tmp/wirefan-verify`.
