// End-to-end test against the real wirefan binary.
//
// Skips (with a visible reason) when the binary is not built. Build it first:
//   go build -o wirefan.exe ./cmd/wirefan     (repo root; drop .exe elsewhere)
// or point WIREFAN_BIN at a binary.

import { afterAll, afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { tokenRoute } from "../examples/token-route.mjs";
import { WirefanClient, WirefanError } from "../src/index.js";
import { until } from "./fake-ws.js";
import { readmeAuthorize, readmes, serveTokenRoute } from "./readme.js";
import { TestServer, binary } from "./server.js";

// At the default rate a slow machine would earn back the publishes of a burst
// while it still sends them, and no publish would be refused.
const server = new TestServer({}, ["--conn-publish-rate=1"]);
let baseUrl = "";
let keyId = "";
let keySecret = "";

describe.skipIf(!binary)("integration: real wirefan server", () => {
  beforeAll(async () => {
    await server.start();
    baseUrl = server.url;
    ({ id: keyId, secret: keySecret } = await server.createKey("itest"));
  }, 60_000);

  afterAll(() => server.remove(), 30_000);

  it("connects, fans a publish out from one client to another", async () => {
    const a = new WirefanClient({ url: baseUrl, key: keyId, reconnect: false });
    const b = new WirefanClient({ url: baseUrl, key: keyId, reconnect: false });
    try {
      await a.connect();
      await b.connect();
      expect(a.socketId).toMatch(/^[0-9A-Z]{26}$/); // ULID
      expect(a.socketId).not.toBe(b.socketId);

      const received = new Promise<unknown>((resolveEv) => {
        void a.subscribe("itest-demo", (ev) => resolveEv(ev.data));
      });
      // a must be confirmed before b publishes; subscribe both, then publish.
      await a.subscribe("itest-demo");
      await b.subscribe("itest-demo");
      b.publish("itest-demo", { hello: "from-b" });
      expect(await received).toEqual({ hello: "from-b" });
    } finally {
      a.close();
      b.close();
    }
  });

  it("subscribes to a private channel via /v1/auth/sign and re-authorizes per subscribe", async () => {
    const authCalls: string[] = [];
    const client = new WirefanClient({
      url: baseUrl,
      key: keyId,
      reconnect: false,
      authorize: async ({ socketId, channel }) => {
        authCalls.push(channel);
        const res = await fetch(`${baseUrl}/v1/auth/sign`, {
          method: "POST",
          headers: {
            Authorization: `Bearer ${keyId}:${keySecret}`,
            "Content-Type": "application/json",
          },
          body: JSON.stringify({ socket_id: socketId, channel }),
        });
        if (!res.ok) {
          throw new Error(`sign failed: ${res.status} ${await res.text()}`);
        }
        const { token } = (await res.json()) as { token: string };
        return token;
      },
    });
    try {
      await client.connect();
      const got = new Promise<unknown>((resolveEv) => {
        void client.subscribe("private-itest", (ev) => resolveEv(ev.data));
      });
      await client.subscribe("private-itest");
      client.publish("private-itest", "secret-hello");
      expect(await got).toBe("secret-hello");
      expect(authCalls).toEqual(["private-itest"]);
    } finally {
      client.close();
    }
  });

  describe.each(readmes)("with the example token route and the callback in %s", (readme) => {
    afterEach(() => {
      vi.unstubAllGlobals();
    });

    /** A client on a page of an app whose access check always says the same. */
    function visitor(mayJoin: boolean): WirefanClient {
      serveTokenRoute(tokenRoute({ url: baseUrl, keyId, keySecret, canJoin: () => mayJoin }));
      return new WirefanClient({
        url: baseUrl,
        key: keyId,
        reconnect: false,
        authorize: readmeAuthorize(readme),
      });
    }

    it("lets a user into a private channel", async () => {
      const client = visitor(true);
      try {
        await client.connect();
        let got!: (data: unknown) => void;
        const received = new Promise<unknown>((resolveEv) => (got = resolveEv));
        await client.subscribe("private-route", (ev) => got(ev.data));
        client.publish("private-route", "secret-hello");
        expect(await received).toBe("secret-hello");
      } finally {
        client.close();
      }
    });

    it("keeps a user out of a private channel, for a reason the client takes as final", async () => {
      const client = visitor(false);
      try {
        await client.connect();
        const err = await client.subscribe("private-route").then(
          () => null,
          (e: unknown) => e,
        );
        expect(err).toBeInstanceOf(WirefanError);
        expect((err as WirefanError).code).toBe("AUTH_FAILED");
      } finally {
        client.close();
      }
    });
  });

  it("surfaces server rejections as typed WirefanError", async () => {
    const client = new WirefanClient({ url: baseUrl, key: keyId, reconnect: false });
    try {
      await client.connect();
      const err = await client.subscribe("_not-allowed").then(
        () => null,
        (e: unknown) => e,
      );
      expect(err).toBeInstanceOf(WirefanError);
      expect((err as WirefanError).code).toBe("RESERVED_CHANNEL");
    } finally {
      client.close();
    }
  });

  it("answers each publishWithAck() with the id of its event or with its refusal", async () => {
    const { id: key } = await server.createKey("acks");
    const client = new WirefanClient({ url: baseUrl, key, reconnect: false });
    const received: [id: string, data: unknown][] = [];
    const errors: Error[] = [];
    client.on("error", (e) => errors.push(e));
    try {
      await client.connect();
      await client.subscribe("itest-acks", (ev) => received.push([ev.id, ev.data]));
      const id = await client.publishWithAck("itest-acks", "one");
      await until(() => received.length > 0, "the event", 10_000);
      expect(received).toEqual([[id, "one"]]);

      // 50 more than one connection may publish at once.
      received.length = 0;
      const outcomes = await Promise.allSettled(
        Array.from({ length: 150 }, (_, n) => client.publishWithAck("itest-acks", n)),
      );
      const accepted: typeof received = [];
      const refused: unknown[] = [];
      outcomes.forEach((o, n) =>
        o.status === "fulfilled" ? accepted.push([o.value, n]) : refused.push(o.reason),
      );
      await until(() => received.length >= accepted.length, "the events", 10_000);
      expect(received).toEqual(accepted);
      expect(refused).not.toEqual([]);
      for (const err of refused) {
        expect(err).toMatchObject({ code: "RATE_LIMITED_CONN", op: "publish", channel: "itest-acks" });
      }
      expect(errors).toEqual([]);
    } finally {
      client.close();
    }
  });

  it("listens and cannot publish with a key that may only listen", async () => {
    const { id } = await server.createKey("page", { publish: false, channel_prefixes: ["itest-news"] });
    const page = new WirefanClient({ url: baseUrl, key: id, reconnect: false });
    const app = new WirefanClient({ url: baseUrl, key: keyId, reconnect: false });
    /** Subscribes and resolves with everything received once "real" is there. */
    const listen = async (client: WirefanClient): Promise<{ received: Promise<unknown[]> }> => {
      const seen: unknown[] = [];
      let done!: (events: unknown[]) => void;
      const received = new Promise<unknown[]>((resolveEv) => (done = resolveEv));
      await client.connect();
      await client.subscribe("itest-news-eu", (ev) => {
        seen.push(ev.data);
        if (ev.data === "real") done(seen);
      });
      return { received };
    };
    try {
      const atPage = await listen(page);
      const atApp = await listen(app);

      const refused = new Promise<Error>((resolveEv) => page.on("error", resolveEv));
      page.publish("itest-news-eu", "forged");
      expect(await refused).toMatchObject({ code: "FORBIDDEN_SCOPE", op: "publish", channel: "itest-news-eu" });
      app.publish("itest-news-eu", "real");
      expect(await atPage.received).toEqual(["real"]);
      expect(await atApp.received).toEqual(["real"]);

      const elsewhere = await page.subscribe("itest-other").then(
        () => null,
        (e: unknown) => e,
      );
      expect(elsewhere).toBeInstanceOf(WirefanError);
      expect((elsewhere as WirefanError).code).toBe("FORBIDDEN_SCOPE");
    } finally {
      page.close();
      app.close();
    }
  });

  it("reconnects with a fresh socket_id and resubscribes after a server restart", async () => {
    const client = new WirefanClient({
      url: baseUrl,
      key: keyId,
      reconnect: { initialDelayMs: 100, maxDelayMs: 500, jitter: 0 },
    });
    try {
      await client.connect();
      const firstSid = client.socketId;
      const events: unknown[] = [];
      await client.subscribe("itest-reconnect", (ev) => events.push(ev.data));

      const reconnected = new Promise<void>((resolveEv) => {
        client.on("connected", ({ reconnected: re }) => {
          if (re) resolveEv();
        });
      });
      const resubscribed = new Promise<string[]>((resolveEv) => {
        client.on("resubscribed", ({ channels }) => resolveEv(channels));
      });

      // A real network drop: restart the server. The key survives (sqlite).
      await server.stop();
      await server.start();

      await reconnected;
      expect(client.socketId).not.toBe(firstSid);
      expect(await resubscribed).toEqual(["itest-reconnect"]);

      // The restored subscription still delivers.
      const other = new WirefanClient({ url: baseUrl, key: keyId, reconnect: false });
      await other.connect();
      await other.subscribe("itest-reconnect");
      other.publish("itest-reconnect", "post-reconnect");
      const start = Date.now();
      while (!events.includes("post-reconnect")) {
        if (Date.now() - start > 5000) throw new Error("event not delivered after reconnect");
        await new Promise((r) => setTimeout(r, 25));
      }
      other.close();
    } finally {
      client.close();
    }
  }, 20_000);

  it("stops for good when its key is revoked, and is refused with that key from then on", async () => {
    const { id } = await server.createKey("revoked");
    let dials = 0;
    const PlatformWebSocket = globalThis.WebSocket;
    vi.stubGlobal(
      "WebSocket",
      class extends PlatformWebSocket {
        constructor(url: string) {
          super(url);
          dials += 1;
        }
      },
    );
    const options = {
      url: baseUrl,
      key: id,
      reconnect: { initialDelayMs: 10, maxDelayMs: 10, jitter: 0 },
    };
    const live = new WirefanClient(options);
    const late = new WirefanClient(options);
    try {
      await live.connect();
      const closed = new Promise<string>((resolveEv) => {
        live.on("closed", ({ reason }) => resolveEv(reason));
      });
      await server.revokeKey(id);
      expect(await closed).toBe("key-revoked");
      await new Promise((r) => setTimeout(r, 200)); // twenty times the retry delay
      expect(dials).toBe(1);

      // The platform's own WebSocket and fetch, as an app would have them.
      const reasons: string[] = [];
      late.on("closed", ({ reason }) => reasons.push(reason));
      await expect(late.connect()).rejects.toThrow("refused the API key");
      expect(reasons).toEqual(["auth-failed"]);
    } finally {
      live.close();
      late.close();
      vi.unstubAllGlobals();
    }
  });
});

// Always-on canary so a run without the binary still reports why it skipped.
describe.runIf(!binary)("integration (skipped)", () => {
  it("skipped: wirefan binary not found (set WIREFAN_BIN or build at repo root)", () => {
    expect(binary).toBeNull();
  });
});
