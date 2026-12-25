// The browser's half of private channels, run exactly as the READMEs show it.
// People copy that code, so the tests must not work on a version of their own.

import { readFileSync } from "node:fs";
import { runInThisContext } from "node:vm";
import { vi } from "vitest";
import type { AuthorizeFn, WirefanClientOptions } from "../src/index.js";

/** The READMEs that show an `authorize` callback, as paths from the repo root. */
export const readmes = ["README.md", "clients/js/README.md"];

/** The `authorize` callback in one of them. */
export function readmeAuthorize(path: string): AuthorizeFn {
  const readme = readFileSync(new URL(`../../../${path}`, import.meta.url), "utf8");
  for (const [, options] of readme.matchAll(/new WirefanClient\((\{[^]*?^\})\);/gm)) {
    const { authorize } = runInThisContext(`(${options})`, path) as Partial<WirefanClientOptions>;
    if (authorize) return authorize;
  }
  throw new Error(`${path} shows no authorize callback`);
}

/**
 * Put the test on a page of an app that has this route: fetch("/wirefan/token")
 * reaches it, and any other URL goes where it went before. Undo it with
 * vi.unstubAllGlobals().
 */
export function serveTokenRoute(route: (request: Request) => Promise<Response>): void {
  const network = globalThis.fetch;
  vi.stubGlobal("fetch", (input: string | URL, init?: RequestInit) =>
    input === "/wirefan/token"
      ? route(new Request(new URL(input, "http://app.test"), init))
      : network(input, init),
  );
}
