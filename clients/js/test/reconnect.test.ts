import {
  afterEach,
  beforeEach,
  describe,
  expect,
  expectTypeOf,
  it,
  onTestFinished,
  vi,
} from "vitest";
import {
  AckTimeoutError,
  AuthorizeTimeoutError,
  ConnectionClosedError,
  WirefanClient,
  WirefanError,
  type ChannelEvent,
  type EventTargetLike,
  type FetchLike,
  type Subscription,
  type WirefanState,
} from "../src/index.js";
import { FakeWSHarness, autoAccept, until } from "./fake-ws.js";

const FAST = {
  initialDelayMs: 1,
  maxDelayMs: 8,
  multiplier: 2,
  jitter: 0,
};

function makeClient(
  harness: FakeWSHarness,
  extra: Partial<ConstructorParameters<typeof WirefanClient>[0]> = {},
): WirefanClient {
  return new WirefanClient({
    url: "ws://localhost:8080/v1/connect",
    key: "k1",
    webSocket: harness.ctor,
    reconnect: FAST,
    random: () => 0.5, // deterministic jitter midpoint
    ...extra,
  });
}

/** Every lifecycle event the client emits from here on, in order. */
function record(c: WirefanClient): [string, unknown][] {
  const seen: [string, unknown][] = [];
  for (const name of ["connected", "disconnected", "reconnecting", "closed"] as const) {
    c.on(name, (ev: unknown) => seen.push([name, ev]));
  }
  return seen;
}

/** What connect() ended with: null once connected, or the error. */
function outcomeOf(c: WirefanClient): Promise<unknown> {
  return c.connect().then(
    () => null,
    (e: unknown) => e,
  );
}

describe("reconnect", () => {
  it("reconnects after an unexpected close and resubscribes every channel", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => autoAccept(ws, `SID${i}`);
    const c = makeClient(h);
    const states: WirefanState[] = [];
    c.on("state", (s) => states.push(s.state));
    const resub: string[][] = [];
    c.on("resubscribed", (r) => resub.push(r.channels));

    await c.connect();
    const got: unknown[] = [];
    await c.subscribe("demo", (ev) => got.push(ev.data));
    await c.subscribe("other");

    // Server drops us (e.g. 1001 idle deadline).
    h.sockets[0]!.serverClose(1001, "going away");
    await until(() => c.state === "connected" && h.sockets.length === 2, "reconnect");

    expect(c.socketId).toBe("SID1");
    await until(() => resub.length === 1, "resubscribed event");
    expect(resub[0]!.sort()).toEqual(["demo", "other"]);
    const subs = h.sockets[1]!
      .sentFrames()
      .filter((f) => f.type === "subscribe")
      .map((f) => f.channel);
    expect(subs.sort()).toEqual(["demo", "other"]);

    // Handler still attached after reconnect.
    h.sockets[1]!.serverSend({ type: "event", channel: "demo", data: 42, id: "e" });
    expect(got).toEqual([42]);

    expect(states).toContain("reconnecting");
    c.close();
  });

  it("re-fetches tokens for private channels on resubscribe", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => autoAccept(ws, `SID${i}`);
    const tokens: string[] = [];
    let n = 0;
    const c = makeClient(h, {
      authorize: ({ socketId, channel }) => {
        const t = `tok-${socketId}-${channel}-${n++}`;
        tokens.push(t);
        return t;
      },
    });
    await c.connect();
    await c.subscribe("private-room");
    h.sockets[0]!.serverClose(1006, "");
    await until(() => c.state === "connected" && h.sockets.length === 2, "reconnect");
    await until(
      () => h.sockets[1]!.sentFrames().some((f) => f.type === "subscribe"),
      "resubscribe frame",
    );
    // Two distinct tokens, second bound to the new socket id.
    expect(tokens).toHaveLength(2);
    expect(tokens[1]).toContain("SID1");
    const frame = h.sockets[1]!
      .sentFrames()
      .find((f) => f.type === "subscribe")!;
    expect(frame.token).toBe(tokens[1]);
    c.close();
  });

  it("abandons an authorize() left in flight by a drop and re-fetches a token for the new socket", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => autoAccept(ws, `SID${i}`);
    const calls: string[] = [];
    let releaseStale!: (token: string) => void;
    const c = makeClient(h, {
      authorize: ({ socketId }) => {
        calls.push(socketId);
        if (calls.length === 1) {
          // First authorize hangs until the test releases it, simulating a
          // /v1/auth/sign round trip that outlives the WebSocket.
          return new Promise<string>((resolve) => {
            releaseStale = resolve;
          });
        }
        return Promise.resolve(`tok-for-${socketId}`);
      },
    });
    const resub: string[][] = [];
    c.on("resubscribed", (r) => resub.push(r.channels));
    await c.connect();
    const got: unknown[] = [];
    const sub = c.subscribe("private-room", (ev) => got.push(ev.data));
    const subOutcome = sub.then(
      (s) => s,
      (e: unknown) => e,
    );
    await until(() => calls.length === 1, "first authorize");

    // Drop while authorize() is still pending, then reconnect.
    h.sockets[0]!.serverClose(1006, "blip");
    await until(() => c.state === "connected" && h.sockets.length === 2, "reconnect");

    // The resubscribe must start a FRESH attempt (second authorize call,
    // bound to the new socket), not adopt the stale in-flight one.
    await until(() => calls.length === 2, "authorize re-invoked after reconnect");
    expect(calls).toEqual(["SID0", "SID1"]);
    // Ordering 1: the resubscribe is confirmed before the stale call returns.
    await until(() => resub.length === 1, "resubscribed event");

    // Now the stale authorize resolves with a token minted for the dead
    // socket. It must never reach the wire.
    releaseStale("tok-for-SID0");
    await new Promise((r) => setTimeout(r, 20)); // give the stale path time to (wrongly) send
    const subs = h.sockets[1]!.sentFrames().filter((f) => f.type === "subscribe");
    expect(subs).toEqual([
      { type: "subscribe", channel: "private-room", token: "tok-for-SID1" },
    ]);
    // The interrupted subscribe() adopts the resubscribe: it resolves with a
    // live handle and the caller's handler attached, instead of rejecting
    // while its channel lives on with no handler.
    const outcome = await subOutcome;
    expect(outcome).not.toBeInstanceOf(Error);
    expect((outcome as Subscription).active).toBe(true);
    h.sockets[1]!.serverSend({ type: "event", channel: "private-room", data: "hi", id: "e" });
    expect(got).toEqual(["hi"]);
    c.close();
  });

  it("adopts a resubscribe still in flight when the stale authorize() returns first", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => autoAccept(ws, `SID${i}`);
    const calls: string[] = [];
    const release: ((token: string) => void)[] = [];
    const c = makeClient(h, {
      authorize: ({ socketId }) => {
        calls.push(socketId);
        // Both calls hang until the test releases them.
        return new Promise<string>((resolve) => release.push(resolve));
      },
    });
    await c.connect();
    const got: unknown[] = [];
    let outcome: unknown = "pending";
    c.subscribe("private-room", (ev) => got.push(ev.data)).then(
      (s) => (outcome = s),
      (e: unknown) => (outcome = e),
    );
    await until(() => calls.length === 1, "first authorize");

    h.sockets[0]!.serverClose(1006, "blip");
    await until(() => calls.length === 2, "authorize re-invoked after reconnect");

    // Ordering 2: the stale call returns while the resubscribe's own
    // authorize() is still pending, so nothing is confirmed yet.
    release[0]!("tok-for-SID0");
    await new Promise((r) => setTimeout(r, 20));
    expect(outcome).toBe("pending");

    release[1]!("tok-for-SID1");
    await until(() => outcome !== "pending", "subscribe settles");
    expect(outcome).not.toBeInstanceOf(Error);
    expect((outcome as Subscription).active).toBe(true);
    const subs = h.sockets[1]!.sentFrames().filter((f) => f.type === "subscribe");
    expect(subs).toEqual([
      { type: "subscribe", channel: "private-room", token: "tok-for-SID1" },
    ]);
    h.sockets[1]!.serverSend({ type: "event", channel: "private-room", data: "hi", id: "e" });
    expect(got).toEqual(["hi"]);
    c.close();
  });

  it("an adopted resubscribe that is refused rejects the interrupted subscribe with the refusal", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) =>
      autoAccept(ws, `SID${i}`, {
        respond: (f) =>
          i === 1 && f.type === "subscribe"
            ? { type: "error", code: "AUTH_FAILED", message: "invalid token", op: "subscribe", channel: f.channel }
            : undefined,
      });
    const calls: string[] = [];
    const release: ((token: string) => void)[] = [];
    const c = makeClient(h, {
      authorize: ({ socketId }) => {
        calls.push(socketId);
        return new Promise<string>((resolve) => release.push(resolve));
      },
    });
    await c.connect();
    const outcome = c.subscribe("private-room", () => {}).then(
      () => null,
      (e: unknown) => e,
    );
    await until(() => calls.length === 1, "first authorize");
    h.sockets[0]!.serverClose(1006, "blip");
    await until(() => calls.length === 2, "authorize re-invoked after reconnect");

    // The stale call returns first, so subscribe() joins the resubscribe;
    // then that resubscribe is refused.
    release[0]!("tok-for-SID0");
    await new Promise((r) => setTimeout(r, 20));
    release[1]!("tok-for-SID1");
    const err = await outcome;
    expect(err).toBeInstanceOf(WirefanError);
    expect((err as WirefanError).code).toBe("AUTH_FAILED");
    c.close();
  });

  it("never adopts a channel the server refused, whichever authorize() returns first", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) =>
      autoAccept(ws, `SID${i}`, {
        respond: (f) =>
          i === 1 && f.type === "subscribe"
            ? { type: "error", code: "AUTH_FAILED", message: "invalid token", op: "subscribe", channel: f.channel }
            : undefined,
      });
    const calls: string[] = [];
    const release: ((token: string) => void)[] = [];
    const c = makeClient(h, {
      authorize: ({ socketId }) => {
        calls.push(socketId);
        return new Promise<string>((resolve) => release.push(resolve));
      },
    });
    await c.connect();
    const sub = c.subscribe("private-room", () => {});
    const outcome = sub.then(
      () => null,
      (e: unknown) => e,
    );
    await until(() => calls.length === 1, "first authorize");
    h.sockets[0]!.serverClose(1006, "blip");
    await until(() => calls.length === 2, "authorize re-invoked after reconnect");

    // Both return in the same tick: the refusal and the stale failure race.
    release[0]!("tok-for-SID0");
    release[1]!("tok-for-SID1");
    const err = await outcome;
    // The refusal either way (joined in time, or remembered on the dropped
    // record), and no third attempt for a refused channel.
    expect(err).toBeInstanceOf(WirefanError);
    expect((err as WirefanError).code).toBe("AUTH_FAILED");
    await new Promise((r) => setTimeout(r, 20));
    expect(calls).toEqual(["SID0", "SID1"]);
    c.close();
  });

  it("rejects the interrupted subscribe with the refusal when it lands before the stale authorize() returns", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) =>
      autoAccept(ws, `SID${i}`, {
        respond: (f) =>
          i === 1 && f.type === "subscribe"
            ? { type: "error", code: "AUTH_FAILED", message: "invalid token", op: "subscribe", channel: f.channel }
            : undefined,
      });
    const calls: string[] = [];
    const release: ((token: string) => void)[] = [];
    const c = makeClient(h, {
      authorize: ({ socketId }) => {
        calls.push(socketId);
        return new Promise<string>((resolve) => release.push(resolve));
      },
    });
    const errors: Error[] = [];
    c.on("error", (e) => errors.push(e));
    await c.connect();
    const outcome = c.subscribe("private-room", () => {}).then(
      () => null,
      (e: unknown) => e,
    );
    await until(() => calls.length === 1, "first authorize");
    h.sockets[0]!.serverClose(1006, "blip");
    await until(() => calls.length === 2, "authorize re-invoked after reconnect");

    // The resubscribe is refused and the channel dropped while the stale
    // call is still pending; only then does the stale call return.
    release[1]!("tok-for-SID1");
    await until(() => errors.length === 1, "refusal on the error event");
    release[0]!("tok-for-SID0");
    const err = await outcome;
    expect(c.state).toBe("connected");
    expect(err).toBeInstanceOf(WirefanError);
    expect(err).toBe(errors[0]);
    expect((err as WirefanError).code).toBe("AUTH_FAILED");
    c.close();
  });

  it("a failing interrupted subscribe() leaves a later caller's record for the same channel alone", async () => {
    const h = new FakeWSHarness();
    let seen = 0;
    h.onDial = (ws, i) =>
      autoAccept(ws, `SID${i}`, {
        // Only the resubscribe on the second connection is refused.
        respond: (f) =>
          i === 1 && f.type === "subscribe" && ++seen === 1
            ? { type: "error", code: "AUTH_FAILED", message: "invalid token", op: "subscribe", channel: f.channel }
            : undefined,
      });
    const calls: string[] = [];
    const release: ((token: string) => void)[] = [];
    const c = makeClient(h, {
      authorize: ({ socketId }) => {
        calls.push(socketId);
        return new Promise<string>((resolve) => release.push(resolve));
      },
    });
    const errors: Error[] = [];
    c.on("error", (e) => errors.push(e));
    await c.connect();
    const first = c.subscribe("private-room", () => {}).then(
      () => null,
      (e: unknown) => e,
    );
    await until(() => calls.length === 1, "first authorize");
    h.sockets[0]!.serverClose(1006, "blip");
    await until(() => calls.length === 2, "authorize re-invoked after reconnect");
    release[1]!("tok-for-SID1");
    await until(() => errors.length === 1, "refusal drops the channel");

    // A later caller (no handler) subscribes again while the stale
    // authorize() of the first call is still pending.
    const later = c.subscribe("private-room");
    await until(() => calls.length === 3, "authorize for the later call");
    release[0]!("tok-for-SID0");
    expect(await first).toBeInstanceOf(WirefanError);
    release[2]!("tok-for-SID1-again");
    const sub = await later;
    expect(sub.active).toBe(true);
    expect(h.sockets[1]!.sentFrames().filter((f) => f.type === "unsubscribe")).toEqual([]);
    c.close();
  });

  it("times out a handshake that never produces the connected frame and retries", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => {
      // First dial: the upgrade succeeds but the server goes silent (no
      // `connected` frame, no close). Second dial behaves.
      if (i === 0) ws.serverOpen();
      else autoAccept(ws, `SID${i}`);
    };
    const c = makeClient(h, { handshakeTimeoutMs: 20 });
    const events: string[] = [];
    c.on("disconnected", () => events.push("disconnected"));
    c.on("reconnecting", () => events.push("reconnecting"));
    await c.connect(); // resolves via the second dial, not by hanging forever
    expect(h.sockets.length).toBe(2);
    expect(c.socketId).toBe("SID1");
    expect(events).toContain("disconnected");
    expect(events).toContain("reconnecting");
    expect(h.sockets[0]!.closedWith?.reason).toBe("handshake-timeout");
    c.close();
  });

  it("handshake timeout with reconnect disabled closes the client instead of wedging it", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws) => ws.serverOpen(); // silent server
    const c = makeClient(h, { reconnect: false, handshakeTimeoutMs: 20 });
    const closed = new Promise<string>((resolve) => {
      c.on("closed", (ev) => resolve(ev.reason));
    });
    const err = await c.connect().then(
      () => null,
      (e: unknown) => e,
    );
    expect(err).toBeInstanceOf(ConnectionClosedError);
    expect(await closed).toBe("exhausted");
    expect(c.state).toBe("closed");
  });

  it("notices a failed dial that fires only an error event, as in Node 22", async () => {
    const h = new FakeWSHarness();
    let errors = 0;
    h.onDial = (ws, i) => {
      if (i > 0) return autoAccept(ws, `SID${i}`);
      // The socket stays in CONNECTING, no close event comes, and close()
      // fires error again.
      ws.close = () => {
        errors += 1;
        ws.onerror?.();
      };
      ws.close();
    };
    const c = makeClient(h); // with the default handshake timeout of 10 s
    const drops: unknown[] = [];
    c.on("disconnected", (d) => drops.push(d));
    await c.connect();
    expect(c.socketId).toBe("SID1");
    expect(errors).toBe(1);
    expect(drops).toEqual([{ code: 1006, willReconnect: true }]);
    c.close();
  });

  it.each([
    ["close()", "explicit"],
    ["the handshake timeout", "exhausted"],
    ["a refused key", "auth-failed"],
  ])("leaves no error event unhandled when %s ends a dial", async (how, reason) => {
    const h = new FakeWSHarness();
    const c = makeClient(h, {
      ...(how === "the handshake timeout" ? { handshakeTimeoutMs: 5, reconnect: false as const } : {}),
      // Asked after two failed dials. The answer comes while the third is out.
      fetch: async () => {
        await until(() => h.sockets.length === 3, "third dial");
        return { status: 401, text: async () => "invalid key\n" };
      },
    });
    const closed: string[] = [];
    c.on("closed", (ev) => closed.push(ev.reason));
    const unhandled = vi.fn();
    h.onDial = (ws, i) => {
      if (how === "a refused key" && i < 2) return ws.serverClose(1006, "");
      // As in the `ws` package, where closing a socket that is still connecting
      // fires `error` a moment later. Node exits when nothing handles that.
      ws.close = vi.fn(() => queueMicrotask(() => (ws.onerror ?? unhandled)()));
      if (how === "close()") c.close();
    };

    expect(await outcomeOf(c)).toBeInstanceOf(ConnectionClosedError);
    expect(closed).toEqual([reason]);
    expect(h.current.close).toHaveBeenCalledOnce();
    expect(unhandled).not.toHaveBeenCalled();
  });

  it("uses exponential backoff with a cap and deterministic jitter", async () => {
    const h = new FakeWSHarness();
    // Never accept: every dial is closed immediately.
    h.onDial = (ws) => ws.serverClose(1006, "refused");
    const c = makeClient(h, {
      reconnect: { ...FAST, maxAttempts: 5 },
    });
    const delays: number[] = [];
    c.on("reconnecting", (r) => delays.push(r.delayMs));
    const closed = new Promise<string>((resolve) => {
      c.on("closed", (ev) => resolve(ev.reason));
    });
    const err = await c.connect().then(
      () => null,
      (e: unknown) => e,
    );
    expect(err).toBeInstanceOf(ConnectionClosedError);
    expect(await closed).toBe("exhausted");
    // initial 1ms, x2 each attempt, capped at 8ms; jitter=0.
    expect(delays).toEqual([1, 2, 4, 8, 8]);
    expect(c.state).toBe("closed");
    expect(h.sockets.length).toBe(6); // initial dial + 5 retries
  });

  it("applies jitter from the injected random source", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws) => ws.serverClose(1006, "refused");
    const c = makeClient(h, {
      reconnect: { initialDelayMs: 100, maxDelayMs: 100, multiplier: 1, jitter: 0.5, maxAttempts: 1 },
      random: () => 1, // +full jitter -> 100 * 1.5
    });
    const delays: number[] = [];
    c.on("reconnecting", (r) => delays.push(r.delayMs));
    await c.connect().catch(() => {});
    expect(delays).toEqual([150]);
  });

  it.each(["initialDelayMs", "maxDelayMs", "multiplier", "jitter", "maxAttempts"])(
    "uses the default when %s is there but undefined or null",
    async (name) => {
      vi.useFakeTimers();
      onTestFinished(() => void vi.useRealTimers());
      for (const missing of [undefined, null]) {
        const h = new FakeWSHarness();
        h.onDial = (ws) => ws.serverClose(1006, "refused");
        const c = makeClient(h, { reconnect: { [name]: missing } });
        const delays: number[] = [];
        c.on("reconnecting", (r) => delays.push(r.delayMs));
        c.connect().catch(() => {});
        await vi.advanceTimersByTimeAsync(1_000);
        expect(delays).toEqual([300, 600, 1_200]);
        c.close();
      }
    },
  );

  it("never reconnects after an explicit close", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => autoAccept(ws, `SID${i}`);
    const c = makeClient(h);
    await c.connect();
    c.close();
    // Give any (buggy) reconnect timer a chance to fire.
    await new Promise((r) => setTimeout(r, 30));
    expect(h.sockets.length).toBe(1);
    expect(c.state).toBe("closed");
  });

  it("rejects in-flight subscribes when the connection drops", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => autoAccept(ws, `SID${i}`, { ackSubscribes: false });
    const c = makeClient(h);
    await c.connect();
    const p = c.subscribe("demo");
    await until(
      () => h.current.sentFrames().some((f) => f.type === "subscribe"),
      "subscribe frame",
    );
    h.sockets[0]!.serverClose(1006, "dropped");
    await expect(p).rejects.toBeInstanceOf(ConnectionClosedError);
    c.close();
  });

  it("keeps connect() pending across failed attempts and resolves when a later attempt succeeds", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => {
      if (i < 2) ws.serverClose(1006, "refused");
      else autoAccept(ws, "SID-final");
    };
    const c = makeClient(h);
    await c.connect(); // resolves on the third dial
    expect(c.socketId).toBe("SID-final");
    expect(h.sockets.length).toBe(3);
    c.close();
  });

  it("keeps connect() pending in a disconnected listener until the client is back", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => autoAccept(ws, `SID${i}`);
    const c = makeClient(h);
    await c.connect();
    await c.connect(); // resolves at once while the client is connected
    const seen: unknown[] = [];
    c.on("connected", (ev) => seen.push(ev.socketId));
    c.on("disconnected", async () => {
      await c.connect();
      seen.push(`connect() resolved with ${c.socketId}`);
      seen.push((await c.subscribe("demo")).active);
    });
    h.sockets[0]!.serverClose(1006, "blip");
    await until(() => seen.length === 3, "connect() and subscribe()");
    expect(seen).toEqual(["SID1", "connect() resolved with SID1", true]);
    c.close();
  });

  it("rejects connect() in a disconnected listener when that drop ends the client", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => autoAccept(ws, `SID${i}`);
    const c = makeClient(h, { reconnect: false });
    await c.connect();
    const outcome = new Promise((resolve) => c.on("disconnected", () => resolve(outcomeOf(c))));
    h.sockets[0]!.serverClose(1006, "blip");
    expect(await outcome).toBeInstanceOf(ConnectionClosedError);
    expect(c.state).toBe("closed");
  });

  it("reports reconnected=false on the first connection even when the first dial failed", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => {
      if (i === 0) ws.serverClose(1006, "refused");
      else autoAccept(ws, `SID${i}`);
    };
    const c = makeClient(h);
    const seen: boolean[] = [];
    c.on("connected", (ev) => seen.push(ev.reconnected));
    await c.connect(); // resolves on the second dial
    expect(h.sockets.length).toBe(2);
    expect(seen).toEqual([false]);

    // A later drop and recovery is a genuine reconnect.
    h.sockets[1]!.serverClose(1006, "blip");
    await until(() => seen.length === 2, "second connected event");
    expect(seen).toEqual([false, true]);
    c.close();
  });

  it("counts attempts from the last connection, so a client that recovers never runs out", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => autoAccept(ws, `SID${i}`);
    const c = makeClient(h, { reconnect: { ...FAST, maxAttempts: 2 } });
    const retries: unknown[] = [];
    c.on("reconnecting", (r) => retries.push(r));
    await c.connect();
    for (let i = 1; i <= 4; i++) {
      h.current.serverClose(1006, "blip");
      await until(() => c.socketId === `SID${i}`, `connection ${i}`);
    }
    expect(retries).toEqual(Array(4).fill({ attempt: 1, delayMs: 1 }));
    c.close();
  });

  it("emits disconnected with willReconnect=false when reconnect is disabled", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws) => autoAccept(ws, "S");
    const c = makeClient(h, { reconnect: false });
    const events: boolean[] = [];
    c.on("disconnected", (d) => events.push(d.willReconnect));
    await c.connect();
    h.sockets[0]!.serverClose(1001, "bye");
    await until(() => c.state === "closed", "closed state");
    expect(events).toEqual([false]);
    expect(h.sockets.length).toBe(1);
  });
});

// On fake timers, so a dial happens only when a test moves the clock. While
// every dial fails they come at 0, 1, 3, 7 and 15 ms, and then every 8 ms.
describe("when the server refuses or revokes the key", () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });
  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  type Answer = { status: number; body: string } | Error;

  /** A fetch that gives these answers in turn, and then the last one for good. */
  function answers(...script: Answer[]): { fetch: FetchLike; asked: string[] } {
    const asked: string[] = [];
    const fetch: FetchLike = async (url) => {
      const answer = script[Math.min(asked.length, script.length - 1)]!;
      asked.push(url);
      if (answer instanceof Error) throw answer;
      return { status: answer.status, text: async () => answer.body };
    };
    return { fetch, asked };
  }

  /** A fetch that answers when the test says so. */
  function held({ heedsAbort = true } = {}) {
    const calls: { signal: AbortSignal; answer: (status: number, body: string) => void }[] = [];
    const fetch: FetchLike = (_url, { signal }) =>
      new Promise((resolve, reject) => {
        if (heedsAbort) signal.addEventListener("abort", () => reject(signal.reason));
        calls.push({
          signal,
          answer: (status, body) => resolve({ status, text: async () => body }),
        });
      });
    return { fetch, calls };
  }

  it.each([
    ["with reconnect on", FAST],
    ["with reconnect: false", false],
  ] as const)("closes for good on 1008 key revoked, %s", async (_, reconnect) => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => autoAccept(ws, `SID${i}`);
    const c = makeClient(h, { reconnect });
    await c.connect();
    const sub = await c.subscribe("demo", () => {});
    const seen = record(c);

    h.sockets[0]!.serverClose(1008, "key revoked");
    expect(seen).toEqual([
      ["disconnected", { code: 1008, reason: "key revoked", willReconnect: false }],
      ["closed", { reason: "key-revoked" }],
    ]);
    expect(c.state).toBe("closed");
    expect(sub.active).toBe(false);
    expect(vi.getTimerCount()).toBe(0); // nothing is left that could dial again
    expect(h.sockets).toHaveLength(1);
  });

  it("rejects connect() when the key is revoked before the connected frame", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws) => {
      ws.serverOpen();
      ws.serverClose(1008, "key revoked");
    };
    const c = makeClient(h);
    const seen = record(c);
    const err = await outcomeOf(c);
    expect(err).toBeInstanceOf(ConnectionClosedError);
    expect(err).toMatchObject({ closeCode: 1008, reason: "key revoked" });
    expect(seen.at(-1)).toEqual(["closed", { reason: "key-revoked" }]);
    expect(vi.getTimerCount()).toBe(0);
  });

  it.each([
    [1008, "slow consumer"],
    [1001, "key revoked"], // the server never sends this pair
  ])("still reconnects after %i %s", async (code, reason) => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => autoAccept(ws, `SID${i}`);
    const c = makeClient(h);
    await c.connect();
    h.sockets[0]!.serverClose(code, reason);
    await vi.advanceTimersByTimeAsync(1);
    expect(c.socketId).toBe("SID1");
    c.close();
  });

  it.each([
    ["ws://localhost:8080", "http://localhost:8080/v1/connect?key=k1"],
    ["wss://relay.example.com/ws", "https://relay.example.com/ws?key=k1"],
  ])("asks %s why after two failed dials, and closes on 401 invalid key", async (url, asks) => {
    const h = new FakeWSHarness();
    h.onDial = (ws) => ws.serverClose(1006, "");
    const { fetch, asked } = answers({ status: 401, body: "invalid key\n" });
    const c = makeClient(h, { url, fetch });
    const seen = record(c);
    const outcome = outcomeOf(c);
    await vi.advanceTimersByTimeAsync(100);

    const err = await outcome;
    expect(err).toBeInstanceOf(ConnectionClosedError);
    expect((err as Error).message).toContain("refused the API key");
    expect(asked).toEqual([asks]);
    expect(h.sockets).toHaveLength(2);
    expect(seen.map(([name]) => name)).toEqual([
      "disconnected",
      "reconnecting",
      "disconnected",
      "reconnecting",
      "closed",
    ]);
    expect(seen.at(-1)).toEqual(["closed", { reason: "auth-failed" }]);
    expect(c.state).toBe("closed");
    expect(vi.getTimerCount()).toBe(0);
  });

  it.each<[string, Answer]>([
    ["a 401 from something in front of the server", { status: 401, body: "Please log in" }],
    ["503 key store unavailable", { status: 503, body: "key store unavailable\n" }],
    ["426, so the key is fine", { status: 426, body: "expected Upgrade\n" }],
    ["no answer", new TypeError("Failed to fetch")],
  ])("keeps retrying after %s", async (_, answer) => {
    const h = new FakeWSHarness();
    // The dials at 0, 1, 3 and 7 ms fail, and the one at 15 ms works.
    h.onDial = (ws, i) => (i < 4 ? ws.serverClose(1006, "") : autoAccept(ws, `SID${i}`));
    const { fetch, asked } = answers(answer);
    const c = makeClient(h, { fetch });
    const hints: unknown[] = [];
    c.on("reconnecting", (r) => hints.push(r.hint));
    const outcome = outcomeOf(c);
    await vi.advanceTimersByTimeAsync(15);
    expect(await outcome).toBeNull();
    expect(asked).toHaveLength(3); // after the second, third and fourth failure
    expect(hints).toEqual([undefined, undefined, undefined, undefined]);
    c.close();
  });

  it.each([
    [429, "too many connections from this IP\n", "ip-cap"],
    [503, "draining\n", "draining"],
  ])("puts a %i on the reconnecting events that follow, until it connects", async (status, body, hint) => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => (i < 4 ? ws.serverClose(1006, "") : autoAccept(ws, `SID${i}`));
    const c = makeClient(h, { fetch: answers({ status, body }).fetch });
    const hints: unknown[] = [];
    c.on("reconnecting", (r) => hints.push(r.hint));
    const outcome = outcomeOf(c);
    await vi.advanceTimersByTimeAsync(15);
    expect(await outcome).toBeNull();
    expect(hints).toEqual([undefined, undefined, hint, hint]);

    // A later drop says nothing about why until the server is asked again.
    h.current.serverClose(1006, "");
    expect(hints).toHaveLength(5);
    expect(hints[4]).toBeUndefined();
    c.close();
  });

  it("keeps the hint while the server gives no answer and drops it when the reason changes", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws) => ws.serverClose(1006, "");
    const { fetch } = answers(
      { status: 429, body: "too many connections from this IP\n" },
      new TypeError("Failed to fetch"),
      { status: 503, body: "key store unavailable\n" },
    );
    const c = makeClient(h, { fetch });
    const hints: unknown[] = [];
    c.on("reconnecting", (r) => hints.push(r.hint));
    const outcome = outcomeOf(c);
    await vi.advanceTimersByTimeAsync(15);
    expect(hints).toEqual([undefined, undefined, "ip-cap", "ip-cap", undefined]);
    c.close();
    expect(await outcome).toBeInstanceOf(ConnectionClosedError);
  });

  it("asks nothing after a single failed dial", async () => {
    const h = new FakeWSHarness();
    // Every other dial works: one failure before the first connection, and
    // one more after that connection drops.
    h.onDial = (ws, i) => (i % 2 === 0 ? ws.serverClose(1006, "") : autoAccept(ws, `SID${i}`));
    const { fetch, asked } = answers({ status: 401, body: "invalid key\n" });
    const c = makeClient(h, { fetch });
    const outcome = outcomeOf(c);
    await vi.advanceTimersByTimeAsync(1);
    expect(await outcome).toBeNull();
    h.current.serverClose(1006, "");
    await vi.advanceTimersByTimeAsync(3);
    expect(c.socketId).toBe("SID3");
    expect(asked).toEqual([]);
    c.close();
  });

  it("asks one question at a time and gives up on it after handshakeTimeoutMs", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws) => ws.serverClose(1006, "");
    const { fetch, calls } = held();
    const c = makeClient(h, { fetch, handshakeTimeoutMs: 100 });
    const outcome = outcomeOf(c);
    // Asked at 1 ms, so it may take until 101 ms.
    await vi.advanceTimersByTimeAsync(100);
    expect(h.sockets.length).toBeGreaterThan(10); // the retries did not wait for it
    expect(calls).toHaveLength(1);
    expect(calls[0]!.signal.aborted).toBe(false);

    await vi.advanceTimersByTimeAsync(10);
    expect(calls[0]!.signal.aborted).toBe(true);
    expect(calls).toHaveLength(2);
    c.close();
    expect(await outcome).toBeInstanceOf(ConnectionClosedError);
  });

  it("ignores an answer that arrives after it connected", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => (i < 2 ? ws.serverClose(1006, "") : autoAccept(ws, `SID${i}`));
    const { fetch, calls } = held({ heedsAbort: false });
    const c = makeClient(h, { fetch });
    const outcome = outcomeOf(c);
    await vi.advanceTimersByTimeAsync(3);
    expect(await outcome).toBeNull();
    expect(calls).toHaveLength(1);
    expect(calls[0]!.signal.aborted).toBe(true);

    calls[0]!.answer(401, "invalid key\n");
    await vi.advanceTimersByTimeAsync(100);
    expect(c.state).toBe("connected");
    c.close();
  });

  it.each([
    ["explicit", Number.POSITIVE_INFINITY],
    ["exhausted", 2],
  ])("ignores an answer that arrives after it closed (%s)", async (reason, maxAttempts) => {
    const h = new FakeWSHarness();
    h.onDial = (ws) => ws.serverClose(1006, "");
    const { fetch, calls } = held({ heedsAbort: false });
    const c = makeClient(h, { fetch, reconnect: { ...FAST, maxAttempts } });
    const closed: string[] = [];
    c.on("closed", (ev) => closed.push(ev.reason));
    const outcome = outcomeOf(c);
    // Three dials have failed, which is all that "exhausted" allows.
    await vi.advanceTimersByTimeAsync(3);
    c.close();
    expect(await outcome).toBeInstanceOf(ConnectionClosedError);
    expect(calls).toHaveLength(1);
    expect(calls[0]!.signal.aborted).toBe(true);
    expect(vi.getTimerCount()).toBe(0);

    calls[0]!.answer(401, "invalid key\n");
    await vi.advanceTimersByTimeAsync(100);
    expect(closed).toEqual([reason]);
  });

  it("asks with the global fetch by default, and never as a method of the client", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws) => ws.serverClose(1006, "");
    const receivers: unknown[] = [];
    vi.stubGlobal("WebSocket", h.ctor);
    vi.stubGlobal("fetch", function (this: unknown) {
      receivers.push(this);
      return Promise.resolve({ status: 401, text: async () => "invalid key\n" });
    });
    for (const extra of [{}, { webSocket: h.ctor, fetch: globalThis.fetch }]) {
      const c = new WirefanClient({ url: "ws://localhost:8080", key: "k1", reconnect: FAST, ...extra });
      const outcome = outcomeOf(c);
      await vi.advanceTimersByTimeAsync(10);
      expect(await outcome).toBeInstanceOf(ConnectionClosedError);
      expect(c.state).toBe("closed");
    }
    // A browser throws "Illegal invocation" for any other receiver.
    expect(receivers).toEqual([globalThis, undefined]);
  });

  it("asks nothing with an injected webSocket and no fetch option, with fetch: false, or once it has given up", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws) => ws.serverClose(1006, "");
    const fetch = vi.fn();
    vi.stubGlobal("WebSocket", h.ctor);
    vi.stubGlobal("fetch", fetch);
    const cases = [
      { webSocket: h.ctor },
      { fetch: false as const },
      { reconnect: { ...FAST, maxAttempts: 1 } }, // the second failure is the last
    ];
    for (const extra of cases) {
      const c = new WirefanClient({
        url: "ws://localhost:8080",
        key: "k1",
        reconnect: { ...FAST, maxAttempts: 5 },
        ...extra,
      });
      const closed: string[] = [];
      c.on("closed", (ev) => closed.push(ev.reason));
      const outcome = outcomeOf(c);
      await vi.advanceTimersByTimeAsync(100);
      expect(await outcome).toBeInstanceOf(ConnectionClosedError);
      expect(closed).toEqual(["exhausted"]);
    }
    expect(fetch).not.toHaveBeenCalled();
  });

  /** close() from a listener for one event, or for one new state. */
  const closeOn: Record<string, (c: WirefanClient) => void> = {
    "the connecting state": (c) => c.on("state", (s) => s.state === "connecting" && c.close()),
    disconnected: (c) => c.on("disconnected", () => c.close()),
    "the reconnecting state": (c) => c.on("state", (s) => s.state === "reconnecting" && c.close()),
    reconnecting: (c) => c.on("reconnecting", () => c.close()),
  };
  it.each(Object.keys(closeOn))("stays closed when a listener calls close() on %s", async (when) => {
    const h = new FakeWSHarness();
    h.onDial = (ws) => ws.serverClose(1006, "");
    const c = makeClient(h);
    const seen = record(c); // first, so that it hears of each event before close() does
    closeOn[when]!(c);
    const outcome = outcomeOf(c);
    await vi.advanceTimersByTimeAsync(0);

    expect(await outcome).toBeInstanceOf(ConnectionClosedError);
    expect(seen.filter(([name]) => name === "closed")).toEqual([["closed", { reason: "explicit" }]]);
    expect(seen.at(-1)![0]).toBe("closed");
    expect(c.state).toBe("closed");
    expect(vi.getTimerCount()).toBe(0);
    expect(h.sockets).toHaveLength(when === "the connecting state" ? 0 : 1);
  });

  it("asks nothing when a listener calls close() on the drop that would make it ask", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws) => ws.serverClose(1006, "");
    const { fetch, asked } = answers({ status: 401, body: "invalid key\n" });
    const c = makeClient(h, { fetch });
    const seen = record(c);
    c.on("reconnecting", (r) => r.attempt === 2 && c.close());
    const outcome = outcomeOf(c);
    await vi.advanceTimersByTimeAsync(100);

    expect(await outcome).toBeInstanceOf(ConnectionClosedError);
    expect(h.sockets).toHaveLength(2);
    expect(asked).toEqual([]);
    expect(seen.filter(([name]) => name === "closed")).toEqual([["closed", { reason: "explicit" }]]);
  });
});

// On fake timers, with the default backoff and no jitter. While every dial
// fails they come at 0, 300, 900, 2100, 4500, 9300 and 18900 ms, and then every
// 15 s.
describe("when the network may be back", () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });
  afterEach(() => {
    vi.restoreAllMocks();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  type Listener = Parameters<EventTargetLike["addEventListener"]>[1];

  /** Stands in for `window`, and shows which listeners it holds. */
  class FakeWindow implements EventTargetLike {
    held: { type: string; listener: Listener }[] = [];

    addEventListener(type: string, listener: Listener): void {
      this.held.push({ type, listener });
    }

    removeEventListener(type: string, listener: Listener): void {
      this.held = this.held.filter((l) => l.type !== type || l.listener !== listener);
    }

    fire(type: string, persisted = false): void {
      for (const l of this.held) if (l.type === type) l.listener({ type, persisted });
    }
  }

  /** A client that has just failed its seventh dial, so the next is 15 s away. */
  async function waitingClient(reconnect = {}) {
    const h = new FakeWSHarness();
    h.onDial = (ws) => ws.serverClose(1006, "");
    const win = new FakeWindow();
    const c = makeClient(h, { reconnect, eventTarget: win });
    const retries: unknown[] = [];
    c.on("reconnecting", (r) => retries.push(r));
    c.connect().catch(() => {});
    await vi.advanceTimersByTimeAsync(18_900);
    expect(h.sockets).toHaveLength(7);
    expect(retries.splice(0).at(-1)).toEqual({ attempt: 7, delayMs: 15_000 });
    return { h, win, c, retries };
  }

  it.each([
    ["online", false],
    ["visibilitychange", false],
    ["pageshow", true],
  ])("dials soon after %s, once, and starts the backoff over", async (type, persisted) => {
    const { h, win, c, retries } = await waitingClient();
    await vi.advanceTimersByTimeAsync(1_500);
    win.fire(type, persisted);
    if (type !== "pageshow") win.fire(type, persisted); // a page returns only once
    expect(retries).toEqual([{ attempt: 1, delayMs: 300 }]);
    expect(vi.getTimerCount()).toBe(1); // in place of the old retry, not next to it
    await vi.advanceTimersByTimeAsync(299);
    expect(h.sockets).toHaveLength(7);
    await vi.advanceTimersByTimeAsync(1);
    expect(h.sockets).toHaveLength(8);
    // That dial failed as well: the second step comes next, not the cap.
    expect(retries.at(-1)).toEqual({ attempt: 2, delayMs: 600 });
    await vi.advanceTimersByTimeAsync(600);
    expect(h.sockets).toHaveLength(9);
    c.close();
  });

  it("keeps a second between the last dial and one that an event moves up", async () => {
    const { h, win, c, retries } = await waitingClient();
    win.fire("online");
    await vi.advanceTimersByTimeAsync(400);
    win.fire("online");
    expect(retries).toEqual([{ attempt: 1, delayMs: 1_000 }]);
    await vi.advanceTimersByTimeAsync(599);
    expect(h.sockets).toHaveLength(7);
    await vi.advanceTimersByTimeAsync(1);
    expect(h.sockets).toHaveLength(8);
    c.close();
  });

  it("leaves a retry in place that comes sooner anyway, and still starts the backoff over", async () => {
    const { h, win, c, retries } = await waitingClient();
    await vi.advanceTimersByTimeAsync(14_800);
    win.fire("online");
    expect(retries).toEqual([]);
    await vi.advanceTimersByTimeAsync(200);
    expect(h.sockets).toHaveLength(8);
    expect(retries).toEqual([{ attempt: 2, delayMs: 600 }]);
    c.close();
  });

  it.each([
    ["ahead, as after a laptop slept", 3_600_000],
    ["back", -3_600_000],
  ])("is not thrown off by a wall clock that jumps an hour %s", async (_, jump) => {
    const { win, c, retries } = await waitingClient();
    await vi.advanceTimersByTimeAsync(1_500);
    vi.setSystemTime(Date.now() + jump); // the timers do not notice
    win.fire("online");
    expect(retries).toEqual([{ attempt: 1, delayMs: 300 }]);
    c.close();
  });

  it("dials soon after the page returns from a cache in which its timers stood still", async () => {
    const { h, win, c, retries } = await waitingClient();
    await vi.advanceTimersByTimeAsync(1_500);
    // A minute away. Firefox and Safari stop the timers of a cached page, but
    // not performance.now(), so the retry looks overdue with 13.5 s to go.
    const now = performance.now.bind(performance);
    vi.spyOn(performance, "now").mockImplementation(() => now() + 60_000);
    win.fire("visibilitychange");
    win.fire("pageshow", true);
    expect(retries).toEqual([{ attempt: 1, delayMs: 300 }]);
    expect(vi.getTimerCount()).toBe(1);
    await vi.advanceTimersByTimeAsync(300);
    expect(h.sockets).toHaveLength(8);
    c.close();
  });

  it("gives a client that had nearly given up all of its attempts again", async () => {
    const { h, win, c } = await waitingClient({ maxAttempts: 8 });
    const closed: string[] = [];
    c.on("closed", (ev) => closed.push(ev.reason));
    await vi.advanceTimersByTimeAsync(1_500);
    win.fire("online");
    // Eight dials from here: six within 18.9 s, as after a drop, and two more
    // that wait 15 s each.
    await vi.advanceTimersByTimeAsync(48_899);
    expect(closed).toEqual([]);
    await vi.advanceTimersByTimeAsync(1);
    expect(closed).toEqual(["exhausted"]);
    expect(h.sockets).toHaveLength(7 + 8);
    expect(win.held).toEqual([]);
  });

  it("ignores a page that gets hidden, and one that was not restored from the cache", async () => {
    const { h, win, c, retries } = await waitingClient();
    await vi.advanceTimersByTimeAsync(1_500);
    vi.stubGlobal("document", { visibilityState: "hidden" });
    win.fire("visibilitychange");
    win.fire("pageshow", false);
    await vi.advanceTimersByTimeAsync(1_000);
    expect(retries).toEqual([]);
    expect(h.sockets).toHaveLength(7);

    vi.stubGlobal("document", { visibilityState: "visible" });
    win.fire("visibilitychange");
    expect(retries).toEqual([{ attempt: 1, delayMs: 300 }]);
    c.close();
  });

  /** Two seconds into the last dial that maxAttempts allows. It gets no answer. */
  async function lastDial() {
    const { h, win, c, retries } = await waitingClient({ maxAttempts: 7 });
    const closed: string[] = [];
    c.on("closed", (ev) => closed.push(ev.reason));
    h.onDial = null;
    await vi.advanceTimersByTimeAsync(15_000 + 2_000);
    expect(h.sockets).toHaveLength(8);
    return { h, win, c, retries, closed };
  }

  it.each([
    ["online", false],
    ["visibilitychange", false],
    ["pageshow", true],
  ])("starts the count over for %s during a dial, which counts once that dial fails", async (type, persisted) => {
    const { h, win, c, retries, closed } = await lastDial();
    win.fire(type, persisted);
    await vi.advanceTimersByTimeAsync(7_999);
    expect(h.sockets).toHaveLength(8); // no second dial next to the one that is out
    expect(retries).toEqual([]);
    await vi.advanceTimersByTimeAsync(1); // the handshake timeout ends that one
    expect(closed).toEqual([]);
    expect(retries).toEqual([{ attempt: 1, delayMs: 300 }]);
    await vi.advanceTimersByTimeAsync(300);
    expect(h.sockets).toHaveLength(9);
    c.close();
  });

  it("does not start it over during a dial for a page that gets hidden or was not cached", async () => {
    const { h, win, closed } = await lastDial();
    vi.stubGlobal("document", { visibilityState: "hidden" });
    win.fire("visibilitychange");
    win.fire("pageshow", false);
    await vi.advanceTimersByTimeAsync(8_000);
    expect(closed).toEqual(["exhausted"]);
    expect(h.sockets).toHaveLength(8);
  });

  it("neither dials again nor reports anything while it is dialing or connected", async () => {
    const h = new FakeWSHarness();
    h.onDial = null; // the first dial hangs until the test accepts it
    const win = new FakeWindow();
    const c = makeClient(h, { eventTarget: win });
    const outcome = outcomeOf(c);
    const seen = record(c);
    const fireAll = async () => {
      win.fire("online");
      win.fire("visibilitychange");
      win.fire("pageshow", true);
      await vi.advanceTimersByTimeAsync(5_000);
    };
    await fireAll();
    autoAccept(h.current, "SID0");
    expect(await outcome).toBeNull();
    await fireAll();
    expect(h.sockets).toHaveLength(1);
    expect(seen.map(([name]) => name)).toEqual(["connected"]);
    // Nor did they use up a step of the next backoff.
    h.current.serverClose(1006, "");
    expect(seen.at(-1)).toEqual(["reconnecting", { attempt: 1, delayMs: 1 }]);
    c.close();
  });

  it("stays closed when a listener calls close() on the reconnecting event it causes", async () => {
    const { h, win, c } = await waitingClient();
    await vi.advanceTimersByTimeAsync(1_500);
    c.on("reconnecting", () => c.close());
    win.fire("online");
    expect(c.state).toBe("closed");
    expect(vi.getTimerCount()).toBe(0);
    expect(h.sockets).toHaveLength(7);
  });

  it("listens from connect() until the client ends", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => autoAccept(ws, `SID${i}`);
    const win = new FakeWindow();
    const c = makeClient(h, { eventTarget: win });
    expect(win.held).toEqual([]);
    await c.connect();
    expect(win.held.map((l) => l.type)).toEqual(["online", "visibilitychange", "pageshow"]);
    h.current.serverClose(1006, "");
    await vi.advanceTimersByTimeAsync(1);
    expect(c.socketId).toBe("SID1");
    expect(win.held).toHaveLength(3);
    c.close();
    expect(win.held).toEqual([]);
  });

  it("leaves no listener behind when the app closes it before the first dial", async () => {
    const win = new FakeWindow();
    const c = makeClient(new FakeWSHarness(), { eventTarget: win });
    c.on("state", (s) => s.state === "connecting" && c.close());
    expect(await outcomeOf(c)).toBeInstanceOf(ConnectionClosedError);
    expect(win.held).toEqual([]);
  });

  it("listens on globalThis where that is an event target, unless eventTarget is false", async () => {
    expectTypeOf<Window>().toExtend<EventTargetLike>();
    // Node's is none, so there the client listens to nothing.
    expect(globalThis.addEventListener).toBeUndefined();
    const win = new FakeWindow();
    vi.stubGlobal("addEventListener", win.addEventListener.bind(win));
    vi.stubGlobal("removeEventListener", win.removeEventListener.bind(win));
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => autoAccept(ws, `SID${i}`);
    const off = makeClient(h, { eventTarget: false });
    await off.connect();
    expect(win.held).toEqual([]);
    const on = makeClient(h);
    await on.connect();
    expect(win.held).toHaveLength(3);
    off.close();
    on.close();
    expect(win.held).toEqual([]);
  });
});

describe("resubscribe failures", () => {
  function subscribesOn(h: FakeWSHarness, i: number): Record<string, unknown>[] {
    return h.sockets[i]!.sentFrames().filter((f) => f.type === "subscribe");
  }

  it("keeps a channel whose resubscribe was cut by a second drop and restores it on the next connection", async () => {
    const h = new FakeWSHarness();
    // The second connection never acks, so its resubscribe is still in
    // flight when that connection drops too.
    h.onDial = (ws, i) => autoAccept(ws, `SID${i}`, { ackSubscribes: i !== 1 });
    const c = makeClient(h);
    const errors: Error[] = [];
    c.on("error", (e) => errors.push(e));
    const resub: string[][] = [];
    c.on("resubscribed", (r) => resub.push(r.channels));
    await c.connect();
    const got: unknown[] = [];
    await c.subscribe("demo", (ev) => got.push(ev.data));

    h.sockets[0]!.serverClose(1006, "blip");
    await until(
      () => h.sockets.length === 2 && subscribesOn(h, 1).length === 1,
      "resubscribe frame on the second connection",
    );
    h.sockets[1]!.serverClose(1006, "blip again");
    await until(() => h.sockets.length === 3 && c.state === "connected", "third connection");
    await until(() => resub.length === 1, "resubscribed event");

    expect(resub[0]).toEqual(["demo"]);
    expect(subscribesOn(h, 2)).toEqual([{ type: "subscribe", channel: "demo" }]);
    h.sockets[2]!.serverSend({ type: "event", channel: "demo", data: "still here", id: "e" });
    expect(got).toEqual(["still here"]);
    // A drop is not a channel failure: the disconnected event covers it.
    expect(errors).toEqual([]);
    c.close();
  });

  it("retries a resubscribe whose ack timed out", async () => {
    const h = new FakeWSHarness();
    let seen = 0;
    h.onDial = (ws, i) =>
      autoAccept(ws, `SID${i}`, {
        // The first resubscribe on the second connection goes unanswered.
        respond: (f) => (i === 1 && f.type === "subscribe" && ++seen === 1 ? null : undefined),
      });
    const c = makeClient(h, { ackTimeoutMs: 30 });
    const errors: Error[] = [];
    c.on("error", (e) => errors.push(e));
    const resub: string[][] = [];
    c.on("resubscribed", (r) => resub.push(r.channels));
    await c.connect();
    const got: unknown[] = [];
    await c.subscribe("demo", (ev) => got.push(ev.data));

    h.sockets[0]!.serverClose(1006, "blip");
    await until(() => resub.length === 1, "resubscribed after the retry");

    expect(resub[0]).toEqual(["demo"]);
    expect(subscribesOn(h, 1)).toHaveLength(2);
    expect(errors).toHaveLength(1);
    expect(errors[0]).toBeInstanceOf(AckTimeoutError);
    h.sockets[1]!.serverSend({ type: "event", channel: "demo", data: 1, id: "e" });
    expect(got).toEqual([1]);
    c.close();
  });

  it.each([
    // Older server: the error frame names no op, so it is attributed FIFO.
    ["RATE_LIMITED", false],
    // Newer server: op and channel route it exactly.
    ["RATE_LIMITED", true],
    ["RATE_LIMITED_CONN", true],
    // The subscribe lost a race with the server's registry sweeper, which
    // docs/PROTOCOL.md section 7 defines as safe to retry.
    ["SUBSCRIBE_FAILED", false],
    ["SUBSCRIBE_FAILED", true],
  ])(
    "retries a resubscribe refused with %s (op named: %s) after a backoff",
    async (code, named) => {
      const h = new FakeWSHarness();
      let seen = 0;
      h.onDial = (ws, i) =>
        autoAccept(ws, `SID${i}`, {
          // A reconnect herd: the first two resubscribes are rate limited.
          respond: (f) => {
            if (i !== 1 || f.type !== "subscribe" || ++seen > 2) return undefined;
            return {
              type: "error",
              code,
              message: "slow down",
              ...(named ? { op: "subscribe", channel: f.channel } : {}),
            };
          },
        });
      // The default 10 s ack timeout rules out a retry driven by the timer.
      const c = makeClient(h);
      const errors: Error[] = [];
      c.on("error", (e) => errors.push(e));
      const resub: string[][] = [];
      c.on("resubscribed", (r) => resub.push(r.channels));
      await c.connect();
      const got: unknown[] = [];
      await c.subscribe("demo", (ev) => got.push(ev.data));

      h.sockets[0]!.serverClose(1006, "blip");
      await until(() => resub.length === 1, "resubscribed after the retries");

      expect(resub[0]).toEqual(["demo"]);
      expect(subscribesOn(h, 1)).toHaveLength(3);
      expect(errors.map((e) => (e as WirefanError).code)).toEqual([code, code]);
      h.sockets[1]!.serverSend({ type: "event", channel: "demo", data: 1, id: "e" });
      expect(got).toEqual([1]);
      c.close();
    },
  );

  it("fetches a fresh token to retry a private channel refused with SUBSCRIBE_FAILED", async () => {
    const h = new FakeWSHarness();
    let seen = 0;
    h.onDial = (ws, i) =>
      autoAccept(ws, `SID${i}`, {
        // The refused subscribe has already spent its token on the server.
        respond: (f) =>
          i === 1 && f.type === "subscribe" && ++seen === 1
            ? { type: "error", code: "SUBSCRIBE_FAILED", message: "channel deleted", op: "subscribe", channel: f.channel }
            : undefined,
      });
    let n = 0;
    const c = makeClient(h, { authorize: ({ socketId }) => `tok-${socketId}-${n++}` });
    const resub: string[][] = [];
    c.on("resubscribed", (r) => resub.push(r.channels));
    await c.connect();
    const sub = await c.subscribe("private-room", () => {});

    h.sockets[0]!.serverClose(1006, "blip");
    await until(() => resub.length === 1, "resubscribed after the retry");

    expect(resub[0]).toEqual(["private-room"]);
    expect(subscribesOn(h, 1).map((f) => f.token)).toEqual(["tok-SID1-1", "tok-SID1-2"]);
    expect(sub.active).toBe(true);
    c.close();
  });

  it.each([
    "AUTH_FAILED",
    "AUTH_REPLAYED",
    "RESERVED_CHANNEL",
    "FORBIDDEN_SCOPE",
    "BAD_CHANNEL",
    "LIMIT_CHANNELS",
    "LIMIT_SUBSCRIBERS",
  ])("drops a channel whose resubscribe is definitively refused with %s", async (code) => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) =>
      autoAccept(ws, `SID${i}`, {
        respond: (f) =>
          i === 1 && f.type === "subscribe"
            ? { type: "error", code, message: "no", op: "subscribe", channel: f.channel }
            : undefined,
      });
    const c = makeClient(h);
    const errors: Error[] = [];
    c.on("error", (e) => errors.push(e));
    await c.connect();
    const sub = await c.subscribe("demo", () => {});

    h.sockets[0]!.serverClose(1006, "blip");
    await until(() => errors.length === 1, "resubscribe error");
    expect(errors[0]).toBeInstanceOf(WirefanError);
    expect((errors[0] as WirefanError).code).toBe(code);

    await new Promise((r) => setTimeout(r, 40)); // well past any FAST backoff
    expect(subscribesOn(h, 1)).toHaveLength(1);
    expect(sub.active).toBe(false);
    c.close();
  });

  it("a handle whose channel was refused stays inactive and cannot tear down a later subscription", async () => {
    const h = new FakeWSHarness();
    let seen = 0;
    h.onDial = (ws, i) =>
      autoAccept(ws, `SID${i}`, {
        // Only the resubscribe on the second connection is refused.
        respond: (f) =>
          i === 1 && f.type === "subscribe" && ++seen === 1
            ? { type: "error", code: "LIMIT_CHANNELS", message: "no", op: "subscribe", channel: f.channel }
            : undefined,
      });
    const c = makeClient(h);
    const errors: Error[] = [];
    c.on("error", (e) => errors.push(e));
    await c.connect();
    const refused = await c.subscribe("demo", () => {});
    h.sockets[0]!.serverClose(1006, "blip");
    await until(() => errors.length === 1, "resubscribe refusal");
    expect(refused.active).toBe(false);

    // The channel is subscribed again by a later call without a handler.
    const later = await c.subscribe("demo");
    expect(later.active).toBe(true);
    expect(refused.active).toBe(false);

    await refused.unsubscribe();
    expect(later.active).toBe(true);
    expect(h.sockets[1]!.sentFrames().filter((f) => f.type === "unsubscribe")).toEqual([]);
    c.close();
  });

  it("neither re-sends an unsubscribe nor reports the channel restored when the caller unsubscribes mid-resubscribe", async () => {
    const h = new FakeWSHarness();
    // The second connection answers nothing on its own; the test does.
    h.onDial = (ws, i) => autoAccept(ws, `SID${i}`, { ackSubscribes: i !== 1 });
    const c = makeClient(h);
    const resub: string[][] = [];
    c.on("resubscribed", (r) => resub.push(r.channels));
    await c.connect();
    const sub = await c.subscribe("demo", () => {});

    h.sockets[0]!.serverClose(1006, "blip");
    await until(
      () => h.sockets.length === 2 && subscribesOn(h, 1).length === 1,
      "resubscribe frame on the second connection",
    );
    const unsub = sub.unsubscribe();
    // The server answers both frames in the order they were sent.
    h.sockets[1]!.serverSend({ type: "subscribed", channel: "demo" });
    h.sockets[1]!.serverSend({ type: "unsubscribed", channel: "demo" });
    await unsub;
    await new Promise((r) => setTimeout(r, 20));

    // The caller's unsubscribe already undoes the late ack on the server.
    expect(h.sockets[1]!.sentFrames()).toEqual([
      { type: "subscribe", channel: "demo" },
      { type: "unsubscribe", channel: "demo" },
    ]);
    expect(resub).toEqual([]);
    c.close();
  });

  /**
   * A client whose app let go of a channel and took it again before the
   * resubscribe was answered, as a UI does that rebuilds its subscriptions on a
   * reconnect. Three frames are on the wire, and the server answers them in
   * that order.
   */
  async function retakenChannel() {
    const h = new FakeWSHarness();
    // The second connection answers nothing on its own; the test does.
    h.onDial = (ws, i) => autoAccept(ws, `SID${i}`, { ackSubscribes: i !== 1 });
    const c = makeClient(h);
    await c.connect();
    const first = await c.subscribe("demo", () => {});
    h.sockets[0]!.serverClose(1006, "blip");
    await until(
      () => h.sockets.length === 2 && subscribesOn(h, 1).length === 1,
      "resubscribe frame on the second connection",
    );
    const got: unknown[] = [];
    const unsub = first.unsubscribe();
    const second = c.subscribe("demo", (ev) => got.push(ev.data)).then(
      (s) => s,
      (e: unknown) => e,
    );
    const ws = h.sockets[1]!;
    expect(ws.sentFrames().map((f) => f.type)).toEqual(["subscribe", "unsubscribe", "subscribe"]);
    return { h, c, ws, got, unsub, second };
  }

  it.each(["RATE_LIMITED", "RATE_LIMITED_CONN", "SUBSCRIBE_FAILED", "LIMIT_CHANNELS"])(
    "does not take the ack of a resubscribe for the answer to a later subscribe() that %s refuses",
    async (code) => {
      const { h, c, ws, got, unsub, second } = await retakenChannel();
      ws.serverSend({ type: "subscribed", channel: "demo" });
      ws.serverSend({ type: "unsubscribed", channel: "demo" });
      ws.serverSend({ type: "error", code, message: "no", op: "subscribe", channel: "demo" });
      await unsub;
      expect(await second).toMatchObject({ name: "WirefanError", code });

      // The server holds nothing now, so the next call has to ask it.
      const third = c.subscribe("demo", (ev) => got.push(ev.data));
      expect(subscribesOn(h, 1)).toHaveLength(3);
      ws.serverSend({ type: "subscribed", channel: "demo" });
      expect((await third).active).toBe(true);
      ws.serverSend({ type: "event", channel: "demo", data: "hi", id: "e" });
      expect(got).toEqual(["hi"]);
      c.close();
    },
  );

  it("lets a subscribe() made between the two answers wait for the second one", async () => {
    const { c, ws, unsub, second } = await retakenChannel();
    ws.serverSend({ type: "subscribed", channel: "demo" });
    // The server undoes that one next, so it does not hold the channel for
    // this call either.
    const third = c.subscribe("demo").catch((e: unknown) => e);
    ws.serverSend({ type: "unsubscribed", channel: "demo" });
    ws.serverSend({ type: "error", code: "RATE_LIMITED", message: "no", op: "subscribe", channel: "demo" });
    await unsub;
    expect(await second).toMatchObject({ name: "WirefanError", code: "RATE_LIMITED" });
    expect(await third).toMatchObject({ name: "WirefanError", code: "RATE_LIMITED" });
    c.close();
  });

  it("does not take the refusal of a resubscribe for the answer to a later subscribe() either", async () => {
    const { c, ws, got, unsub, second } = await retakenChannel();
    // The channel was full, and then somebody left it.
    ws.serverSend({ type: "error", code: "LIMIT_SUBSCRIBERS", message: "no", op: "subscribe", channel: "demo" });
    ws.serverSend({ type: "unsubscribed", channel: "demo" });
    ws.serverSend({ type: "subscribed", channel: "demo" });
    await unsub;
    expect(await second).toMatchObject({ active: true });
    ws.serverSend({ type: "event", channel: "demo", data: "hi", id: "e" });
    expect(got).toEqual(["hi"]);
    expect(ws.sentFrames()).toHaveLength(3); // the client undid nothing
    c.close();
  });

  /** Every authorize() call after the first `answered` ones waits for the test. */
  function heldAuthorize(answered: number) {
    const held: { resolve: (token: string) => void; reject: (err: Error) => void }[] = [];
    let calls = 0;
    const authorize = (): Promise<string> | string =>
      ++calls <= answered
        ? `tok-${calls}`
        : new Promise<string>((resolve, reject) => held.push({ resolve, reject }));
    return { authorize, held };
  }

  it.each(["AUTH_FAILED", "LIMIT_SUBSCRIBERS"])(
    "leaves a later subscribe() alone when %s answers a resubscribe that went out after the unsubscribe",
    async (code) => {
      const h = new FakeWSHarness();
      // The second connection answers nothing on its own; the test does.
      h.onDial = (ws, i) => autoAccept(ws, `SID${i}`, { ackSubscribes: i !== 1 });
      const { authorize, held } = heldAuthorize(1);
      const c = makeClient(h, { authorize });
      await c.connect();
      const first = await c.subscribe("private-room");
      h.sockets[0]!.serverClose(1006, "blip");
      await until(() => held.length === 1, "authorize for the resubscribe");

      // The app lets go of the channel and takes it again while that token is
      // on its way, so no unsubscribe is behind the resubscribe on the wire.
      const unsub = first.unsubscribe();
      const got: unknown[] = [];
      const second = c.subscribe("private-room", (ev) => got.push(ev.data));
      held[0]!.resolve("tok-old");
      await until(() => subscribesOn(h, 1).length === 1, "the resubscribe");
      held[1]!.resolve("tok-new");
      await until(() => subscribesOn(h, 1).length === 2, "the later subscribe");
      const ws = h.sockets[1]!;
      expect(ws.sentFrames()).toEqual([
        { type: "unsubscribe", channel: "private-room" },
        { type: "subscribe", channel: "private-room", token: "tok-old" },
        { type: "subscribe", channel: "private-room", token: "tok-new" },
      ]);

      ws.serverSend({ type: "unsubscribed", channel: "private-room" });
      ws.serverSend({ type: "error", code, message: "no", op: "subscribe", channel: "private-room" });
      ws.serverSend({ type: "subscribed", channel: "private-room" });
      await unsub;
      expect(await second).toMatchObject({ active: true });
      ws.serverSend({ type: "event", channel: "private-room", data: "hi", id: "e" });
      expect(got).toEqual(["hi"]);
      expect(ws.sentFrames()).toHaveLength(3); // the client undid nothing
      c.close();
    },
  );

  it("restores the other channels while one authorize() hangs, then times it out and retries it", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => autoAccept(ws, `SID${i}`);
    const calls: string[] = [];
    let answerLate!: (token: string) => void;
    const c = makeClient(h, {
      // Long enough that the checks made before the deadline cannot race it.
      authorizeTimeoutMs: 200,
      authorize: ({ socketId }) => {
        calls.push(socketId);
        // The token fetch for the first resubscribe never answers in time.
        if (calls.length === 2) {
          return new Promise<string>((resolve) => {
            answerLate = resolve;
          });
        }
        return `tok-${socketId}-${calls.length}`;
      },
    });
    const errors: Error[] = [];
    c.on("error", (e) => errors.push(e));
    const resub: string[][] = [];
    c.on("resubscribed", (r) => resub.push(r.channels));
    await c.connect();
    // The private channel is first in line, ahead of two public ones.
    const priv = await c.subscribe("private-a", () => {});
    const news: unknown[] = [];
    await c.subscribe("news", (ev) => news.push(ev.data));
    await c.subscribe("scores");

    h.sockets[0]!.serverClose(1006, "blip");
    await until(() => calls.length === 2, "authorize for the resubscribe");

    // The stalled token fetch holds up no channel but its own.
    await until(() => subscribesOn(h, 1).length === 2, "public resubscribe frames");
    expect(subscribesOn(h, 1).map((f) => f.channel)).toEqual(["news", "scores"]);
    expect(errors).toEqual([]);
    h.sockets[1]!.serverSend({ type: "event", channel: "news", data: "n", id: "e" });
    expect(news).toEqual(["n"]);

    // The deadline turns the hang into a failure that is reported, and the
    // retry behind it gets a fresh token.
    await until(() => errors.length === 1, "authorize timeout on the error event");
    expect(errors[0]).toBeInstanceOf(AuthorizeTimeoutError);
    expect((errors[0] as AuthorizeTimeoutError).channel).toBe("private-a");
    expect(errors[0]!.message).toContain("private-a");
    await until(() => resub.length === 2, "both resubscribed events");
    expect(resub).toEqual([["news", "scores"], ["private-a"]]);
    expect(subscribesOn(h, 1).at(-1)).toEqual({
      type: "subscribe",
      channel: "private-a",
      token: "tok-SID1-3",
    });
    expect(priv.active).toBe(true);

    // The abandoned call answering after its deadline changes nothing.
    answerLate("tok-late");
    await new Promise((r) => setTimeout(r, 20));
    expect(subscribesOn(h, 1)).toHaveLength(3);
    expect(errors).toHaveLength(1);
    c.close();
  });

  it("lets a subscribe() adopt the resubscribe when its authorize() deadline expires after a reconnect", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => autoAccept(ws, `SID${i}`);
    const calls: string[] = [];
    const c = makeClient(h, {
      // Long enough for the reconnect to finish before the deadline.
      authorizeTimeoutMs: 250,
      authorize: ({ socketId }) => {
        calls.push(socketId);
        // The first call never answers, and its connection drops under it.
        return calls.length === 1 ? new Promise<string>(() => {}) : `tok-for-${socketId}`;
      },
    });
    const errors: Error[] = [];
    c.on("error", (e) => errors.push(e));
    await c.connect();
    const got: unknown[] = [];
    const outcome = c.subscribe("private-room", (ev) => got.push(ev.data)).then(
      (s) => s,
      (e: unknown) => e,
    );
    await until(() => calls.length === 1, "first authorize");
    h.sockets[0]!.serverClose(1006, "blip");
    await until(() => calls.length === 2, "authorize re-invoked after reconnect");

    // By the time the stale deadline expires the channel is restored on the
    // new connection. The drop is what ended that attempt, not a timeout.
    const sub = await outcome;
    expect(sub).not.toBeInstanceOf(Error);
    expect((sub as Subscription).active).toBe(true);
    expect(errors).toEqual([]);
    h.sockets[1]!.serverSend({ type: "event", channel: "private-room", data: "hi", id: "e" });
    expect(got).toEqual(["hi"]);
    c.close();
  });

  it("lets a subscribe() adopt the resubscribe when its authorize() call fails after a reconnect", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => autoAccept(ws, `SID${i}`);
    const { authorize, held } = heldAuthorize(0);
    const c = makeClient(h, { authorize });
    const errors: Error[] = [];
    c.on("error", (e) => errors.push(e));
    const resub: string[][] = [];
    c.on("resubscribed", (r) => resub.push(r.channels));
    await c.connect();
    const got: unknown[] = [];
    const outcome = c.subscribe("private-room", (ev) => got.push(ev.data)).then(
      (s) => s,
      (e: unknown) => e,
    );
    h.sockets[0]!.serverClose(1006, "blip");
    await until(() => held.length === 2, "authorize re-invoked after reconnect");
    held[1]!.resolve("tok-for-SID1");
    await until(() => resub.length === 1, "resubscribed event");

    // Only now does the first call fail. That says nothing about the new
    // connection, on which the channel is already back.
    held[0]!.reject(new TypeError("Failed to fetch"));
    expect(await outcome).toMatchObject({ channel: "private-room", active: true });
    expect(errors).toEqual([]);
    h.sockets[1]!.serverSend({ type: "event", channel: "private-room", data: "hi", id: "e" });
    expect(got).toEqual(["hi"]);
    c.close();
  });

  it("rejects with ConnectionClosedError when authorize() fails before the client is back", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => (i === 0 ? autoAccept(ws, "SID0") : undefined);
    const { authorize, held } = heldAuthorize(0);
    const c = makeClient(h, { authorize });
    await c.connect();
    const outcome = c.subscribe("private-room").catch((e: unknown) => e);
    h.sockets[0]!.serverClose(1006, "blip");
    held[0]!.reject(new TypeError("Failed to fetch"));
    expect(await outcome).toBeInstanceOf(ConnectionClosedError);
    c.close();
  });

  it("reports no authorize() failure once it is closed", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => autoAccept(ws, `SID${i}`);
    const { authorize, held } = heldAuthorize(1);
    const c = makeClient(h, { authorize });
    await c.connect();
    await c.subscribe("private-room");
    const seen: string[] = [];
    for (const name of ["error", "closed"] as const) c.on(name, () => seen.push(name));
    h.sockets[0]!.serverClose(1006, "blip");
    await until(() => held.length === 1, "authorize for the resubscribe");

    c.close();
    held[0]!.reject(new TypeError("Failed to fetch"));
    await new Promise((r) => setTimeout(r, 20));
    expect(seen).toEqual(["closed"]);
  });

  it("gives back a channel that an older attempt got when the only subscribe() to it fails", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => autoAccept(ws, `SID${i}`);
    const { authorize, held } = heldAuthorize(1);
    const c = makeClient(h, { authorize });
    await c.connect();
    const first = await c.subscribe("private-room");
    h.sockets[0]!.serverClose(1006, "blip");
    await until(() => held.length === 1, "authorize for the resubscribe");

    // The app lets go of the channel and takes it again while the token for
    // the resubscribe is on its way. That one then gets the channel.
    await first.unsubscribe();
    const outcome = c.subscribe("private-room").catch((e: unknown) => e);
    held[0]!.resolve("tok-for-SID1");
    await until(() => subscribesOn(h, 1).length === 1, "the resubscribe");
    await new Promise((r) => setTimeout(r, 5)); // its ack
    const own = new Error("no session");
    held[1]!.reject(own);
    expect(await outcome).toBe(own);

    // Nobody holds the channel now, so neither may the server, and the next
    // connection must not bring it back.
    expect(h.sockets[1]!.lastFrame()).toEqual({ type: "unsubscribe", channel: "private-room" });
    h.sockets[1]!.serverClose(1006, "blip again");
    await until(() => h.sockets.length === 3 && c.state === "connected", "third connection");
    await new Promise((r) => setTimeout(r, 20));
    expect(held).toHaveLength(2);
    c.close();
  });

  it("reports no authorize() timeout for a resubscribe whose connection has already dropped", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) => autoAccept(ws, `SID${i}`);
    const calls: string[] = [];
    const c = makeClient(h, {
      // Long enough for the second drop to land before the deadline.
      authorizeTimeoutMs: 150,
      authorize: ({ socketId }) => {
        calls.push(socketId);
        // Only the resubscribe on the second connection hangs.
        return calls.length === 2 ? new Promise<string>(() => {}) : `tok-for-${socketId}`;
      },
    });
    const errors: Error[] = [];
    c.on("error", (e) => errors.push(e));
    const resub: string[][] = [];
    c.on("resubscribed", (r) => resub.push(r.channels));
    await c.connect();
    await c.subscribe("private-a", () => {});

    h.sockets[0]!.serverClose(1006, "blip");
    await until(() => calls.length === 2, "authorize on the second connection");
    h.sockets[1]!.serverClose(1006, "blip again");
    await until(() => resub.length === 1, "restored on the third connection");
    expect(resub[0]).toEqual(["private-a"]);

    await new Promise((r) => setTimeout(r, 300)); // well past the stale deadline
    expect(errors).toEqual([]);
    c.close();
  });

  it("keeps a channel and its resubscribe retry when a second subscribe() with the same handler is refused", async () => {
    const h = new FakeWSHarness();
    let limited = true;
    h.onDial = (ws, i) =>
      autoAccept(ws, `SID${i}`, {
        // A reconnect herd: the second connection is rate limited for a while.
        respond: (f) =>
          i === 1 && f.type === "subscribe" && limited
            ? { type: "error", code: "RATE_LIMITED", message: "slow down", op: "subscribe", channel: f.channel }
            : undefined,
      });
    const c = makeClient(h);
    const errors: Error[] = [];
    c.on("error", (e) => errors.push(e));
    const resub: string[][] = [];
    c.on("resubscribed", (r) => resub.push(r.channels));
    await c.connect();
    const got: unknown[] = [];
    const onEvent = (ev: ChannelEvent): void => {
      got.push(ev.data);
    };
    const first = await c.subscribe("room", onEvent);

    h.sockets[0]!.serverClose(1006, "blip");
    await until(() => errors.length >= 1, "a rate-limited resubscribe");

    // The app subscribes again with the same handler while the client is
    // still retrying, and is refused as well.
    const err = await c.subscribe("room", onEvent).then(
      () => null,
      (e: unknown) => e,
    );
    expect(err).toBeInstanceOf(WirefanError);
    expect((err as WirefanError).code).toBe("RATE_LIMITED");
    expect(first.active).toBe(true);

    limited = false;
    await until(() => resub.length === 1, "resubscribed once the limit lifts");
    expect(resub[0]).toEqual(["room"]);
    expect(first.active).toBe(true);
    h.sockets[1]!.serverSend({ type: "event", channel: "room", data: 1, id: "e" });
    expect(got).toEqual([1]);
    c.close();
  });

  it("stops retrying a rate-limited resubscribe once the caller unsubscribes", async () => {
    const h = new FakeWSHarness();
    h.onDial = (ws, i) =>
      autoAccept(ws, `SID${i}`, {
        respond: (f) =>
          i === 1 && f.type === "subscribe"
            ? { type: "error", code: "RATE_LIMITED", message: "slow down", op: "subscribe", channel: f.channel }
            : undefined,
      });
    const c = makeClient(h);
    await c.connect();
    const sub = await c.subscribe("demo", () => {});

    h.sockets[0]!.serverClose(1006, "blip");
    await until(() => h.sockets.length === 2 && subscribesOn(h, 1).length >= 2, "a retry");
    await sub.unsubscribe();
    const sent = subscribesOn(h, 1).length;
    await new Promise((r) => setTimeout(r, 40)); // several FAST backoff periods
    expect(subscribesOn(h, 1)).toHaveLength(sent);
    c.close();
  });
});
