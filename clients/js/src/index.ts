/**
 * @wirefan/client: JavaScript client for the wirefan WebSocket fan-out server.
 *
 * Wire protocol: docs/PROTOCOL.md (protocol id "v1").
 *
 * Single-file on purpose: the compiled output is one dependency-free ESM
 * module, which lets the repo's demo page vendor it without a bundler.
 */

// ---------------------------------------------------------------------------
// Wire protocol types (docs/PROTOCOL.md §5)
// ---------------------------------------------------------------------------

/** Server -> client: first frame after the upgrade (§5.2). */
export interface ConnectedFrame {
  type: "connected";
  socket_id: string;
  version: string;
}

/** Server -> client: subscribe acknowledged (§5.4). */
export interface SubscribedFrame {
  type: "subscribed";
  channel: string;
}

/** Server -> client: unsubscribe acknowledged (§5.6). */
export interface UnsubscribedFrame {
  type: "unsubscribed";
  channel: string;
}

/** Server -> client: a published message fanned out to this subscriber (§5.8). */
export interface EventFrame {
  type: "event";
  channel: string;
  data: unknown;
  id: string;
}

/** Server -> client: a publish that had a `ref` was accepted (§5.7). */
export interface PublishedFrame {
  type: "published";
  channel: string;
  /** The `ref` of that publish. */
  ref: string;
  /** The id of its event, the same one that every subscriber sees. */
  id: string;
}

/** Server -> client: a request was rejected; the connection stays open (§5.9). */
export interface ErrorFrame {
  type: "error";
  code: string;
  message: string;
  /**
   * The client frame type this error answers. Optional: older servers omit
   * it, and BAD_JSON / BAD_TYPE never carry it.
   */
  op?: "subscribe" | "unsubscribe" | "publish" | (string & {});
  /**
   * The channel exactly as the client sent it in that frame. Optional:
   * omitted by older servers, when the frame had none, and when the name was
   * longer than 128 bytes (which this client refuses before sending).
   */
  channel?: string;
  /** The `ref` of the publish this error answers, if it had one. */
  ref?: string;
}

export type ServerFrame =
  | ConnectedFrame
  | SubscribedFrame
  | UnsubscribedFrame
  | EventFrame
  | PublishedFrame
  | ErrorFrame;

/** Error codes the server emits (§7). Unknown codes must be tolerated. */
export type WirefanErrorCode =
  | "BAD_JSON"
  | "BAD_CHANNEL"
  | "BAD_TYPE"
  | "AUTH_FAILED"
  | "AUTH_REPLAYED"
  | "NOT_SUBSCRIBED"
  | "RATE_LIMITED"
  | "RATE_LIMITED_CONN"
  | "RESERVED_CHANNEL"
  | "FORBIDDEN_SCOPE"
  | "LIMIT_CHANNELS"
  | "LIMIT_SUBSCRIBERS"
  | "SUBSCRIBE_FAILED"
  | (string & {});

// ---------------------------------------------------------------------------
// Errors
// ---------------------------------------------------------------------------

/** A server `error` frame surfaced as a typed exception. */
export class WirefanError extends Error {
  readonly code: WirefanErrorCode;
  /** The frame type the error answers, when the server names it. */
  readonly op: string | undefined;
  /** The channel of the frame the error answers, when the server names it. */
  readonly channel: string | undefined;
  constructor(
    code: WirefanErrorCode,
    message: string,
    detail: { op?: string; channel?: string } = {},
  ) {
    super(`${code}: ${message}`);
    this.name = "WirefanError";
    this.code = code;
    this.op = detail.op;
    this.channel = detail.channel;
  }
}

/** The operation could not complete because the connection dropped or closed. */
export class ConnectionClosedError extends Error {
  readonly closeCode: number | undefined;
  readonly reason: string | undefined;
  constructor(message: string, closeCode?: number, reason?: string) {
    super(message);
    this.name = "ConnectionClosedError";
    this.closeCode = closeCode;
    this.reason = reason;
  }
}

/**
 * The server's answer to a subscribe, an unsubscribe or a publishWithAck() did
 * not arrive in time. The server may have done what was asked all the same.
 */
export class AckTimeoutError extends Error {
  constructor(op: string, channel: string, ms: number) {
    super(`${op} "${channel}" not acknowledged within ${ms}ms`);
    this.name = "AckTimeoutError";
  }
}

/** An `authorize()` call did not settle within `authorizeTimeoutMs`. */
export class AuthorizeTimeoutError extends Error {
  /** The channel the token was being fetched for. */
  readonly channel: string;
  constructor(channel: string, ms: number) {
    super(`authorize() for "${channel}" did not settle within ${ms}ms`);
    this.name = "AuthorizeTimeoutError";
    this.channel = channel;
  }
}

/** The client was used in a way its configuration cannot support. */
export class ConfigurationError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "ConfigurationError";
  }
}

// ---------------------------------------------------------------------------
// WebSocket abstraction (injectable so Node, browsers, and tests all work)
// ---------------------------------------------------------------------------

/**
 * The part of a WebSocket the client uses. The platform's own class fits, and
 * so does the one of the `ws` package. Their handlers take event types of
 * their own, which TypeScript accepts here only while these say `any`. The
 * client reads `data` from a message, and `code` and `reason` from a close.
 */
export interface WebSocketLike {
  readonly readyState: number;
  send(data: string): void;
  close(code?: number, reason?: string): void;
  onopen: ((ev?: any) => void) | null;
  onmessage: ((ev: any) => void) | null;
  onclose: ((ev: any) => void) | null;
  onerror: ((ev?: any) => void) | null;
}

export type WebSocketConstructor = new (url: string) => WebSocketLike;

/** The part of `fetch` the client uses. The platform's own one fits. */
export type FetchLike = (
  url: string,
  init: { signal: AbortSignal; cache: "no-store" },
) => Promise<{ readonly status: number; text(): Promise<string> }>;

/** The part of an event target the client uses. `window` fits. */
export interface EventTargetLike {
  addEventListener(type: string, listener: NetworkListener): void;
  removeEventListener(type: string, listener: NetworkListener): void;
}

type NetworkListener = (ev: { readonly type: string; readonly persisted?: boolean }) => void;

const WS_CONNECTING = 0;
const WS_OPEN = 1;

/**
 * Stop listening to a socket. An error handler that does nothing stays on it:
 * the `ws` package fires `error` when a socket is closed while it is still
 * connecting, and Node exits when nothing handles that.
 */
function detach(ws: WebSocketLike): void {
  ws.onopen = ws.onmessage = ws.onclose = null;
  ws.onerror = () => {};
}

// ---------------------------------------------------------------------------
// Options
// ---------------------------------------------------------------------------

export interface ReconnectOptions {
  /** Delay before the first retry. Default 300 ms. */
  initialDelayMs?: number;
  /** Upper bound on the delay between retries. Default 15 000 ms. */
  maxDelayMs?: number;
  /** Exponential growth factor. Default 2. */
  multiplier?: number;
  /**
   * Full-jitter fraction in [0, 1]; each delay is scaled by a random factor
   * in [1 - jitter, 1 + jitter]. Default 0.25.
   */
  jitter?: number;
  /**
   * Give up (and close the client) after this many consecutive failed attempts.
   * A network event starts the count over (see `eventTarget` in
   * WirefanClientOptions). Default Infinity.
   */
  maxAttempts?: number;
}

export interface AuthorizeContext {
  socketId: string;
  channel: string;
}

/**
 * Fetches a subscribe token for a `private-` or `presence-` channel.
 * Called once per subscribe attempt, including automatic resubscribes after a
 * reconnect: tokens are single-use and bound to the current socket_id, so a
 * cached token is never valid twice. Each call must settle within
 * `authorizeTimeoutMs`.
 */
export type AuthorizeFn = (ctx: AuthorizeContext) => Promise<string> | string;

export interface WirefanClientOptions {
  /**
   * Server URL. Accepts ws://, wss://, http://, or https:// (http(s) is
   * rewritten to ws(s)). The path defaults to /v1/connect when the URL has
   * no path.
   */
  url: string;
  /** API key id (the `id` from POST /v1/keys). Sent as the `key` query param. */
  key: string;
  /** Token fetcher for private-/presence- channels. */
  authorize?: AuthorizeFn;
  /** WebSocket implementation. Defaults to globalThis.WebSocket. */
  webSocket?: WebSocketConstructor;
  /**
   * How the client finds out why the server refuses its dials. A WebSocket
   * does not say, so from the second failed dial in a row on, the client also
   * sends a plain GET for the connect URL and reads the answer
   * (docs/PROTOCOL.md §3.2). Defaults to the global fetch, or to no request
   * when `webSocket` is injected; `false` sends none.
   */
  fetch?: FetchLike | false;
  /** Reconnect tuning, or `false` to disable automatic reconnection. */
  reconnect?: ReconnectOptions | false;
  /**
   * Where the client hears that the network may be back, so that it can dial
   * soon instead of waiting out a long retry delay: `online`,
   * `visibilitychange` and `pageshow`. Defaults to globalThis where that is an
   * event target, as it is in a browser and not in Node. `false` turns it off.
   */
  eventTarget?: EventTargetLike | false;
  /**
   * How long to wait for the server's answer to a subscribe, an unsubscribe or
   * a publishWithAck(). Default 10 000 ms.
   */
  ackTimeoutMs?: number;
  /**
   * How long one `authorize()` call may take. Past it the subscribe attempt
   * fails with AuthorizeTimeoutError (a resubscribe after a reconnect then
   * retries with backoff) and a token that arrives later is discarded.
   * Without a bound, a token fetch that never settles would leave its
   * channel waiting for as long as the connection lives. Defaults to
   * `ackTimeoutMs`.
   */
  authorizeTimeoutMs?: number;
  /**
   * How long a dial may take to produce the server's `connected` frame before
   * the attempt is abandoned and fed to the normal reconnect path. Bounds the
   * whole handshake (TCP + upgrade + first frame), so a load balancer that
   * completes the 101 upgrade but never reaches a backend cannot wedge the
   * client in "connecting" forever. The request described at `fetch` gets the
   * same limit. Default 10 000 ms.
   */
  handshakeTimeoutMs?: number;
  /** Random source for backoff jitter; injectable for deterministic tests. */
  random?: () => number;
}

// ---------------------------------------------------------------------------
// Public event model
// ---------------------------------------------------------------------------

export type WirefanState =
  | "idle"
  | "connecting"
  | "connected"
  | "reconnecting"
  | "closed";

/** A message delivered to a channel handler. */
export interface ChannelEvent {
  channel: string;
  data: unknown;
  /** Server-assigned ULID for this event. */
  id: string;
}

export interface ClientEvents {
  /** Any state transition. */
  state: { state: WirefanState; previous: WirefanState };
  /**
   * Connection is ready (fired on first connect and on every reconnect).
   * `reconnected` is false for the client's first successful connection,
   * however many dials that took, and true for every one after it.
   */
  connected: { socketId: string; reconnected: boolean };
  /** The transport dropped. `willReconnect` says whether a retry is scheduled. */
  disconnected: { code?: number; reason?: string; willReconnect: boolean };
  /**
   * A reconnect attempt is scheduled. It fires again when a network event
   * moves that attempt up (see `eventTarget` in WirefanClientOptions), with
   * `attempt` back at 1. `hint` is why the server refused the last dials, when
   * it said so (see `fetch` there): "ip-cap" for too many connections from this
   * address, "draining" for a server that is shutting down.
   */
  reconnecting: { attempt: number; delayMs: number; hint?: "ip-cap" | "draining" };
  /**
   * Channels restored after a reconnect: one event for the first pass over
   * every channel, then one per channel whose resubscribe needed a retry.
   */
  resubscribed: { channels: string[] };
  /**
   * A server error frame that does not belong to an in-flight operation,
   * or a resubscribe failure after reconnect (each transient failure that
   * will be retried, and the definitive refusal that drops a channel).
   */
  error: Error;
  /**
   * The client is permanently closed: by close() ("explicit"), with its
   * reconnect attempts used up ("exhausted"), because the server closed the
   * connection over a revoked key ("key-revoked"), or because the server
   * refuses its key ("auth-failed").
   */
  closed: { reason: "explicit" | "exhausted" | "key-revoked" | "auth-failed" };
}

type Handler<T> = (payload: T) => void;

/** A live channel subscription handle returned by `subscribe()`. */
export interface Subscription {
  readonly channel: string;
  /**
   * True until `unsubscribe()` is called, the client closes (for any of the
   * reasons on the `closed` event), or a resubscribe after a reconnect is
   * definitively refused and the channel dropped. Once false it stays false,
   * even if the channel is subscribed again later.
   */
  readonly active: boolean;
  /**
   * Remove this handle's handler and, when it is the channel's last handle,
   * forget the channel locally (its events stop at once), then send an
   * `unsubscribe` frame and await the ack. Rejects with the server's
   * WirefanError when the server refuses it (e.g. RATE_LIMITED): the server
   * then keeps the subscription until the connection ends, and this handle
   * cannot retry, since it is already inactive and a second call does
   * nothing. It can also reject with AckTimeoutError or ConnectionClosedError.
   */
  unsubscribe(): Promise<void>;
}

// ---------------------------------------------------------------------------
// Internals
// ---------------------------------------------------------------------------

interface PendingOp {
  kind: "subscribe" | "unsubscribe";
  channel: string;
  /** The record that a subscribe was sent for. Null for an unsubscribe. */
  rec: ChannelRecord | null;
  resolve: () => void;
  reject: (err: Error) => void;
  timer: ReturnType<typeof setTimeout>;
}

/** A publishWithAck() call that waits for its answer. */
interface PendingPublish {
  resolve: (id: string) => void;
  reject: (err: Error) => void;
  timer: ReturnType<typeof setTimeout>;
}

interface ChannelRecord {
  /**
   * One entry per live handle (subscribe() call), keyed by a token of its
   * own; the value is the handler it passed, or null. The size is the
   * channel's reference count. Handlers alone cannot count holders: a handle
   * with no handler would count for nothing, and two handles given the same
   * function would count once.
   */
  holders: Map<symbol, Handler<ChannelEvent> | null>;
  /** Confirmed by a `subscribed` ack on the current connection. */
  confirmed: boolean;
  /** Shared by concurrent subscribe() calls so only one frame is sent. */
  inflight: Promise<void> | null;
  /** Pending backoff retry of a transiently failed resubscribe. */
  retryTimer: ReturnType<typeof setTimeout> | null;
  /**
   * The definitive refusal that dropped this record, kept for a subscribe()
   * whose own attempt a drop cut short: the refusal, not the drop, is what
   * that call must report.
   */
  refusal: WirefanError | null;
}

/**
 * Error codes that answer a `subscribe` request on servers that predate the
 * error frame's `op` / `channel` fields. Those frames name no operation, so
 * attribution falls back to code class + FIFO order: the server processes
 * one inbound frame at a time, so replies to control ops arrive in the order
 * the ops were sent. The heuristic can still blame a subscribe for a publish
 * or unsubscribe rejection that shares a code; servers that send `op` and
 * `channel` are routed exactly and never reach this set.
 */
const SUBSCRIBE_ERROR_CODES = new Set<string>([
  "AUTH_FAILED",
  "AUTH_REPLAYED",
  "BAD_CHANNEL",
  "RESERVED_CHANNEL",
  "LIMIT_CHANNELS",
  "LIMIT_SUBSCRIBERS",
  "SUBSCRIBE_FAILED",
  "RATE_LIMITED",
]);

/**
 * Refusals that retrying cannot fix (plus every LIMIT_* code): a resubscribe
 * that ends in one of these drops the channel. Every other failure (ack
 * timeout, RATE_LIMITED, RATE_LIMITED_CONN, an authorize() callback that
 * throws or times out, a code this client does not know) is treated as
 * transient and retried with backoff, so a reconnect herd cannot silently
 * strip channels.
 * SUBSCRIBE_FAILED is transient too: the server sends it only when a
 * subscribe lost a race with its registry sweeper, and the protocol defines
 * it as safe to retry (docs/PROTOCOL.md section 7).
 */
const DEFINITIVE_SUBSCRIBE_CODES = new Set<string>([
  "AUTH_FAILED",
  "AUTH_REPLAYED",
  "RESERVED_CHANNEL",
  "FORBIDDEN_SCOPE",
  "BAD_CHANNEL",
]);

function isDefinitiveRefusal(err: Error): boolean {
  if (!(err instanceof WirefanError)) return false;
  return DEFINITIVE_SUBSCRIBE_CODES.has(err.code) || err.code.startsWith("LIMIT_");
}

const DEFAULT_RECONNECT: Required<ReconnectOptions> = {
  initialDelayMs: 300,
  maxDelayMs: 15_000,
  multiplier: 2,
  jitter: 0.25,
  maxAttempts: Number.POSITIVE_INFINITY,
};

/**
 * The reasons the server gives with close code 1008 that no retry can fix, and
 * what `closed` reports for each (docs/PROTOCOL.md section 8). The code alone
 * does not decide it: a slow consumer is closed with 1008 too and has to come
 * back.
 */
const FINAL_CLOSE_REASONS = new Map<string, ClientEvents["closed"]["reason"]>([
  ["key revoked", "key-revoked"],
]);

/** What a browser fires when the network may be back. All three reach `window`. */
const NETWORK_EVENTS = ["online", "visibilitychange", "pageshow"];

/** A network event never moves a dial to within this long of the last one. */
const MIN_REDIAL_MS = 1_000;

function globalEventTarget(): EventTargetLike | false {
  const g = globalThis as Partial<EventTargetLike>;
  return g.addEventListener && g.removeEventListener ? (g as EventTargetLike) : false;
}

function needsToken(channel: string): boolean {
  return channel.startsWith("private-") || channel.startsWith("presence-");
}

/**
 * Longest channel name the server accepts, in UTF-8 bytes. The server leaves
 * "channel" out of errors about longer names (they cannot be real channels),
 * so a refusal could not be matched to its request; the client refuses them
 * before sending instead.
 */
const MAX_CHANNEL_BYTES = 128;
const utf8Encoder = new TextEncoder();

function checkChannelLength(op: "subscribe" | "publish", channel: string): void {
  if (utf8Encoder.encode(channel).length > MAX_CHANNEL_BYTES) {
    throw new WirefanError(
      "BAD_CHANNEL",
      `channel name exceeds ${MAX_CHANNEL_BYTES} bytes`,
      { op, channel },
    );
  }
}

function buildUrl(raw: string, key: string): string {
  let url = raw;
  if (url.startsWith("https://")) url = "wss://" + url.slice(8);
  else if (url.startsWith("http://")) url = "ws://" + url.slice(7);
  const u = new URL(url);
  if (u.pathname === "/" || u.pathname === "") u.pathname = "/v1/connect";
  u.searchParams.set("key", key);
  return u.toString();
}

// ---------------------------------------------------------------------------
// Client
// ---------------------------------------------------------------------------

export class WirefanClient {
  readonly #url: string;
  readonly #authorize: AuthorizeFn | undefined;
  readonly #WS: WebSocketConstructor;
  readonly #fetch: FetchLike | false;
  readonly #reconnect: Required<ReconnectOptions> | false;
  readonly #eventTarget: EventTargetLike | false;
  readonly #ackTimeoutMs: number;
  readonly #authorizeTimeoutMs: number;
  readonly #handshakeTimeoutMs: number;
  readonly #random: () => number;

  #ws: WebSocketLike | null = null;
  #state: WirefanState = "idle";
  #socketId: string | null = null;
  #closed = false;
  /**
   * Set by the first `connected` frame. The retry counter cannot answer
   * "is this a reconnect?": it is also non-zero when the very first dial
   * failed and a later attempt is the first to succeed.
   */
  #everConnected = false;
  #attempt = 0;
  /** Dials in a row that ended before their `connected` frame. */
  #failedDials = 0;
  /** The request asking the server why dials fail, while one is out. */
  #question: { abort: AbortController; timer: ReturnType<typeof setTimeout> } | null = null;
  /** What the last answer said, until a dial gets through. */
  #hint: ClientEvents["reconnecting"]["hint"];
  #reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  /**
   * When that timer is due, and when the last dial started. Both are read
   * from performance.now(), the clock timers run on: Date.now() moves on while
   * a laptop sleeps, and would call a retry overdue that is still seconds away.
   * The one exception is the back/forward cache. Firefox and Safari stop the
   * timers of a page there, but not this clock, so a page that comes back
   * cannot go by #retryAt.
   */
  #retryAt = 0;
  #dialedAt = 0;
  #handshakeTimer: ReturnType<typeof setTimeout> | null = null;
  /**
   * Bumped on every `connected` frame. Async work that spans an await (the
   * `authorize()` round trip) captures the epoch first and re-checks it after,
   * so a token minted against one connection can never be sent on a later one.
   */
  #epoch = 0;

  #channels = new Map<string, ChannelRecord>();
  #pending: PendingOp[] = [];
  /** One function per authorize() call that is out. It ends the wait for it. */
  #authorizing = new Set<(err: Error) => void>();
  #listeners = new Map<keyof ClientEvents, Set<Handler<never>>>();

  #connectWaiters: { resolve: () => void; reject: (e: Error) => void }[] = [];

  /**
   * The publishWithAck() calls that wait for an answer, by the `ref` of their
   * frame. They are not in #pending, because that goes by kind and channel,
   * which do not tell apart several publishes to one channel.
   */
  #publishes = new Map<string, PendingPublish>();
  #lastRef = 0;

  constructor(options: WirefanClientOptions) {
    if (!options.url) throw new ConfigurationError("url is required");
    if (!options.key) throw new ConfigurationError("key is required");
    this.#url = buildUrl(options.url, options.key);
    this.#authorize = options.authorize;
    const WS =
      options.webSocket ??
      (globalThis as { WebSocket?: WebSocketConstructor }).WebSocket;
    if (!WS) {
      throw new ConfigurationError(
        "no WebSocket implementation: pass options.webSocket (e.g. from the 'ws' package) on platforms without a global WebSocket",
      );
    }
    this.#WS = WS;
    // Browsers refuse to run the global one as a method of anything else.
    this.#fetch =
      options.fetch ??
      (options.webSocket ? false : (url, init) => globalThis.fetch(url, init));
    // One by one, because with a spread a value that is there but undefined
    // would replace the default.
    const r = options.reconnect ?? {};
    this.#reconnect =
      r === false
        ? false
        : {
            initialDelayMs: r.initialDelayMs ?? DEFAULT_RECONNECT.initialDelayMs,
            maxDelayMs: r.maxDelayMs ?? DEFAULT_RECONNECT.maxDelayMs,
            multiplier: r.multiplier ?? DEFAULT_RECONNECT.multiplier,
            jitter: r.jitter ?? DEFAULT_RECONNECT.jitter,
            maxAttempts: r.maxAttempts ?? DEFAULT_RECONNECT.maxAttempts,
          };
    this.#eventTarget = options.eventTarget ?? globalEventTarget();
    this.#ackTimeoutMs = options.ackTimeoutMs ?? 10_000;
    this.#authorizeTimeoutMs = options.authorizeTimeoutMs ?? this.#ackTimeoutMs;
    this.#handshakeTimeoutMs = options.handshakeTimeoutMs ?? 10_000;
    this.#random = options.random ?? Math.random;
  }

  /** Current lifecycle state. */
  get state(): WirefanState {
    return this.#state;
  }

  /** The server-issued socket id, or null while not connected. */
  get socketId(): string | null {
    return this.#socketId;
  }

  // ----- events ------------------------------------------------------------

  /** Register a listener. Returns a function that removes it. */
  on<K extends keyof ClientEvents>(
    event: K,
    handler: Handler<ClientEvents[K]>,
  ): () => void {
    let set = this.#listeners.get(event);
    if (!set) {
      set = new Set();
      this.#listeners.set(event, set);
    }
    set.add(handler as Handler<never>);
    return () => this.off(event, handler);
  }

  off<K extends keyof ClientEvents>(
    event: K,
    handler: Handler<ClientEvents[K]>,
  ): void {
    this.#listeners.get(event)?.delete(handler as Handler<never>);
  }

  #emit<K extends keyof ClientEvents>(event: K, payload: ClientEvents[K]): void {
    const set = this.#listeners.get(event);
    if (!set) return;
    for (const h of [...set]) {
      try {
        (h as Handler<ClientEvents[K]>)(payload);
      } catch {
        // A throwing listener must not break dispatch to the others.
      }
    }
  }

  #setState(next: WirefanState): void {
    if (next === this.#state) return;
    const previous = this.#state;
    this.#state = next;
    this.#emit("state", { state: next, previous });
  }

  // ----- lifecycle ---------------------------------------------------------

  /**
   * Open the connection. Resolves once the server's `connected` frame arrives.
   * With reconnect enabled the promise stays pending across failed attempts
   * and rejects only when retries are exhausted, the server refuses or revokes
   * the key, or the client is closed.
   */
  connect(): Promise<void> {
    if (this.#closed) {
      return Promise.reject(
        new ConnectionClosedError("client is closed; create a new WirefanClient"),
      );
    }
    // Not #state, which is still "connected" while `disconnected` listeners run.
    if (this.#socketId !== null) return Promise.resolve();
    const p = new Promise<void>((resolve, reject) => {
      this.#connectWaiters.push({ resolve, reject });
    });
    if (this.#state === "idle") {
      if (this.#eventTarget) {
        for (const type of NETWORK_EVENTS) {
          this.#eventTarget.addEventListener(type, this.#onNetworkEvent);
        }
      }
      this.#setState("connecting");
      this.#dial();
    }
    return p;
  }

  /**
   * Permanently close the client. No reconnect will ever follow. In-flight
   * operations reject with ConnectionClosedError. The instance cannot be
   * reused; construct a new client to connect again.
   */
  close(): void {
    if (this.#closed) return;
    this.#end("explicit", new ConnectionClosedError("client closed"));
  }

  /**
   * The one way a client ends for good, whatever the reason. Nothing that
   * could dial or call the app again may outlive it.
   */
  #end(reason: ClientEvents["closed"]["reason"], err: ConnectionClosedError): void {
    this.#closed = true;
    if (this.#reconnectTimer !== null) {
      clearTimeout(this.#reconnectTimer);
      this.#reconnectTimer = null;
    }
    this.#clearHandshakeTimer();
    this.#dropQuestion();
    if (this.#eventTarget) {
      for (const type of NETWORK_EVENTS) {
        this.#eventTarget.removeEventListener(type, this.#onNetworkEvent);
      }
    }
    const ws = this.#ws;
    this.#ws = null;
    if (ws) {
      detach(ws);
      try {
        ws.close(1000, "client-close");
      } catch {
        // Closing an already-failed socket may throw; the socket is gone either way.
      }
    }
    this.#failPending(err);
    for (const stop of this.#authorizing) stop(err);
    this.#rejectConnectWaiters(err);
    this.#socketId = null;
    for (const rec of this.#channels.values()) {
      this.#cancelRetry(rec);
      rec.holders.clear();
    }
    this.#channels.clear();
    this.#setState("closed");
    this.#emit("closed", { reason });
  }

  #dial(): void {
    if (this.#closed) return; // by a listener for the "connecting" state
    this.#dialedAt = performance.now();
    let ws: WebSocketLike;
    try {
      ws = new this.#WS(this.#url);
    } catch (e) {
      this.#onDrop(undefined, e instanceof Error ? e.message : String(e));
      return;
    }
    this.#ws = ws;
    ws.onmessage = (ev: { data: unknown }) => this.#onMessage(ev.data);
    ws.onclose = (ev: { code?: number; reason?: string }) => {
      if (this.#ws !== ws) return;
      this.#onDrop(ev.code, ev.reason);
    };
    ws.onerror = () => {
      // In a browser the socket is closed by now and `close` comes next.
      // Node 22 reports a failed dial with this event alone: the socket stays
      // in CONNECTING, and calling close() on it only fires this again.
      if (this.#ws === ws && ws.readyState === WS_CONNECTING) this.#onDrop(1006);
    };
    // The connection is not usable until the `connected` frame (§3.3);
    // onopen is intentionally not treated as "ready".
    ws.onopen = null;
    // Bound the whole handshake. Without this, an upgrade that succeeds and
    // then goes silent (no `connected` frame, no close) would strand the
    // client in "connecting" with no event ever firing.
    this.#handshakeTimer = setTimeout(() => {
      this.#handshakeTimer = null;
      if (this.#ws !== ws || this.#state === "connected") return;
      // Detach handlers first so ws.close() cannot re-enter #onDrop; then
      // route through #onDrop once so backoff/maxAttempts work unchanged.
      detach(ws);
      try {
        ws.close(4000, "handshake-timeout");
      } catch {
        // Closing a not-yet-open socket may throw; it is abandoned either way.
      }
      this.#onDrop(undefined, "handshake timeout");
    }, this.#handshakeTimeoutMs);
  }

  #clearHandshakeTimer(): void {
    if (this.#handshakeTimer !== null) {
      clearTimeout(this.#handshakeTimer);
      this.#handshakeTimer = null;
    }
  }

  #onMessage(raw: unknown): void {
    if (typeof raw !== "string") return; // protocol is text frames only (§2)
    let frame: ServerFrame;
    try {
      frame = JSON.parse(raw) as ServerFrame;
    } catch {
      return; // unparseable server frame; ignore
    }
    switch (frame.type) {
      case "connected":
        this.#onConnected(frame);
        return;
      case "subscribed":
        this.#settleOp("subscribe", frame.channel);
        return;
      case "unsubscribed":
        this.#settleOp("unsubscribe", frame.channel);
        return;
      case "event":
        this.#onEvent(frame);
        return;
      case "published":
        this.#takePublish(frame.ref)?.resolve(frame.id);
        return;
      case "error":
        this.#onErrorFrame(frame);
        return;
      default:
        // Unknown frame types must be ignored (§14 forward-compatibility).
        return;
    }
  }

  #onConnected(frame: ConnectedFrame): void {
    this.#clearHandshakeTimer();
    this.#epoch += 1;
    this.#socketId = frame.socket_id;
    const reconnected = this.#everConnected;
    this.#everConnected = true;
    this.#attempt = 0;
    this.#failedDials = 0;
    this.#dropQuestion();
    this.#hint = undefined;
    this.#setState("connected");
    if (frame.version !== "v1") {
      this.#emit(
        "error",
        new Error(`server speaks protocol "${frame.version}", client expects "v1"`),
      );
    }
    const waiters = this.#connectWaiters;
    this.#connectWaiters = [];
    for (const w of waiters) w.resolve();
    this.#emit("connected", { socketId: frame.socket_id, reconnected });
    if (reconnected) void this.#resubscribeAll();
  }

  #onEvent(frame: EventFrame): void {
    const rec = this.#channels.get(frame.channel);
    if (!rec) return;
    const ev: ChannelEvent = {
      channel: frame.channel,
      data: frame.data,
      id: frame.id,
    };
    // A snapshot, and a Set so that a function several handles passed is
    // still called once per event.
    for (const h of new Set(rec.holders.values())) {
      if (!h) continue;
      try {
        h(ev);
      } catch {
        // A throwing handler must not break dispatch to the others.
      }
    }
  }

  #onErrorFrame(frame: ErrorFrame): void {
    const detail: { op?: string; channel?: string } = {};
    if (typeof frame.op === "string") detail.op = frame.op;
    if (typeof frame.channel === "string") detail.channel = frame.channel;
    const err = new WirefanError(frame.code, frame.message, detail);
    const publish = this.#takePublish(frame.ref);
    if (publish) {
      publish.reject(err);
      return;
    }
    const idx = this.#pendingIndexFor(frame);
    if (idx === -1) {
      this.#emit("error", err);
      return;
    }
    const op = this.#pending.splice(idx, 1)[0]!;
    clearTimeout(op.timer);
    if (op.kind === "subscribe" && isDefinitiveRefusal(err)) {
      // Drop a refused channel before anyone awaiting it resumes. Otherwise
      // an interrupted subscribe() could see the record between this attempt
      // settling and its owner reacting, and adopt it with a fresh attempt.
      // Transient refusals leave the record to the awaiting caller:
      // subscribe() forgets a channel nobody else holds, while a resubscribe
      // keeps it and retries (#resubscribe).
      // Drop only the record this subscribe was sent for. If the app has since
      // let go of the channel and taken it again, the record there now has a
      // subscribe of its own, and the answer to that one decides.
      const rec = this.#channels.get(op.channel);
      if (rec && rec === op.rec && !rec.confirmed) {
        this.#cancelRetry(rec);
        this.#channels.delete(op.channel);
        rec.refusal = err;
      }
    }
    op.reject(err);
  }

  /** The index in #pending of the operation an error frame answers, or -1. */
  #pendingIndexFor(frame: ErrorFrame): number {
    if (frame.op !== undefined || frame.channel !== undefined) {
      // The server named the frame it answers: route exactly, never guess.
      // publish() has no pending op, so its errors go to the error event.
      if (frame.op !== "subscribe" && frame.op !== "unsubscribe") return -1;
      // A missing channel means the client sent none (only "" can do that).
      const channel = frame.channel ?? "";
      return this.#pending.findIndex(
        (op) => op.kind === frame.op && op.channel === channel,
      );
    }
    // Older server: the frame names no operation. It handles inbound frames
    // sequentially, so an error answering a control op arrives before any
    // later op's ack: attribute by code class to the oldest pending subscribe.
    if (!SUBSCRIBE_ERROR_CODES.has(frame.code)) return -1;
    return this.#pending.findIndex((op) => op.kind === "subscribe");
  }

  #settleOp(kind: PendingOp["kind"], channel: string): void {
    const idx = this.#pending.findIndex(
      (op) => op.kind === kind && op.channel === channel,
    );
    let undoneLater = false;
    if (idx !== -1) {
      const op = this.#pending.splice(idx, 1)[0]!;
      // #pending is in send order and the server answers frames in that
      // order, so an unsubscribe for this channel still pending behind this
      // subscribe has not reached the server yet and will undo it there.
      undoneLater =
        kind === "subscribe" &&
        this.#pending
          .slice(idx)
          .some((p) => p.kind === "unsubscribe" && p.channel === channel);
      clearTimeout(op.timer);
      op.resolve();
    }
    if (kind === "subscribe") {
      const rec = this.#channels.get(channel);
      if (rec) {
        // With an unsubscribe on its way, this record belongs to a later
        // subscribe(), and the answer to that one is still to come.
        if (!undoneLater) rec.confirmed = true;
      } else if (!undoneLater) {
        // Nobody wants this channel any more (the subscribe timed out or was
        // abandoned before its ack landed), but the server now holds it and
        // would keep fanning events to a record that no longer exists. Undo
        // it. Fire-and-forget: the unsubscribed ack matches no pending op.
        this.#sendRaw({ type: "unsubscribe", channel });
      }
    }
  }

  /** Best-effort send with no ack tracking. */
  #sendRaw(frame: object): void {
    const ws = this.#ws;
    if (!ws || ws.readyState !== WS_OPEN) return;
    try {
      ws.send(JSON.stringify(frame));
    } catch {
      // The socket is failing; its close event drives the drop path.
    }
  }

  #failPending(err: Error): void {
    const pending = [...this.#pending, ...this.#publishes.values()];
    this.#pending = [];
    this.#publishes.clear();
    for (const op of pending) {
      clearTimeout(op.timer);
      op.reject(err);
    }
  }

  #rejectConnectWaiters(err: Error): void {
    const waiters = this.#connectWaiters;
    this.#connectWaiters = [];
    for (const w of waiters) w.reject(err);
  }

  // ----- reconnect ---------------------------------------------------------

  #onDrop(code?: number, reason?: string): void {
    if (this.#closed) return;
    this.#clearHandshakeTimer();
    const ws = this.#ws;
    this.#ws = null;
    if (ws) detach(ws);
    this.#socketId = null;
    this.#failPending(
      new ConnectionClosedError("connection dropped", code, reason),
    );
    // Reset per-connection subscription state. Clearing `inflight` matters:
    // a subscribe attempt stuck awaiting authorize() when the drop hit is now
    // stale (its token targets the dead socket), and the post-reconnect
    // resubscribe must start a fresh attempt, not adopt the old one. A
    // pending resubscribe retry is moot too: the next #onConnected restores
    // every record from scratch.
    for (const rec of this.#channels.values()) {
      rec.confirmed = false;
      rec.inflight = null;
      this.#cancelRetry(rec);
    }

    // A dial that failed, not a live connection that dropped.
    if (this.#state !== "connected") this.#failedDials += 1;

    const final = code === 1008 ? FINAL_CLOSE_REASONS.get(reason ?? "") : undefined;
    const canRetry =
      final === undefined &&
      this.#reconnect !== false &&
      this.#attempt + 1 <= this.#reconnect.maxAttempts;
    this.#emit("disconnected", { willReconnect: canRetry, ...(code !== undefined ? { code } : {}), ...(reason ? { reason } : {}) });

    if (this.#closed) return; // a listener called close(), here and below

    if (!canRetry) {
      const why = final
        ? `the server no longer accepts the API key: ${reason}`
        : "reconnect attempts exhausted";
      this.#end(final ?? "exhausted", new ConnectionClosedError(why, code, reason));
      return;
    }

    this.#attempt += 1;
    this.#setState("reconnecting");
    if (this.#closed) return;
    this.#retryIn(this.#backoffDelay(this.#attempt));
    if (this.#closed) return;
    if (this.#failedDials >= 2) void this.#askWhy();
  }

  /** Dial after delayMs, in place of any retry already scheduled. */
  #retryIn(delayMs: number): void {
    if (this.#reconnectTimer !== null) clearTimeout(this.#reconnectTimer);
    this.#retryAt = performance.now() + delayMs;
    this.#reconnectTimer = setTimeout(() => {
      this.#reconnectTimer = null;
      this.#dial();
    }, delayMs);
    // Last, because a listener may call close(), which clears the timer.
    this.#emit("reconnecting", {
      attempt: this.#attempt,
      delayMs,
      ...(this.#hint ? { hint: this.#hint } : {}),
    });
  }

  /**
   * The network may be back, or somebody looks at the page again. Move a retry
   * that is still far off up to the first backoff step. The backoff starts
   * over either way, because a network that is not quite up yet fails the next
   * dial too, and the one after it should not wait for the cap. The count
   * toward maxAttempts starts over with it: the attempts that were left would
   * otherwise go by within seconds, and the client would give up just as the
   * network returns.
   */
  readonly #onNetworkEvent: NetworkListener = (ev) => {
    if (ev.type === "pageshow" && !ev.persisted) return;
    // Without a document, as in a worker, there is nothing to hide.
    if (ev.type === "visibilitychange" && globalThis.document?.visibilityState === "hidden") return;
    if (this.#reconnectTimer === null) {
      // Connected, or dialing already. If that dial fails, the backoff and the
      // count start from the beginning.
      this.#attempt = 0;
      return;
    }
    this.#attempt = 1;
    const now = performance.now();
    const delayMs = Math.max(
      this.#backoffDelay(this.#attempt),
      Math.ceil(this.#dialedAt + MIN_REDIAL_MS - now),
    );
    // A page that was cached does not know how much of its wait is left.
    if (ev.type === "pageshow" || now + delayMs < this.#retryAt) this.#retryIn(delayMs);
  };

  /**
   * Ask the server why dials keep failing. It gives a plain GET for the
   * connect URL the answer it gave the upgrade (docs/PROTOCOL.md §3.2), and a
   * GET's answer can be read. There is one request at a time, and the retries
   * go on without waiting for it.
   */
  async #askWhy(): Promise<void> {
    const fetch = this.#fetch; // called on its own, see the constructor
    if (!fetch || this.#question) return;
    const abort = new AbortController();
    const question = {
      abort,
      timer: setTimeout(() => this.#dropQuestion(), this.#handshakeTimeoutMs),
    };
    this.#question = question;
    let status = 0;
    let body = "";
    try {
      const res = await fetch(this.#url.replace(/^ws/, "http"), {
        signal: abort.signal,
        cache: "no-store",
      });
      body = (await res.text()).trim();
      status = res.status;
    } catch {
      // No answer. That says nothing about the key.
    }
    // Dropped: the client connected or closed meanwhile, or time ran out.
    if (this.#question !== question) return;
    this.#dropQuestion();
    if (status === 0) return; // and the last hint still stands
    // The body has to match, because a login proxy in front of the server
    // answers 401 as well, and that one can pass.
    if (status === 401 && body === "invalid key") {
      this.#end(
        "auth-failed",
        new ConnectionClosedError("the server refused the API key: it is unknown or revoked"),
      );
      return;
    }
    if (status === 429) this.#hint = "ip-cap";
    else if (status === 503 && body === "draining") this.#hint = "draining";
    else this.#hint = undefined;
  }

  #dropQuestion(): void {
    const question = this.#question;
    if (!question) return;
    this.#question = null;
    clearTimeout(question.timer);
    question.abort.abort();
  }

  /** Exponential backoff with jitter for the given 1-based attempt. */
  #backoffDelay(attempt: number): number {
    const r = this.#reconnect === false ? DEFAULT_RECONNECT : this.#reconnect;
    const base = Math.min(
      r.maxDelayMs,
      r.initialDelayMs * Math.pow(r.multiplier, attempt - 1),
    );
    const jittered = Math.round(base * (1 + r.jitter * (2 * this.#random() - 1)));
    return Math.max(0, jittered);
  }

  #cancelRetry(rec: ChannelRecord): void {
    if (rec.retryTimer !== null) {
      clearTimeout(rec.retryTimer);
      rec.retryTimer = null;
    }
  }

  /**
   * After a reconnect, restore every channel the caller had. Tokens for
   * private-/presence- channels are re-fetched: the old ones were bound to
   * the previous socket_id and are single-use besides.
   */
  async #resubscribeAll(): Promise<void> {
    const epoch = this.#epoch;
    // Every channel starts its attempt now. Taking them one at a time would
    // let a single slow authorize() keep every channel behind it off the
    // wire. The server sizes its per-connection subscribe burst to a full
    // channel set (docs/PROTOCOL.md section 9), and a refusal past it is
    // retried like any other transient failure. A drop mid-restore fails
    // each attempt with ConnectionClosedError, and the next connection's own
    // pass takes over.
    const outcomes = await Promise.all(
      [...this.#channels].map(async ([channel, rec]) =>
        (await this.#resubscribe(channel, rec, epoch, 0)) ? channel : null,
      ),
    );
    const restored = outcomes.filter((c): c is string => c !== null);
    if (this.#epoch === epoch && this.#state === "connected" && restored.length > 0) {
      this.#emit("resubscribed", { channels: restored });
    }
  }

  /**
   * One resubscribe attempt for a channel the caller still holds; true once
   * it is confirmed and the caller still holds it (an unsubscribe while the
   * attempt was in flight means nothing was restored for the caller). A
   * failure decides the record's fate by class:
   * - ConnectionClosedError: the connection dropped again. Keep the record
   *   without an error event; the next #onConnected restores it.
   * - A definitive refusal (isDefinitiveRefusal): surface it. #onErrorFrame
   *   has already dropped the channel rather than pretend it is alive.
   * - Anything else is transient: surface it, keep the record, and retry
   *   on this connection with the reconnect backoff curve.
   */
  async #resubscribe(
    channel: string,
    rec: ChannelRecord,
    epoch: number,
    retries: number,
  ): Promise<boolean> {
    try {
      await this.#ensureSubscribed(channel, rec);
      return this.#channels.get(channel) === rec;
    } catch (e) {
      if (e instanceof ConnectionClosedError) return false;
      const err =
        e instanceof Error ? e : new Error(`resubscribe ${channel} failed: ${String(e)}`);
      this.#emit("error", err);
      if (isDefinitiveRefusal(err)) return false;
      if (this.#channels.get(channel) !== rec) return false; // unsubscribed meanwhile
      if (this.#epoch === epoch && this.#state === "connected") {
        this.#scheduleResubscribe(channel, rec, epoch, retries + 1);
      }
      return false;
    }
  }

  /**
   * Retry a transiently failed resubscribe after a backoff. Bound to the
   * connection it was scheduled on: a drop cancels it (#onDrop), and so does
   * the caller unsubscribing or closing the client.
   */
  #scheduleResubscribe(
    channel: string,
    rec: ChannelRecord,
    epoch: number,
    retries: number,
  ): void {
    this.#cancelRetry(rec);
    rec.retryTimer = setTimeout(() => {
      rec.retryTimer = null;
      if (this.#epoch !== epoch || this.#state !== "connected") return;
      if (this.#channels.get(channel) !== rec) return;
      void this.#resubscribe(channel, rec, epoch, retries).then((ok) => {
        if (ok && this.#epoch === epoch && this.#state === "connected") {
          this.#emit("resubscribed", { channels: [channel] });
        }
      });
    }, this.#backoffDelay(retries));
  }

  // ----- operations --------------------------------------------------------

  /**
   * Subscribe to a channel. Resolves with a Subscription handle once the
   * server acks. `private-` / `presence-` channels require an `authorize`
   * callback in the client options.
   *
   * Subscribing to a channel that is already subscribed reuses the server
   * subscription and just attaches the handler. Every call returns its own
   * handle, with or without a handler, and the channel stays subscribed until
   * the last handle unsubscribes. A function that several handles passed is
   * called once per event.
   */
  async subscribe(
    channel: string,
    handler?: (ev: ChannelEvent) => void,
  ): Promise<Subscription> {
    if (this.#closed) throw new ConnectionClosedError("client is closed");
    if (this.#state !== "connected") {
      throw new ConnectionClosedError(
        `cannot subscribe while ${this.#state}; await connect() first`,
      );
    }
    checkChannelLength("subscribe", channel);
    if (needsToken(channel) && !this.#authorize) {
      throw new ConfigurationError(
        `channel "${channel}" requires a token: pass an authorize() callback in WirefanClientOptions`,
      );
    }

    let rec = this.#channels.get(channel);
    const alreadyConfirmed = rec?.confirmed === true;
    if (!rec) {
      rec = {
        holders: new Map(),
        confirmed: false,
        inflight: null,
        retryTimer: null,
        refusal: null,
      };
      this.#channels.set(channel, rec);
    }
    // This call's own hold on the channel, with or without a handler.
    const holder = Symbol(channel);
    rec.holders.set(holder, handler ?? null);

    if (!alreadyConfirmed) {
      let epoch = this.#epoch;
      for (;;) {
        try {
          await this.#ensureSubscribed(channel, rec);
          break;
        } catch (e) {
          // A drop can cut this attempt short (typically mid-authorize()),
          // and by the time it fails the client may have reconnected and its
          // resubscribe taken the channel over, since the record still holds
          // this handler. Adopt that attempt (already confirmed, still in
          // flight, or a fresh one) rather than reject while the channel
          // lives on without the caller's handler. Each pass needs a newer
          // connection, which bounds the loop.
          if (
            e instanceof ConnectionClosedError &&
            this.#state === "connected" &&
            this.#epoch !== epoch &&
            this.#channels.get(channel) === rec
          ) {
            epoch = this.#epoch;
            continue;
          }
          // Give up this call's own hold only: another handle on the record
          // (and a resubscribe retry pending for it) must outlive this
          // failure.
          rec.holders.delete(holder);
          // Forget only this call's own record. If it was already dropped,
          // a record now under the name belongs to a later subscribe().
          if (this.#channels.get(channel) === rec && rec.holders.size === 0) {
            this.#cancelRetry(rec);
            this.#channels.delete(channel);
            // This attempt failed, but one from before the app last let go of
            // the channel can have got it, and the server then holds it.
            if (rec.confirmed) this.#sendRaw({ type: "unsubscribe", channel });
          }
          // The server refused the channel on a newer connection before this
          // cut-short attempt failed, so there was nothing left to adopt.
          // That refusal is the real outcome; the drop is incidental.
          if (e instanceof ConnectionClosedError && rec.refusal) throw rec.refusal;
          throw e;
        }
      }
    }

    // The handle is bound to this record, not to the channel name: once the
    // record is dropped (a definitive refusal, say), a later subscribe() to
    // the same channel creates a new record that this handle must not claim.
    const held = rec;
    let active = true;
    const client = this;
    return {
      channel,
      get active() {
        return active && client.#channels.get(channel) === held;
      },
      async unsubscribe(): Promise<void> {
        if (!active) return;
        active = false;
        if (client.#channels.get(channel) !== held) return;
        held.holders.delete(holder);
        if (held.holders.size > 0) return; // other handles still want it
        client.#cancelRetry(held);
        client.#channels.delete(channel);
        if (client.#state !== "connected") return; // nothing to tell the server
        await client.#sendOp("unsubscribe", channel, { type: "unsubscribe", channel });
      },
    };
  }

  /**
   * Publish `data` to a channel. The caller must be subscribed (server rule:
   * publish requires a prior subscribe, §5.7). Returns once the frame is
   * handed to the socket; delivery is at-most-once, and only publishWithAck()
   * waits for the server to accept the publish.
   * A server-side rejection (NOT_SUBSCRIBED, RATE_LIMITED, ...) surfaces on
   * the client's "error" event.
   */
  publish(channel: string, data: unknown): void {
    this.#sendPublish({ type: "publish", channel, data });
  }

  /**
   * Publish `data` to a channel and wait for the server's answer. Resolves with
   * the id of the event, which subscribers see as `ev.id`, once the server has
   * accepted the publish. That says nothing about who received it.
   *
   * Rejects with a WirefanError when it was not published; that one does not
   * surface on the "error" event as well. After an AckTimeoutError, or a
   * ConnectionClosedError that came while the call waited, the outcome is
   * unknown, and publishing the same again can deliver it twice. A server up to
   * 1.0.2 never answers: there the publish goes out and the call times out.
   */
  publishWithAck(channel: string, data: unknown): Promise<string> {
    return new Promise<string>((resolve, reject) => {
      const ref = `p${++this.#lastRef}`;
      const timer = setTimeout(() => {
        this.#publishes.delete(ref);
        reject(new AckTimeoutError("publish", channel, this.#ackTimeoutMs));
      }, this.#ackTimeoutMs);
      this.#publishes.set(ref, { resolve, reject, timer });
      try {
        this.#sendPublish({ type: "publish", channel, data, ref });
      } catch (e) {
        this.#takePublish(ref);
        reject(e);
      }
    });
  }

  #sendPublish(frame: { type: "publish"; channel: string; data: unknown; ref?: string }): void {
    if (this.#state !== "connected" || !this.#ws || this.#ws.readyState !== WS_OPEN) {
      throw new ConnectionClosedError(
        `cannot publish while ${this.#state}`,
      );
    }
    checkChannelLength("publish", frame.channel);
    this.#ws.send(JSON.stringify(frame));
  }

  /**
   * End the wait of the publishWithAck() call with this ref and return the
   * call. There is none when the answer has no ref or comes too late.
   */
  #takePublish(ref: string | undefined): PendingPublish | undefined {
    if (ref === undefined) return undefined;
    const call = this.#publishes.get(ref);
    if (call) {
      this.#publishes.delete(ref);
      clearTimeout(call.timer);
    }
    return call;
  }

  /** Concurrent subscribes to the same channel share one wire attempt. */
  #ensureSubscribed(channel: string, rec: ChannelRecord): Promise<void> {
    if (rec.confirmed) return Promise.resolve();
    if (!rec.inflight) {
      const attempt: Promise<void> = this.#sendSubscribe(channel, rec).finally(() => {
        // Only clear our own attempt: #onDrop may already have nulled the
        // slot and a post-reconnect resubscribe may have installed a new one.
        const cur = this.#channels.get(channel);
        if (cur && cur.inflight === attempt) cur.inflight = null;
      });
      rec.inflight = attempt;
    }
    return rec.inflight;
  }

  async #sendSubscribe(channel: string, rec: ChannelRecord): Promise<void> {
    const frame: { type: "subscribe"; channel: string; token?: string } = {
      type: "subscribe",
      channel,
    };
    if (needsToken(channel)) {
      const socketId = this.#socketId;
      if (!socketId) throw new ConnectionClosedError("not connected");
      const epoch = this.#epoch;
      // Re-fetched every time: tokens are single-use and socket-bound.
      frame.token = await this.#authorizeBounded({ socketId, channel }, epoch);
      // The authorize() round trip can span a drop, or a drop AND a
      // reconnect. Checking #state alone is not enough (after a reconnect
      // the state is "connected" again on a different socket), so require
      // the same connection epoch, or the token targets a dead socket_id.
      if (this.#state !== "connected" || this.#epoch !== epoch) {
        throw new ConnectionClosedError("connection dropped while authorizing");
      }
    }
    await this.#sendOp("subscribe", channel, frame, rec);
  }

  /**
   * Call authorize() under the authorizeTimeoutMs deadline. A token fetch
   * can hang for good (fetch has no timeout of its own), and the attempt
   * awaiting it would then never fail, never be retried and never report
   * anything. The result of a call that outlives its deadline is discarded.
   */
  #authorizeBounded(ctx: AuthorizeContext, epoch: number): Promise<string> {
    return new Promise<string>((resolve, reject) => {
      const settle = (): void => {
        clearTimeout(timer);
        this.#authorizing.delete(stop);
      };
      const stop = (err: unknown): void => {
        settle();
        reject(err);
      };
      const fail = (err: unknown): void => {
        // A call that fails, or a deadline that expires, after the connection
        // changed says nothing about the current one: the drop is what ended
        // this attempt, just as when a stale call returns its token late
        // (#sendSubscribe).
        stop(
          this.#state === "connected" && this.#epoch === epoch
            ? err
            : new ConnectionClosedError("connection dropped while authorizing"),
        );
      };
      const timer = setTimeout(() => {
        fail(new AuthorizeTimeoutError(ctx.channel, this.#authorizeTimeoutMs));
      }, this.#authorizeTimeoutMs);
      this.#authorizing.add(stop);
      // The async wrapper turns a synchronous throw into a rejection.
      (async () => this.#authorize!(ctx))()
        .then(resolve, fail)
        .finally(settle);
    });
  }

  #sendOp(
    kind: PendingOp["kind"],
    channel: string,
    frame: object,
    rec: ChannelRecord | null = null,
  ): Promise<void> {
    return new Promise<void>((resolve, reject) => {
      const ws = this.#ws;
      if (!ws || ws.readyState !== WS_OPEN) {
        reject(new ConnectionClosedError("not connected"));
        return;
      }
      const op: PendingOp = {
        kind,
        channel,
        rec,
        resolve,
        reject,
        timer: setTimeout(() => {
          const idx = this.#pending.indexOf(op);
          if (idx !== -1) this.#pending.splice(idx, 1);
          reject(new AckTimeoutError(kind, channel, this.#ackTimeoutMs));
        }, this.#ackTimeoutMs),
      };
      this.#pending.push(op);
      try {
        ws.send(JSON.stringify(frame));
      } catch (e) {
        const idx = this.#pending.indexOf(op);
        if (idx !== -1) this.#pending.splice(idx, 1);
        clearTimeout(op.timer);
        reject(
          e instanceof Error ? e : new ConnectionClosedError("send failed"),
        );
      }
    });
  }
}
