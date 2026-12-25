// VENDORED BUILD, do not edit by hand.
// Source: clients/js/src/index.ts. Regenerate with:
//   cd clients/js && npm run vendor:web
/**
 * @wirefan/client: JavaScript client for the wirefan WebSocket fan-out server.
 *
 * Wire protocol: docs/PROTOCOL.md (protocol id "v1").
 *
 * Single-file on purpose: the compiled output is one dependency-free ESM
 * module, which lets the repo's demo page vendor it without a bundler.
 */
var __classPrivateFieldGet = (this && this.__classPrivateFieldGet) || function (receiver, state, kind, f) {
    if (kind === "a" && !f) throw new TypeError("Private accessor was defined without a getter");
    if (typeof state === "function" ? receiver !== state || !f : !state.has(receiver)) throw new TypeError("Cannot read private member from an object whose class did not declare it");
    return kind === "m" ? f : kind === "a" ? f.call(receiver) : f ? f.value : state.get(receiver);
};
var __classPrivateFieldSet = (this && this.__classPrivateFieldSet) || function (receiver, state, value, kind, f) {
    if (kind === "m") throw new TypeError("Private method is not writable");
    if (kind === "a" && !f) throw new TypeError("Private accessor was defined without a setter");
    if (typeof state === "function" ? receiver !== state || !f : !state.has(receiver)) throw new TypeError("Cannot write private member to an object whose class did not declare it");
    return (kind === "a" ? f.call(receiver, value) : f ? f.value = value : state.set(receiver, value)), value;
};
var _WirefanClient_instances, _WirefanClient_url, _WirefanClient_authorize, _WirefanClient_WS, _WirefanClient_fetch, _WirefanClient_reconnect, _WirefanClient_eventTarget, _WirefanClient_ackTimeoutMs, _WirefanClient_authorizeTimeoutMs, _WirefanClient_handshakeTimeoutMs, _WirefanClient_random, _WirefanClient_ws, _WirefanClient_state, _WirefanClient_socketId, _WirefanClient_closed, _WirefanClient_everConnected, _WirefanClient_attempt, _WirefanClient_failedDials, _WirefanClient_question, _WirefanClient_hint, _WirefanClient_reconnectTimer, _WirefanClient_retryAt, _WirefanClient_dialedAt, _WirefanClient_handshakeTimer, _WirefanClient_epoch, _WirefanClient_channels, _WirefanClient_pending, _WirefanClient_authorizing, _WirefanClient_listeners, _WirefanClient_connectWaiters, _WirefanClient_publishes, _WirefanClient_lastRef, _WirefanClient_emit, _WirefanClient_setState, _WirefanClient_end, _WirefanClient_dial, _WirefanClient_clearHandshakeTimer, _WirefanClient_onMessage, _WirefanClient_onConnected, _WirefanClient_onEvent, _WirefanClient_onErrorFrame, _WirefanClient_pendingIndexFor, _WirefanClient_settleOp, _WirefanClient_sendRaw, _WirefanClient_failPending, _WirefanClient_rejectConnectWaiters, _WirefanClient_onDrop, _WirefanClient_retryIn, _WirefanClient_onNetworkEvent, _WirefanClient_askWhy, _WirefanClient_dropQuestion, _WirefanClient_backoffDelay, _WirefanClient_cancelRetry, _WirefanClient_resubscribeAll, _WirefanClient_resubscribe, _WirefanClient_scheduleResubscribe, _WirefanClient_sendPublish, _WirefanClient_takePublish, _WirefanClient_ensureSubscribed, _WirefanClient_sendSubscribe, _WirefanClient_authorizeBounded, _WirefanClient_sendOp;
// ---------------------------------------------------------------------------
// Errors
// ---------------------------------------------------------------------------
/** A server `error` frame surfaced as a typed exception. */
export class WirefanError extends Error {
    constructor(code, message, detail = {}) {
        super(`${code}: ${message}`);
        this.name = "WirefanError";
        this.code = code;
        this.op = detail.op;
        this.channel = detail.channel;
    }
}
/** The operation could not complete because the connection dropped or closed. */
export class ConnectionClosedError extends Error {
    constructor(message, closeCode, reason) {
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
    constructor(op, channel, ms) {
        super(`${op} "${channel}" not acknowledged within ${ms}ms`);
        this.name = "AckTimeoutError";
    }
}
/** An `authorize()` call did not settle within `authorizeTimeoutMs`. */
export class AuthorizeTimeoutError extends Error {
    constructor(channel, ms) {
        super(`authorize() for "${channel}" did not settle within ${ms}ms`);
        this.name = "AuthorizeTimeoutError";
        this.channel = channel;
    }
}
/** The client was used in a way its configuration cannot support. */
export class ConfigurationError extends Error {
    constructor(message) {
        super(message);
        this.name = "ConfigurationError";
    }
}
const WS_CONNECTING = 0;
const WS_OPEN = 1;
/**
 * Stop listening to a socket. An error handler that does nothing stays on it:
 * the `ws` package fires `error` when a socket is closed while it is still
 * connecting, and Node exits when nothing handles that.
 */
function detach(ws) {
    ws.onopen = ws.onmessage = ws.onclose = null;
    ws.onerror = () => { };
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
const SUBSCRIBE_ERROR_CODES = new Set([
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
const DEFINITIVE_SUBSCRIBE_CODES = new Set([
    "AUTH_FAILED",
    "AUTH_REPLAYED",
    "RESERVED_CHANNEL",
    "FORBIDDEN_SCOPE",
    "BAD_CHANNEL",
]);
function isDefinitiveRefusal(err) {
    if (!(err instanceof WirefanError))
        return false;
    return DEFINITIVE_SUBSCRIBE_CODES.has(err.code) || err.code.startsWith("LIMIT_");
}
const DEFAULT_RECONNECT = {
    initialDelayMs: 300,
    maxDelayMs: 15000,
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
const FINAL_CLOSE_REASONS = new Map([
    ["key revoked", "key-revoked"],
]);
/** What a browser fires when the network may be back. All three reach `window`. */
const NETWORK_EVENTS = ["online", "visibilitychange", "pageshow"];
/** A network event never moves a dial to within this long of the last one. */
const MIN_REDIAL_MS = 1000;
function globalEventTarget() {
    const g = globalThis;
    return g.addEventListener && g.removeEventListener ? g : false;
}
function needsToken(channel) {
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
function checkChannelLength(op, channel) {
    if (utf8Encoder.encode(channel).length > MAX_CHANNEL_BYTES) {
        throw new WirefanError("BAD_CHANNEL", `channel name exceeds ${MAX_CHANNEL_BYTES} bytes`, { op, channel });
    }
}
function buildUrl(raw, key) {
    let url = raw;
    if (url.startsWith("https://"))
        url = "wss://" + url.slice(8);
    else if (url.startsWith("http://"))
        url = "ws://" + url.slice(7);
    const u = new URL(url);
    if (u.pathname === "/" || u.pathname === "")
        u.pathname = "/v1/connect";
    u.searchParams.set("key", key);
    return u.toString();
}
// ---------------------------------------------------------------------------
// Client
// ---------------------------------------------------------------------------
export class WirefanClient {
    constructor(options) {
        _WirefanClient_instances.add(this);
        _WirefanClient_url.set(this, void 0);
        _WirefanClient_authorize.set(this, void 0);
        _WirefanClient_WS.set(this, void 0);
        _WirefanClient_fetch.set(this, void 0);
        _WirefanClient_reconnect.set(this, void 0);
        _WirefanClient_eventTarget.set(this, void 0);
        _WirefanClient_ackTimeoutMs.set(this, void 0);
        _WirefanClient_authorizeTimeoutMs.set(this, void 0);
        _WirefanClient_handshakeTimeoutMs.set(this, void 0);
        _WirefanClient_random.set(this, void 0);
        _WirefanClient_ws.set(this, null);
        _WirefanClient_state.set(this, "idle");
        _WirefanClient_socketId.set(this, null);
        _WirefanClient_closed.set(this, false);
        /**
         * Set by the first `connected` frame. The retry counter cannot answer
         * "is this a reconnect?": it is also non-zero when the very first dial
         * failed and a later attempt is the first to succeed.
         */
        _WirefanClient_everConnected.set(this, false);
        _WirefanClient_attempt.set(this, 0);
        /** Dials in a row that ended before their `connected` frame. */
        _WirefanClient_failedDials.set(this, 0);
        /** The request asking the server why dials fail, while one is out. */
        _WirefanClient_question.set(this, null);
        /** What the last answer said, until a dial gets through. */
        _WirefanClient_hint.set(this, void 0);
        _WirefanClient_reconnectTimer.set(this, null);
        /**
         * When that timer is due, and when the last dial started. Both are read
         * from performance.now(), the clock timers run on: Date.now() moves on while
         * a laptop sleeps, and would call a retry overdue that is still seconds away.
         * The one exception is the back/forward cache. Firefox and Safari stop the
         * timers of a page there, but not this clock, so a page that comes back
         * cannot go by #retryAt.
         */
        _WirefanClient_retryAt.set(this, 0);
        _WirefanClient_dialedAt.set(this, 0);
        _WirefanClient_handshakeTimer.set(this, null);
        /**
         * Bumped on every `connected` frame. Async work that spans an await (the
         * `authorize()` round trip) captures the epoch first and re-checks it after,
         * so a token minted against one connection can never be sent on a later one.
         */
        _WirefanClient_epoch.set(this, 0);
        _WirefanClient_channels.set(this, new Map());
        _WirefanClient_pending.set(this, []);
        /** One function per authorize() call that is out. It ends the wait for it. */
        _WirefanClient_authorizing.set(this, new Set());
        _WirefanClient_listeners.set(this, new Map());
        _WirefanClient_connectWaiters.set(this, []);
        /**
         * The publishWithAck() calls that wait for an answer, by the `ref` of their
         * frame. They are not in #pending, because that goes by kind and channel,
         * which do not tell apart several publishes to one channel.
         */
        _WirefanClient_publishes.set(this, new Map());
        _WirefanClient_lastRef.set(this, 0);
        /**
         * The network may be back, or somebody looks at the page again. Move a retry
         * that is still far off up to the first backoff step. The backoff starts
         * over either way, because a network that is not quite up yet fails the next
         * dial too, and the one after it should not wait for the cap. The count
         * toward maxAttempts starts over with it: the attempts that were left would
         * otherwise go by within seconds, and the client would give up just as the
         * network returns.
         */
        _WirefanClient_onNetworkEvent.set(this, (ev) => {
            if (ev.type === "pageshow" && !ev.persisted)
                return;
            // Without a document, as in a worker, there is nothing to hide.
            if (ev.type === "visibilitychange" && globalThis.document?.visibilityState === "hidden")
                return;
            if (__classPrivateFieldGet(this, _WirefanClient_reconnectTimer, "f") === null) {
                // Connected, or dialing already. If that dial fails, the backoff and the
                // count start from the beginning.
                __classPrivateFieldSet(this, _WirefanClient_attempt, 0, "f");
                return;
            }
            __classPrivateFieldSet(this, _WirefanClient_attempt, 1, "f");
            const now = performance.now();
            const delayMs = Math.max(__classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_backoffDelay).call(this, __classPrivateFieldGet(this, _WirefanClient_attempt, "f")), Math.ceil(__classPrivateFieldGet(this, _WirefanClient_dialedAt, "f") + MIN_REDIAL_MS - now));
            // A page that was cached does not know how much of its wait is left.
            if (ev.type === "pageshow" || now + delayMs < __classPrivateFieldGet(this, _WirefanClient_retryAt, "f"))
                __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_retryIn).call(this, delayMs);
        });
        if (!options.url)
            throw new ConfigurationError("url is required");
        if (!options.key)
            throw new ConfigurationError("key is required");
        __classPrivateFieldSet(this, _WirefanClient_url, buildUrl(options.url, options.key), "f");
        __classPrivateFieldSet(this, _WirefanClient_authorize, options.authorize, "f");
        const WS = options.webSocket ??
            globalThis.WebSocket;
        if (!WS) {
            throw new ConfigurationError("no WebSocket implementation: pass options.webSocket (e.g. from the 'ws' package) on platforms without a global WebSocket");
        }
        __classPrivateFieldSet(this, _WirefanClient_WS, WS, "f");
        // Browsers refuse to run the global one as a method of anything else.
        __classPrivateFieldSet(this, _WirefanClient_fetch, options.fetch ??
            (options.webSocket ? false : (url, init) => globalThis.fetch(url, init)), "f");
        // One by one, because with a spread a value that is there but undefined
        // would replace the default.
        const r = options.reconnect ?? {};
        __classPrivateFieldSet(this, _WirefanClient_reconnect, r === false
            ? false
            : {
                initialDelayMs: r.initialDelayMs ?? DEFAULT_RECONNECT.initialDelayMs,
                maxDelayMs: r.maxDelayMs ?? DEFAULT_RECONNECT.maxDelayMs,
                multiplier: r.multiplier ?? DEFAULT_RECONNECT.multiplier,
                jitter: r.jitter ?? DEFAULT_RECONNECT.jitter,
                maxAttempts: r.maxAttempts ?? DEFAULT_RECONNECT.maxAttempts,
            }, "f");
        __classPrivateFieldSet(this, _WirefanClient_eventTarget, options.eventTarget ?? globalEventTarget(), "f");
        __classPrivateFieldSet(this, _WirefanClient_ackTimeoutMs, options.ackTimeoutMs ?? 10000, "f");
        __classPrivateFieldSet(this, _WirefanClient_authorizeTimeoutMs, options.authorizeTimeoutMs ?? __classPrivateFieldGet(this, _WirefanClient_ackTimeoutMs, "f"), "f");
        __classPrivateFieldSet(this, _WirefanClient_handshakeTimeoutMs, options.handshakeTimeoutMs ?? 10000, "f");
        __classPrivateFieldSet(this, _WirefanClient_random, options.random ?? Math.random, "f");
    }
    /** Current lifecycle state. */
    get state() {
        return __classPrivateFieldGet(this, _WirefanClient_state, "f");
    }
    /** The server-issued socket id, or null while not connected. */
    get socketId() {
        return __classPrivateFieldGet(this, _WirefanClient_socketId, "f");
    }
    // ----- events ------------------------------------------------------------
    /** Register a listener. Returns a function that removes it. */
    on(event, handler) {
        let set = __classPrivateFieldGet(this, _WirefanClient_listeners, "f").get(event);
        if (!set) {
            set = new Set();
            __classPrivateFieldGet(this, _WirefanClient_listeners, "f").set(event, set);
        }
        set.add(handler);
        return () => this.off(event, handler);
    }
    off(event, handler) {
        __classPrivateFieldGet(this, _WirefanClient_listeners, "f").get(event)?.delete(handler);
    }
    // ----- lifecycle ---------------------------------------------------------
    /**
     * Open the connection. Resolves once the server's `connected` frame arrives.
     * With reconnect enabled the promise stays pending across failed attempts
     * and rejects only when retries are exhausted, the server refuses or revokes
     * the key, or the client is closed.
     */
    connect() {
        if (__classPrivateFieldGet(this, _WirefanClient_closed, "f")) {
            return Promise.reject(new ConnectionClosedError("client is closed; create a new WirefanClient"));
        }
        // Not #state, which is still "connected" while `disconnected` listeners run.
        if (__classPrivateFieldGet(this, _WirefanClient_socketId, "f") !== null)
            return Promise.resolve();
        const p = new Promise((resolve, reject) => {
            __classPrivateFieldGet(this, _WirefanClient_connectWaiters, "f").push({ resolve, reject });
        });
        if (__classPrivateFieldGet(this, _WirefanClient_state, "f") === "idle") {
            if (__classPrivateFieldGet(this, _WirefanClient_eventTarget, "f")) {
                for (const type of NETWORK_EVENTS) {
                    __classPrivateFieldGet(this, _WirefanClient_eventTarget, "f").addEventListener(type, __classPrivateFieldGet(this, _WirefanClient_onNetworkEvent, "f"));
                }
            }
            __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_setState).call(this, "connecting");
            __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_dial).call(this);
        }
        return p;
    }
    /**
     * Permanently close the client. No reconnect will ever follow. In-flight
     * operations reject with ConnectionClosedError. The instance cannot be
     * reused; construct a new client to connect again.
     */
    close() {
        if (__classPrivateFieldGet(this, _WirefanClient_closed, "f"))
            return;
        __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_end).call(this, "explicit", new ConnectionClosedError("client closed"));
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
    async subscribe(channel, handler) {
        if (__classPrivateFieldGet(this, _WirefanClient_closed, "f"))
            throw new ConnectionClosedError("client is closed");
        if (__classPrivateFieldGet(this, _WirefanClient_state, "f") !== "connected") {
            throw new ConnectionClosedError(`cannot subscribe while ${__classPrivateFieldGet(this, _WirefanClient_state, "f")}; await connect() first`);
        }
        checkChannelLength("subscribe", channel);
        if (needsToken(channel) && !__classPrivateFieldGet(this, _WirefanClient_authorize, "f")) {
            throw new ConfigurationError(`channel "${channel}" requires a token: pass an authorize() callback in WirefanClientOptions`);
        }
        let rec = __classPrivateFieldGet(this, _WirefanClient_channels, "f").get(channel);
        const alreadyConfirmed = rec?.confirmed === true;
        if (!rec) {
            rec = {
                holders: new Map(),
                confirmed: false,
                inflight: null,
                retryTimer: null,
                refusal: null,
            };
            __classPrivateFieldGet(this, _WirefanClient_channels, "f").set(channel, rec);
        }
        // This call's own hold on the channel, with or without a handler.
        const holder = Symbol(channel);
        rec.holders.set(holder, handler ?? null);
        if (!alreadyConfirmed) {
            let epoch = __classPrivateFieldGet(this, _WirefanClient_epoch, "f");
            for (;;) {
                try {
                    await __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_ensureSubscribed).call(this, channel, rec);
                    break;
                }
                catch (e) {
                    // A drop can cut this attempt short (typically mid-authorize()),
                    // and by the time it fails the client may have reconnected and its
                    // resubscribe taken the channel over, since the record still holds
                    // this handler. Adopt that attempt (already confirmed, still in
                    // flight, or a fresh one) rather than reject while the channel
                    // lives on without the caller's handler. Each pass needs a newer
                    // connection, which bounds the loop.
                    if (e instanceof ConnectionClosedError &&
                        __classPrivateFieldGet(this, _WirefanClient_state, "f") === "connected" &&
                        __classPrivateFieldGet(this, _WirefanClient_epoch, "f") !== epoch &&
                        __classPrivateFieldGet(this, _WirefanClient_channels, "f").get(channel) === rec) {
                        epoch = __classPrivateFieldGet(this, _WirefanClient_epoch, "f");
                        continue;
                    }
                    // Give up this call's own hold only: another handle on the record
                    // (and a resubscribe retry pending for it) must outlive this
                    // failure.
                    rec.holders.delete(holder);
                    // Forget only this call's own record. If it was already dropped,
                    // a record now under the name belongs to a later subscribe().
                    if (__classPrivateFieldGet(this, _WirefanClient_channels, "f").get(channel) === rec && rec.holders.size === 0) {
                        __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_cancelRetry).call(this, rec);
                        __classPrivateFieldGet(this, _WirefanClient_channels, "f").delete(channel);
                        // This attempt failed, but one from before the app last let go of
                        // the channel can have got it, and the server then holds it.
                        if (rec.confirmed)
                            __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_sendRaw).call(this, { type: "unsubscribe", channel });
                    }
                    // The server refused the channel on a newer connection before this
                    // cut-short attempt failed, so there was nothing left to adopt.
                    // That refusal is the real outcome; the drop is incidental.
                    if (e instanceof ConnectionClosedError && rec.refusal)
                        throw rec.refusal;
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
                return active && __classPrivateFieldGet(client, _WirefanClient_channels, "f").get(channel) === held;
            },
            async unsubscribe() {
                if (!active)
                    return;
                active = false;
                if (__classPrivateFieldGet(client, _WirefanClient_channels, "f").get(channel) !== held)
                    return;
                held.holders.delete(holder);
                if (held.holders.size > 0)
                    return; // other handles still want it
                __classPrivateFieldGet(client, _WirefanClient_instances, "m", _WirefanClient_cancelRetry).call(client, held);
                __classPrivateFieldGet(client, _WirefanClient_channels, "f").delete(channel);
                if (__classPrivateFieldGet(client, _WirefanClient_state, "f") !== "connected")
                    return; // nothing to tell the server
                await __classPrivateFieldGet(client, _WirefanClient_instances, "m", _WirefanClient_sendOp).call(client, "unsubscribe", channel, { type: "unsubscribe", channel });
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
    publish(channel, data) {
        __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_sendPublish).call(this, { type: "publish", channel, data });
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
    publishWithAck(channel, data) {
        return new Promise((resolve, reject) => {
            var _a;
            const ref = `p${__classPrivateFieldSet(this, _WirefanClient_lastRef, (_a = __classPrivateFieldGet(this, _WirefanClient_lastRef, "f"), ++_a), "f")}`;
            const timer = setTimeout(() => {
                __classPrivateFieldGet(this, _WirefanClient_publishes, "f").delete(ref);
                reject(new AckTimeoutError("publish", channel, __classPrivateFieldGet(this, _WirefanClient_ackTimeoutMs, "f")));
            }, __classPrivateFieldGet(this, _WirefanClient_ackTimeoutMs, "f"));
            __classPrivateFieldGet(this, _WirefanClient_publishes, "f").set(ref, { resolve, reject, timer });
            try {
                __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_sendPublish).call(this, { type: "publish", channel, data, ref });
            }
            catch (e) {
                __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_takePublish).call(this, ref);
                reject(e);
            }
        });
    }
}
_WirefanClient_url = new WeakMap(), _WirefanClient_authorize = new WeakMap(), _WirefanClient_WS = new WeakMap(), _WirefanClient_fetch = new WeakMap(), _WirefanClient_reconnect = new WeakMap(), _WirefanClient_eventTarget = new WeakMap(), _WirefanClient_ackTimeoutMs = new WeakMap(), _WirefanClient_authorizeTimeoutMs = new WeakMap(), _WirefanClient_handshakeTimeoutMs = new WeakMap(), _WirefanClient_random = new WeakMap(), _WirefanClient_ws = new WeakMap(), _WirefanClient_state = new WeakMap(), _WirefanClient_socketId = new WeakMap(), _WirefanClient_closed = new WeakMap(), _WirefanClient_everConnected = new WeakMap(), _WirefanClient_attempt = new WeakMap(), _WirefanClient_failedDials = new WeakMap(), _WirefanClient_question = new WeakMap(), _WirefanClient_hint = new WeakMap(), _WirefanClient_reconnectTimer = new WeakMap(), _WirefanClient_retryAt = new WeakMap(), _WirefanClient_dialedAt = new WeakMap(), _WirefanClient_handshakeTimer = new WeakMap(), _WirefanClient_epoch = new WeakMap(), _WirefanClient_channels = new WeakMap(), _WirefanClient_pending = new WeakMap(), _WirefanClient_authorizing = new WeakMap(), _WirefanClient_listeners = new WeakMap(), _WirefanClient_connectWaiters = new WeakMap(), _WirefanClient_publishes = new WeakMap(), _WirefanClient_lastRef = new WeakMap(), _WirefanClient_onNetworkEvent = new WeakMap(), _WirefanClient_instances = new WeakSet(), _WirefanClient_emit = function _WirefanClient_emit(event, payload) {
    const set = __classPrivateFieldGet(this, _WirefanClient_listeners, "f").get(event);
    if (!set)
        return;
    for (const h of [...set]) {
        try {
            h(payload);
        }
        catch {
            // A throwing listener must not break dispatch to the others.
        }
    }
}, _WirefanClient_setState = function _WirefanClient_setState(next) {
    if (next === __classPrivateFieldGet(this, _WirefanClient_state, "f"))
        return;
    const previous = __classPrivateFieldGet(this, _WirefanClient_state, "f");
    __classPrivateFieldSet(this, _WirefanClient_state, next, "f");
    __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_emit).call(this, "state", { state: next, previous });
}, _WirefanClient_end = function _WirefanClient_end(reason, err) {
    __classPrivateFieldSet(this, _WirefanClient_closed, true, "f");
    if (__classPrivateFieldGet(this, _WirefanClient_reconnectTimer, "f") !== null) {
        clearTimeout(__classPrivateFieldGet(this, _WirefanClient_reconnectTimer, "f"));
        __classPrivateFieldSet(this, _WirefanClient_reconnectTimer, null, "f");
    }
    __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_clearHandshakeTimer).call(this);
    __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_dropQuestion).call(this);
    if (__classPrivateFieldGet(this, _WirefanClient_eventTarget, "f")) {
        for (const type of NETWORK_EVENTS) {
            __classPrivateFieldGet(this, _WirefanClient_eventTarget, "f").removeEventListener(type, __classPrivateFieldGet(this, _WirefanClient_onNetworkEvent, "f"));
        }
    }
    const ws = __classPrivateFieldGet(this, _WirefanClient_ws, "f");
    __classPrivateFieldSet(this, _WirefanClient_ws, null, "f");
    if (ws) {
        detach(ws);
        try {
            ws.close(1000, "client-close");
        }
        catch {
            // Closing an already-failed socket may throw; the socket is gone either way.
        }
    }
    __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_failPending).call(this, err);
    for (const stop of __classPrivateFieldGet(this, _WirefanClient_authorizing, "f"))
        stop(err);
    __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_rejectConnectWaiters).call(this, err);
    __classPrivateFieldSet(this, _WirefanClient_socketId, null, "f");
    for (const rec of __classPrivateFieldGet(this, _WirefanClient_channels, "f").values()) {
        __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_cancelRetry).call(this, rec);
        rec.holders.clear();
    }
    __classPrivateFieldGet(this, _WirefanClient_channels, "f").clear();
    __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_setState).call(this, "closed");
    __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_emit).call(this, "closed", { reason });
}, _WirefanClient_dial = function _WirefanClient_dial() {
    if (__classPrivateFieldGet(this, _WirefanClient_closed, "f"))
        return; // by a listener for the "connecting" state
    __classPrivateFieldSet(this, _WirefanClient_dialedAt, performance.now(), "f");
    let ws;
    try {
        ws = new (__classPrivateFieldGet(this, _WirefanClient_WS, "f"))(__classPrivateFieldGet(this, _WirefanClient_url, "f"));
    }
    catch (e) {
        __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_onDrop).call(this, undefined, e instanceof Error ? e.message : String(e));
        return;
    }
    __classPrivateFieldSet(this, _WirefanClient_ws, ws, "f");
    ws.onmessage = (ev) => __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_onMessage).call(this, ev.data);
    ws.onclose = (ev) => {
        if (__classPrivateFieldGet(this, _WirefanClient_ws, "f") !== ws)
            return;
        __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_onDrop).call(this, ev.code, ev.reason);
    };
    ws.onerror = () => {
        // In a browser the socket is closed by now and `close` comes next.
        // Node 22 reports a failed dial with this event alone: the socket stays
        // in CONNECTING, and calling close() on it only fires this again.
        if (__classPrivateFieldGet(this, _WirefanClient_ws, "f") === ws && ws.readyState === WS_CONNECTING)
            __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_onDrop).call(this, 1006);
    };
    // The connection is not usable until the `connected` frame (§3.3);
    // onopen is intentionally not treated as "ready".
    ws.onopen = null;
    // Bound the whole handshake. Without this, an upgrade that succeeds and
    // then goes silent (no `connected` frame, no close) would strand the
    // client in "connecting" with no event ever firing.
    __classPrivateFieldSet(this, _WirefanClient_handshakeTimer, setTimeout(() => {
        __classPrivateFieldSet(this, _WirefanClient_handshakeTimer, null, "f");
        if (__classPrivateFieldGet(this, _WirefanClient_ws, "f") !== ws || __classPrivateFieldGet(this, _WirefanClient_state, "f") === "connected")
            return;
        // Detach handlers first so ws.close() cannot re-enter #onDrop; then
        // route through #onDrop once so backoff/maxAttempts work unchanged.
        detach(ws);
        try {
            ws.close(4000, "handshake-timeout");
        }
        catch {
            // Closing a not-yet-open socket may throw; it is abandoned either way.
        }
        __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_onDrop).call(this, undefined, "handshake timeout");
    }, __classPrivateFieldGet(this, _WirefanClient_handshakeTimeoutMs, "f")), "f");
}, _WirefanClient_clearHandshakeTimer = function _WirefanClient_clearHandshakeTimer() {
    if (__classPrivateFieldGet(this, _WirefanClient_handshakeTimer, "f") !== null) {
        clearTimeout(__classPrivateFieldGet(this, _WirefanClient_handshakeTimer, "f"));
        __classPrivateFieldSet(this, _WirefanClient_handshakeTimer, null, "f");
    }
}, _WirefanClient_onMessage = function _WirefanClient_onMessage(raw) {
    if (typeof raw !== "string")
        return; // protocol is text frames only (§2)
    let frame;
    try {
        frame = JSON.parse(raw);
    }
    catch {
        return; // unparseable server frame; ignore
    }
    switch (frame.type) {
        case "connected":
            __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_onConnected).call(this, frame);
            return;
        case "subscribed":
            __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_settleOp).call(this, "subscribe", frame.channel);
            return;
        case "unsubscribed":
            __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_settleOp).call(this, "unsubscribe", frame.channel);
            return;
        case "event":
            __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_onEvent).call(this, frame);
            return;
        case "published":
            __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_takePublish).call(this, frame.ref)?.resolve(frame.id);
            return;
        case "error":
            __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_onErrorFrame).call(this, frame);
            return;
        default:
            // Unknown frame types must be ignored (§14 forward-compatibility).
            return;
    }
}, _WirefanClient_onConnected = function _WirefanClient_onConnected(frame) {
    __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_clearHandshakeTimer).call(this);
    __classPrivateFieldSet(this, _WirefanClient_epoch, __classPrivateFieldGet(this, _WirefanClient_epoch, "f") + 1, "f");
    __classPrivateFieldSet(this, _WirefanClient_socketId, frame.socket_id, "f");
    const reconnected = __classPrivateFieldGet(this, _WirefanClient_everConnected, "f");
    __classPrivateFieldSet(this, _WirefanClient_everConnected, true, "f");
    __classPrivateFieldSet(this, _WirefanClient_attempt, 0, "f");
    __classPrivateFieldSet(this, _WirefanClient_failedDials, 0, "f");
    __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_dropQuestion).call(this);
    __classPrivateFieldSet(this, _WirefanClient_hint, undefined, "f");
    __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_setState).call(this, "connected");
    if (frame.version !== "v1") {
        __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_emit).call(this, "error", new Error(`server speaks protocol "${frame.version}", client expects "v1"`));
    }
    const waiters = __classPrivateFieldGet(this, _WirefanClient_connectWaiters, "f");
    __classPrivateFieldSet(this, _WirefanClient_connectWaiters, [], "f");
    for (const w of waiters)
        w.resolve();
    __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_emit).call(this, "connected", { socketId: frame.socket_id, reconnected });
    if (reconnected)
        void __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_resubscribeAll).call(this);
}, _WirefanClient_onEvent = function _WirefanClient_onEvent(frame) {
    const rec = __classPrivateFieldGet(this, _WirefanClient_channels, "f").get(frame.channel);
    if (!rec)
        return;
    const ev = {
        channel: frame.channel,
        data: frame.data,
        id: frame.id,
    };
    // A snapshot, and a Set so that a function several handles passed is
    // still called once per event.
    for (const h of new Set(rec.holders.values())) {
        if (!h)
            continue;
        try {
            h(ev);
        }
        catch {
            // A throwing handler must not break dispatch to the others.
        }
    }
}, _WirefanClient_onErrorFrame = function _WirefanClient_onErrorFrame(frame) {
    const detail = {};
    if (typeof frame.op === "string")
        detail.op = frame.op;
    if (typeof frame.channel === "string")
        detail.channel = frame.channel;
    const err = new WirefanError(frame.code, frame.message, detail);
    const publish = __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_takePublish).call(this, frame.ref);
    if (publish) {
        publish.reject(err);
        return;
    }
    const idx = __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_pendingIndexFor).call(this, frame);
    if (idx === -1) {
        __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_emit).call(this, "error", err);
        return;
    }
    const op = __classPrivateFieldGet(this, _WirefanClient_pending, "f").splice(idx, 1)[0];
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
        const rec = __classPrivateFieldGet(this, _WirefanClient_channels, "f").get(op.channel);
        if (rec && rec === op.rec && !rec.confirmed) {
            __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_cancelRetry).call(this, rec);
            __classPrivateFieldGet(this, _WirefanClient_channels, "f").delete(op.channel);
            rec.refusal = err;
        }
    }
    op.reject(err);
}, _WirefanClient_pendingIndexFor = function _WirefanClient_pendingIndexFor(frame) {
    if (frame.op !== undefined || frame.channel !== undefined) {
        // The server named the frame it answers: route exactly, never guess.
        // publish() has no pending op, so its errors go to the error event.
        if (frame.op !== "subscribe" && frame.op !== "unsubscribe")
            return -1;
        // A missing channel means the client sent none (only "" can do that).
        const channel = frame.channel ?? "";
        return __classPrivateFieldGet(this, _WirefanClient_pending, "f").findIndex((op) => op.kind === frame.op && op.channel === channel);
    }
    // Older server: the frame names no operation. It handles inbound frames
    // sequentially, so an error answering a control op arrives before any
    // later op's ack: attribute by code class to the oldest pending subscribe.
    if (!SUBSCRIBE_ERROR_CODES.has(frame.code))
        return -1;
    return __classPrivateFieldGet(this, _WirefanClient_pending, "f").findIndex((op) => op.kind === "subscribe");
}, _WirefanClient_settleOp = function _WirefanClient_settleOp(kind, channel) {
    const idx = __classPrivateFieldGet(this, _WirefanClient_pending, "f").findIndex((op) => op.kind === kind && op.channel === channel);
    let undoneLater = false;
    if (idx !== -1) {
        const op = __classPrivateFieldGet(this, _WirefanClient_pending, "f").splice(idx, 1)[0];
        // #pending is in send order and the server answers frames in that
        // order, so an unsubscribe for this channel still pending behind this
        // subscribe has not reached the server yet and will undo it there.
        undoneLater =
            kind === "subscribe" &&
                __classPrivateFieldGet(this, _WirefanClient_pending, "f")
                    .slice(idx)
                    .some((p) => p.kind === "unsubscribe" && p.channel === channel);
        clearTimeout(op.timer);
        op.resolve();
    }
    if (kind === "subscribe") {
        const rec = __classPrivateFieldGet(this, _WirefanClient_channels, "f").get(channel);
        if (rec) {
            // With an unsubscribe on its way, this record belongs to a later
            // subscribe(), and the answer to that one is still to come.
            if (!undoneLater)
                rec.confirmed = true;
        }
        else if (!undoneLater) {
            // Nobody wants this channel any more (the subscribe timed out or was
            // abandoned before its ack landed), but the server now holds it and
            // would keep fanning events to a record that no longer exists. Undo
            // it. Fire-and-forget: the unsubscribed ack matches no pending op.
            __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_sendRaw).call(this, { type: "unsubscribe", channel });
        }
    }
}, _WirefanClient_sendRaw = function _WirefanClient_sendRaw(frame) {
    const ws = __classPrivateFieldGet(this, _WirefanClient_ws, "f");
    if (!ws || ws.readyState !== WS_OPEN)
        return;
    try {
        ws.send(JSON.stringify(frame));
    }
    catch {
        // The socket is failing; its close event drives the drop path.
    }
}, _WirefanClient_failPending = function _WirefanClient_failPending(err) {
    const pending = [...__classPrivateFieldGet(this, _WirefanClient_pending, "f"), ...__classPrivateFieldGet(this, _WirefanClient_publishes, "f").values()];
    __classPrivateFieldSet(this, _WirefanClient_pending, [], "f");
    __classPrivateFieldGet(this, _WirefanClient_publishes, "f").clear();
    for (const op of pending) {
        clearTimeout(op.timer);
        op.reject(err);
    }
}, _WirefanClient_rejectConnectWaiters = function _WirefanClient_rejectConnectWaiters(err) {
    const waiters = __classPrivateFieldGet(this, _WirefanClient_connectWaiters, "f");
    __classPrivateFieldSet(this, _WirefanClient_connectWaiters, [], "f");
    for (const w of waiters)
        w.reject(err);
}, _WirefanClient_onDrop = function _WirefanClient_onDrop(code, reason) {
    if (__classPrivateFieldGet(this, _WirefanClient_closed, "f"))
        return;
    __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_clearHandshakeTimer).call(this);
    const ws = __classPrivateFieldGet(this, _WirefanClient_ws, "f");
    __classPrivateFieldSet(this, _WirefanClient_ws, null, "f");
    if (ws)
        detach(ws);
    __classPrivateFieldSet(this, _WirefanClient_socketId, null, "f");
    __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_failPending).call(this, new ConnectionClosedError("connection dropped", code, reason));
    // Reset per-connection subscription state. Clearing `inflight` matters:
    // a subscribe attempt stuck awaiting authorize() when the drop hit is now
    // stale (its token targets the dead socket), and the post-reconnect
    // resubscribe must start a fresh attempt, not adopt the old one. A
    // pending resubscribe retry is moot too: the next #onConnected restores
    // every record from scratch.
    for (const rec of __classPrivateFieldGet(this, _WirefanClient_channels, "f").values()) {
        rec.confirmed = false;
        rec.inflight = null;
        __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_cancelRetry).call(this, rec);
    }
    // A dial that failed, not a live connection that dropped.
    if (__classPrivateFieldGet(this, _WirefanClient_state, "f") !== "connected")
        __classPrivateFieldSet(this, _WirefanClient_failedDials, __classPrivateFieldGet(this, _WirefanClient_failedDials, "f") + 1, "f");
    const final = code === 1008 ? FINAL_CLOSE_REASONS.get(reason ?? "") : undefined;
    const canRetry = final === undefined &&
        __classPrivateFieldGet(this, _WirefanClient_reconnect, "f") !== false &&
        __classPrivateFieldGet(this, _WirefanClient_attempt, "f") + 1 <= __classPrivateFieldGet(this, _WirefanClient_reconnect, "f").maxAttempts;
    __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_emit).call(this, "disconnected", { willReconnect: canRetry, ...(code !== undefined ? { code } : {}), ...(reason ? { reason } : {}) });
    if (__classPrivateFieldGet(this, _WirefanClient_closed, "f"))
        return; // a listener called close(), here and below
    if (!canRetry) {
        const why = final
            ? `the server no longer accepts the API key: ${reason}`
            : "reconnect attempts exhausted";
        __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_end).call(this, final ?? "exhausted", new ConnectionClosedError(why, code, reason));
        return;
    }
    __classPrivateFieldSet(this, _WirefanClient_attempt, __classPrivateFieldGet(this, _WirefanClient_attempt, "f") + 1, "f");
    __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_setState).call(this, "reconnecting");
    if (__classPrivateFieldGet(this, _WirefanClient_closed, "f"))
        return;
    __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_retryIn).call(this, __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_backoffDelay).call(this, __classPrivateFieldGet(this, _WirefanClient_attempt, "f")));
    if (__classPrivateFieldGet(this, _WirefanClient_closed, "f"))
        return;
    if (__classPrivateFieldGet(this, _WirefanClient_failedDials, "f") >= 2)
        void __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_askWhy).call(this);
}, _WirefanClient_retryIn = function _WirefanClient_retryIn(delayMs) {
    if (__classPrivateFieldGet(this, _WirefanClient_reconnectTimer, "f") !== null)
        clearTimeout(__classPrivateFieldGet(this, _WirefanClient_reconnectTimer, "f"));
    __classPrivateFieldSet(this, _WirefanClient_retryAt, performance.now() + delayMs, "f");
    __classPrivateFieldSet(this, _WirefanClient_reconnectTimer, setTimeout(() => {
        __classPrivateFieldSet(this, _WirefanClient_reconnectTimer, null, "f");
        __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_dial).call(this);
    }, delayMs), "f");
    // Last, because a listener may call close(), which clears the timer.
    __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_emit).call(this, "reconnecting", {
        attempt: __classPrivateFieldGet(this, _WirefanClient_attempt, "f"),
        delayMs,
        ...(__classPrivateFieldGet(this, _WirefanClient_hint, "f") ? { hint: __classPrivateFieldGet(this, _WirefanClient_hint, "f") } : {}),
    });
}, _WirefanClient_askWhy = 
/**
 * Ask the server why dials keep failing. It gives a plain GET for the
 * connect URL the answer it gave the upgrade (docs/PROTOCOL.md §3.2), and a
 * GET's answer can be read. There is one request at a time, and the retries
 * go on without waiting for it.
 */
async function _WirefanClient_askWhy() {
    const fetch = __classPrivateFieldGet(this, _WirefanClient_fetch, "f"); // called on its own, see the constructor
    if (!fetch || __classPrivateFieldGet(this, _WirefanClient_question, "f"))
        return;
    const abort = new AbortController();
    const question = {
        abort,
        timer: setTimeout(() => __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_dropQuestion).call(this), __classPrivateFieldGet(this, _WirefanClient_handshakeTimeoutMs, "f")),
    };
    __classPrivateFieldSet(this, _WirefanClient_question, question, "f");
    let status = 0;
    let body = "";
    try {
        const res = await fetch(__classPrivateFieldGet(this, _WirefanClient_url, "f").replace(/^ws/, "http"), {
            signal: abort.signal,
            cache: "no-store",
        });
        body = (await res.text()).trim();
        status = res.status;
    }
    catch {
        // No answer. That says nothing about the key.
    }
    // Dropped: the client connected or closed meanwhile, or time ran out.
    if (__classPrivateFieldGet(this, _WirefanClient_question, "f") !== question)
        return;
    __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_dropQuestion).call(this);
    if (status === 0)
        return; // and the last hint still stands
    // The body has to match, because a login proxy in front of the server
    // answers 401 as well, and that one can pass.
    if (status === 401 && body === "invalid key") {
        __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_end).call(this, "auth-failed", new ConnectionClosedError("the server refused the API key: it is unknown or revoked"));
        return;
    }
    if (status === 429)
        __classPrivateFieldSet(this, _WirefanClient_hint, "ip-cap", "f");
    else if (status === 503 && body === "draining")
        __classPrivateFieldSet(this, _WirefanClient_hint, "draining", "f");
    else
        __classPrivateFieldSet(this, _WirefanClient_hint, undefined, "f");
}, _WirefanClient_dropQuestion = function _WirefanClient_dropQuestion() {
    const question = __classPrivateFieldGet(this, _WirefanClient_question, "f");
    if (!question)
        return;
    __classPrivateFieldSet(this, _WirefanClient_question, null, "f");
    clearTimeout(question.timer);
    question.abort.abort();
}, _WirefanClient_backoffDelay = function _WirefanClient_backoffDelay(attempt) {
    const r = __classPrivateFieldGet(this, _WirefanClient_reconnect, "f") === false ? DEFAULT_RECONNECT : __classPrivateFieldGet(this, _WirefanClient_reconnect, "f");
    const base = Math.min(r.maxDelayMs, r.initialDelayMs * Math.pow(r.multiplier, attempt - 1));
    const jittered = Math.round(base * (1 + r.jitter * (2 * __classPrivateFieldGet(this, _WirefanClient_random, "f").call(this) - 1)));
    return Math.max(0, jittered);
}, _WirefanClient_cancelRetry = function _WirefanClient_cancelRetry(rec) {
    if (rec.retryTimer !== null) {
        clearTimeout(rec.retryTimer);
        rec.retryTimer = null;
    }
}, _WirefanClient_resubscribeAll = 
/**
 * After a reconnect, restore every channel the caller had. Tokens for
 * private-/presence- channels are re-fetched: the old ones were bound to
 * the previous socket_id and are single-use besides.
 */
async function _WirefanClient_resubscribeAll() {
    const epoch = __classPrivateFieldGet(this, _WirefanClient_epoch, "f");
    // Every channel starts its attempt now. Taking them one at a time would
    // let a single slow authorize() keep every channel behind it off the
    // wire. The server sizes its per-connection subscribe burst to a full
    // channel set (docs/PROTOCOL.md section 9), and a refusal past it is
    // retried like any other transient failure. A drop mid-restore fails
    // each attempt with ConnectionClosedError, and the next connection's own
    // pass takes over.
    const outcomes = await Promise.all([...__classPrivateFieldGet(this, _WirefanClient_channels, "f")].map(async ([channel, rec]) => (await __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_resubscribe).call(this, channel, rec, epoch, 0)) ? channel : null));
    const restored = outcomes.filter((c) => c !== null);
    if (__classPrivateFieldGet(this, _WirefanClient_epoch, "f") === epoch && __classPrivateFieldGet(this, _WirefanClient_state, "f") === "connected" && restored.length > 0) {
        __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_emit).call(this, "resubscribed", { channels: restored });
    }
}, _WirefanClient_resubscribe = 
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
async function _WirefanClient_resubscribe(channel, rec, epoch, retries) {
    try {
        await __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_ensureSubscribed).call(this, channel, rec);
        return __classPrivateFieldGet(this, _WirefanClient_channels, "f").get(channel) === rec;
    }
    catch (e) {
        if (e instanceof ConnectionClosedError)
            return false;
        const err = e instanceof Error ? e : new Error(`resubscribe ${channel} failed: ${String(e)}`);
        __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_emit).call(this, "error", err);
        if (isDefinitiveRefusal(err))
            return false;
        if (__classPrivateFieldGet(this, _WirefanClient_channels, "f").get(channel) !== rec)
            return false; // unsubscribed meanwhile
        if (__classPrivateFieldGet(this, _WirefanClient_epoch, "f") === epoch && __classPrivateFieldGet(this, _WirefanClient_state, "f") === "connected") {
            __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_scheduleResubscribe).call(this, channel, rec, epoch, retries + 1);
        }
        return false;
    }
}, _WirefanClient_scheduleResubscribe = function _WirefanClient_scheduleResubscribe(channel, rec, epoch, retries) {
    __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_cancelRetry).call(this, rec);
    rec.retryTimer = setTimeout(() => {
        rec.retryTimer = null;
        if (__classPrivateFieldGet(this, _WirefanClient_epoch, "f") !== epoch || __classPrivateFieldGet(this, _WirefanClient_state, "f") !== "connected")
            return;
        if (__classPrivateFieldGet(this, _WirefanClient_channels, "f").get(channel) !== rec)
            return;
        void __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_resubscribe).call(this, channel, rec, epoch, retries).then((ok) => {
            if (ok && __classPrivateFieldGet(this, _WirefanClient_epoch, "f") === epoch && __classPrivateFieldGet(this, _WirefanClient_state, "f") === "connected") {
                __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_emit).call(this, "resubscribed", { channels: [channel] });
            }
        });
    }, __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_backoffDelay).call(this, retries));
}, _WirefanClient_sendPublish = function _WirefanClient_sendPublish(frame) {
    if (__classPrivateFieldGet(this, _WirefanClient_state, "f") !== "connected" || !__classPrivateFieldGet(this, _WirefanClient_ws, "f") || __classPrivateFieldGet(this, _WirefanClient_ws, "f").readyState !== WS_OPEN) {
        throw new ConnectionClosedError(`cannot publish while ${__classPrivateFieldGet(this, _WirefanClient_state, "f")}`);
    }
    checkChannelLength("publish", frame.channel);
    __classPrivateFieldGet(this, _WirefanClient_ws, "f").send(JSON.stringify(frame));
}, _WirefanClient_takePublish = function _WirefanClient_takePublish(ref) {
    if (ref === undefined)
        return undefined;
    const call = __classPrivateFieldGet(this, _WirefanClient_publishes, "f").get(ref);
    if (call) {
        __classPrivateFieldGet(this, _WirefanClient_publishes, "f").delete(ref);
        clearTimeout(call.timer);
    }
    return call;
}, _WirefanClient_ensureSubscribed = function _WirefanClient_ensureSubscribed(channel, rec) {
    if (rec.confirmed)
        return Promise.resolve();
    if (!rec.inflight) {
        const attempt = __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_sendSubscribe).call(this, channel, rec).finally(() => {
            // Only clear our own attempt: #onDrop may already have nulled the
            // slot and a post-reconnect resubscribe may have installed a new one.
            const cur = __classPrivateFieldGet(this, _WirefanClient_channels, "f").get(channel);
            if (cur && cur.inflight === attempt)
                cur.inflight = null;
        });
        rec.inflight = attempt;
    }
    return rec.inflight;
}, _WirefanClient_sendSubscribe = async function _WirefanClient_sendSubscribe(channel, rec) {
    const frame = {
        type: "subscribe",
        channel,
    };
    if (needsToken(channel)) {
        const socketId = __classPrivateFieldGet(this, _WirefanClient_socketId, "f");
        if (!socketId)
            throw new ConnectionClosedError("not connected");
        const epoch = __classPrivateFieldGet(this, _WirefanClient_epoch, "f");
        // Re-fetched every time: tokens are single-use and socket-bound.
        frame.token = await __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_authorizeBounded).call(this, { socketId, channel }, epoch);
        // The authorize() round trip can span a drop, or a drop AND a
        // reconnect. Checking #state alone is not enough (after a reconnect
        // the state is "connected" again on a different socket), so require
        // the same connection epoch, or the token targets a dead socket_id.
        if (__classPrivateFieldGet(this, _WirefanClient_state, "f") !== "connected" || __classPrivateFieldGet(this, _WirefanClient_epoch, "f") !== epoch) {
            throw new ConnectionClosedError("connection dropped while authorizing");
        }
    }
    await __classPrivateFieldGet(this, _WirefanClient_instances, "m", _WirefanClient_sendOp).call(this, "subscribe", channel, frame, rec);
}, _WirefanClient_authorizeBounded = function _WirefanClient_authorizeBounded(ctx, epoch) {
    return new Promise((resolve, reject) => {
        const settle = () => {
            clearTimeout(timer);
            __classPrivateFieldGet(this, _WirefanClient_authorizing, "f").delete(stop);
        };
        const stop = (err) => {
            settle();
            reject(err);
        };
        const fail = (err) => {
            // A call that fails, or a deadline that expires, after the connection
            // changed says nothing about the current one: the drop is what ended
            // this attempt, just as when a stale call returns its token late
            // (#sendSubscribe).
            stop(__classPrivateFieldGet(this, _WirefanClient_state, "f") === "connected" && __classPrivateFieldGet(this, _WirefanClient_epoch, "f") === epoch
                ? err
                : new ConnectionClosedError("connection dropped while authorizing"));
        };
        const timer = setTimeout(() => {
            fail(new AuthorizeTimeoutError(ctx.channel, __classPrivateFieldGet(this, _WirefanClient_authorizeTimeoutMs, "f")));
        }, __classPrivateFieldGet(this, _WirefanClient_authorizeTimeoutMs, "f"));
        __classPrivateFieldGet(this, _WirefanClient_authorizing, "f").add(stop);
        // The async wrapper turns a synchronous throw into a rejection.
        (async () => __classPrivateFieldGet(this, _WirefanClient_authorize, "f").call(this, ctx))()
            .then(resolve, fail)
            .finally(settle);
    });
}, _WirefanClient_sendOp = function _WirefanClient_sendOp(kind, channel, frame, rec = null) {
    return new Promise((resolve, reject) => {
        const ws = __classPrivateFieldGet(this, _WirefanClient_ws, "f");
        if (!ws || ws.readyState !== WS_OPEN) {
            reject(new ConnectionClosedError("not connected"));
            return;
        }
        const op = {
            kind,
            channel,
            rec,
            resolve,
            reject,
            timer: setTimeout(() => {
                const idx = __classPrivateFieldGet(this, _WirefanClient_pending, "f").indexOf(op);
                if (idx !== -1)
                    __classPrivateFieldGet(this, _WirefanClient_pending, "f").splice(idx, 1);
                reject(new AckTimeoutError(kind, channel, __classPrivateFieldGet(this, _WirefanClient_ackTimeoutMs, "f")));
            }, __classPrivateFieldGet(this, _WirefanClient_ackTimeoutMs, "f")),
        };
        __classPrivateFieldGet(this, _WirefanClient_pending, "f").push(op);
        try {
            ws.send(JSON.stringify(frame));
        }
        catch (e) {
            const idx = __classPrivateFieldGet(this, _WirefanClient_pending, "f").indexOf(op);
            if (idx !== -1)
                __classPrivateFieldGet(this, _WirefanClient_pending, "f").splice(idx, 1);
            clearTimeout(op.timer);
            reject(e instanceof Error ? e : new ConnectionClosedError("send failed"));
        }
    });
};
