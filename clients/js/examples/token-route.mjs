// The app server's half of private- and presence- channels: a route that
// decides who may join one, and gets a token from wirefan for those who may.
//
// Copy this file into your app server. It needs the key secret, so nothing
// that a browser loads may import it.

/**
 * @param {object} options
 * @param {string} options.url wirefan's address, such as "https://relay.example.com"
 * @param {string} options.keyId the `id` of an API key; the browser can connect with another one
 * @param {string} options.keySecret the `secret` that came with it
 * @param {(request: Request, channel: string) => boolean | Promise<boolean>} options.canJoin
 *   May the user who sent this request read this channel and publish on it?
 *   Tell who it is from the cookies or headers, since the body is used up.
 *   Only `true` means yes.
 * @returns {(request: Request) => Promise<Response>}
 */
export function tokenRoute({ url, keyId, keySecret, canJoin }) {
  // There is no default: a forgotten check must not let everybody in.
  if (typeof canJoin !== "function") throw new TypeError("canJoin has to be a function");

  return async (request) => {
    const { socketId, channel } = (await request.json().catch(() => null)) ?? {};
    if (typeof socketId !== "string" || typeof channel !== "string") {
      return new Response("bad request", { status: 400 });
    }
    if ((await canJoin(request, channel)) !== true) {
      return new Response("forbidden", { status: 403 });
    }

    // Do not log the error or pass it on: when the key id ends in a line break,
    // for example, Node quotes the whole Authorization header in it.
    const res = await fetch(new URL("/v1/auth/sign", url), {
      method: "POST",
      headers: {
        Authorization: `Bearer ${keyId}:${keySecret}`,
        "Content-Type": "application/json",
      },
      body: JSON.stringify({ socket_id: socketId, channel }),
    }).catch(() => null);
    if (res?.status !== 200) {
      return new Response(`no token from wirefan (${res?.status ?? "no answer"})`, { status: 502 });
    }
    const { token } = await res.json();
    return Response.json({ token }, { headers: { "Cache-Control": "no-store" } });
  };
}
