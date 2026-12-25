// Who gets into a private channel: the app server's half, which is
// examples/token-route.mjs, and the browser's half, which the READMEs show.
// integration.test.ts runs both against the real server.

import { type Mock, afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { tokenRoute } from "../examples/token-route.mjs";
import { WirefanClient } from "../src/index.js";
import { FakeWSHarness, autoAccept, until } from "./fake-ws.js";
import { readmeAuthorize, readmes, serveTokenRoute } from "./readme.js";

const wirefan = { url: "https://relay.example.com", keyId: "01KEYID", keySecret: "s3cret" };
const wanted = { socketId: "01HKQ8M5YVF3T6X9N2Q1ZRWBP4", channel: "private-room" };
const TOKEN = "1714932000000:9f8ac41d:VXNlc2lnbg";

/** What the route calls to reach wirefan. A test that lets it says what comes back. */
let sign: Mock<typeof fetch>;

beforeEach(() => {
  sign = vi.fn<typeof fetch>(() => {
    throw new Error("the route asked wirefan for a token");
  });
  vi.stubGlobal("fetch", sign);
});

afterEach(() => {
  vi.unstubAllGlobals();
});

/** The one request wirefan got. */
function signRequest(): Request {
  expect(sign).toHaveBeenCalledOnce();
  return new Request(...sign.mock.calls[0]!);
}

describe("the token route", () => {
  function post(body: string): Request {
    return new Request("http://app.test/wirefan/token", { method: "POST", body });
  }

  it("returns a token to whoever canJoin lets in", async () => {
    sign.mockResolvedValue(Response.json({ token: TOKEN }));
    const canJoin = vi.fn(async (_request: Request, _channel: string) => true);
    const request = post(JSON.stringify(wanted));

    const res = await tokenRoute({ ...wirefan, canJoin })(request);
    expect(res.status).toBe(200);
    expect(await res.json()).toEqual({ token: TOKEN });
    expect(res.headers.get("cache-control")).toBe("no-store");

    expect(canJoin).toHaveBeenCalledOnce();
    expect(canJoin.mock.calls[0]![0]).toBe(request);
    expect(canJoin.mock.calls[0]![1]).toBe("private-room");

    const asked = signRequest();
    expect(asked.method).toBe("POST");
    expect(asked.url).toBe("https://relay.example.com/v1/auth/sign");
    expect(asked.headers.get("authorization")).toBe("Bearer 01KEYID:s3cret");
    expect(await asked.json()).toEqual({ socket_id: wanted.socketId, channel: "private-room" });
  });

  it.each<[string, unknown]>([
    ["false", false],
    ["a promise of false", Promise.resolve(false)],
    ["nothing, because it forgot to", undefined],
    ["something that is only truthy", { role: "guest" }],
  ])("answers 403 without asking wirefan when canJoin returns %s", async (_, verdict) => {
    const canJoin = (() => verdict) as () => boolean;
    const res = await tokenRoute({ ...wirefan, canJoin })(post(JSON.stringify(wanted)));
    expect(res.status).toBe(403);
    expect(sign).not.toHaveBeenCalled();
  });

  it("asks wirefan for nothing when canJoin throws", async () => {
    const canJoin = () => {
      throw new Error("no database");
    };
    const answer = tokenRoute({ ...wirefan, canJoin })(post(JSON.stringify(wanted)));
    await expect(answer).rejects.toThrow("no database");
    expect(sign).not.toHaveBeenCalled();
  });

  it.each([400, 401, 500, 503])("answers 502 with no token when wirefan answers %i", async (status) => {
    sign.mockResolvedValue(Response.json({ token: TOKEN }, { status }));
    const res = await tokenRoute({ ...wirefan, canJoin: () => true })(post(JSON.stringify(wanted)));
    expect(res.status).toBe(502);
    expect(await res.text()).toBe(`no token from wirefan (${status})`);
  });

  it("answers 502 when wirefan cannot be reached, without saying what the error was", async () => {
    // Node quotes a header it refuses, and this one holds the secret.
    sign.mockRejectedValue(new TypeError('"Bearer 01KEYID\n:s3cret" is an invalid header value.'));
    const res = await tokenRoute({ ...wirefan, canJoin: () => true })(post(JSON.stringify(wanted)));
    expect(res.status).toBe(502);
    expect(await res.text()).toBe("no token from wirefan (no answer)");
  });

  it.each([
    "",
    "{",
    "null",
    "{}",
    JSON.stringify({ channel: "private-room" }),
    JSON.stringify({ socketId: wanted.socketId }),
    // canJoin must be able to rely on getting a string.
    JSON.stringify({ ...wanted, channel: ["private-room"] }),
  ])("answers 400 to the body %j", async (body) => {
    const canJoin = vi.fn(() => true);
    const res = await tokenRoute({ ...wirefan, canJoin })(post(body));
    expect(res.status).toBe(400);
    expect(canJoin).not.toHaveBeenCalled();
    expect(sign).not.toHaveBeenCalled();
  });

  it("cannot be made without canJoin", () => {
    // @ts-expect-error: the types require it too.
    expect(() => tokenRoute(wirefan)).toThrow("canJoin");
  });
});

describe.each(readmes)("the authorize callback in %s", (path) => {
  const authorize = readmeAuthorize(path);

  it("returns the token it gets from the route", async () => {
    sign.mockResolvedValue(Response.json({ token: TOKEN }));
    serveTokenRoute(tokenRoute({ ...wirefan, canJoin: () => true }));
    expect(await authorize(wanted)).toBe(TOKEN);
    expect(await signRequest().json()).toEqual({
      socket_id: wanted.socketId,
      channel: "private-room",
    });
  });

  it("returns an empty string when the route says no", async () => {
    serveTokenRoute(tokenRoute({ ...wirefan, canJoin: () => false }));
    expect(await authorize(wanted)).toBe("");
  });

  it("does not cost the channel when the route fails for a moment after a reconnect", async () => {
    const answers = [
      Response.json({ token: "tok-1" }),
      Response.json({ error: "try again" }, { status: 500 }),
      Response.json({ token: "tok-2" }),
    ];
    serveTokenRoute(async () => answers.shift()!);
    const h = new FakeWSHarness();
    h.onDial = (ws, i) =>
      autoAccept(ws, `SID${i}`, {
        // The real server refuses a subscribe without a token in the same way.
        respond: (f) =>
          f.type === "subscribe" && !f.token
            ? { type: "error", code: "AUTH_FAILED", message: "invalid token", op: "subscribe", channel: f.channel }
            : undefined,
      });
    const client = new WirefanClient({
      url: "ws://localhost:8080",
      key: "k1",
      webSocket: h.ctor,
      reconnect: { initialDelayMs: 1, maxDelayMs: 8, jitter: 0 },
      authorize,
    });
    const errors: string[] = [];
    client.on("error", (e) => errors.push(e.message));
    const restored: string[][] = [];
    client.on("resubscribed", ({ channels }) => restored.push(channels));
    await client.connect();
    const sub = await client.subscribe("private-room");

    h.sockets[0]!.serverClose(1006, "blip");
    await until(() => restored.length > 0 || !sub.active, "the resubscribe to end", 10_000);
    expect(errors).toEqual([expect.stringContaining("500")]);
    expect(restored).toEqual([["private-room"]]);
    expect(h.sockets[1]!.sentFrames()).toEqual([
      { type: "subscribe", channel: "private-room", token: "tok-2" },
    ]);
    client.close();
  });
});
