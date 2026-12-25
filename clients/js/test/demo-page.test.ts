// The demo page (web/) in a real Chrome, against the real server.
//
// The page is embedded in the binary, so build that first. From the repo root:
//   go build ./cmd/wirefan
//   WIREFAN_BROWSER_TEST=1 npm --prefix clients/js test -- test/demo-page.test.ts
// Without the variable the suite is skipped, because it needs Chrome. CI sets it.
//
// A failed scenario leaves a trace of each visitor in clients/js/test-results.
// Open one from clients/js with: npx playwright-core show-trace <file>
// If this starts failing with no change to the page, Chrome has probably moved
// past the pinned playwright-core. Update that first.

import { rmSync } from "node:fs";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import type { Browser, BrowserContext, Page } from "playwright-core";
import { afterAll, afterEach, beforeAll, describe, expect, it } from "vitest";
import { TestServer, binary } from "./server.js";

const enabled = process.env.WIREFAN_BROWSER_TEST === "1" && binary !== null;
const traceDir = fileURLToPath(new URL("../test-results", import.meta.url));

// How long the page gets to reach a state. This only bounds a failure, since a
// wait ends as soon as the state is there. The page can wait 19 s between two
// reconnect attempts, so it has to be well above that.
const PATIENCE_MS = 45_000;

interface Visitor {
  context: BrowserContext;
  /** Uncaught errors on the page. Any of them fails the scenario. */
  errors: string[];
}

describe.skipIf(!enabled)("demo page in Chrome", { timeout: 180_000 }, () => {
  const server = new TestServer();
  let browser: Browser | undefined;
  let key = "";
  let visitors: Visitor[] = [];

  beforeAll(async () => {
    rmSync(traceDir, { recursive: true, force: true });
    await server.start();
    key = (await server.createKey("demo page")).id;
    // Imported here so that a run that skips this suite does not load it.
    const { chromium } = await import("playwright-core");
    browser = await chromium.launch({ channel: "chrome" });
  }, 120_000);

  afterAll(async () => {
    await browser?.close();
    await server.remove();
  }, 120_000);

  afterEach(async ({ task }) => {
    const leaving = visitors;
    visitors = [];
    const failed = task.result?.state === "fail" || leaving.some((v) => v.errors.length > 0);
    const name = task.name.replace(/\W+/g, "-");
    for (const [i, { context }] of leaving.entries()) {
      const path = join(traceDir, `${name}-visitor-${i + 1}.zip`);
      await context.tracing.stop(failed ? { path } : {});
      await context.close();
    }
    expect(leaving.flatMap((v) => v.errors), "uncaught errors on the page").toEqual([]);
  }, 60_000);

  /**
   * Open the page as a new visitor. Each one has a browser profile of its own,
   * so nothing can pass between two of them except through the server. With an
   * `answer`, that is what the page hears when it asks why it is refused.
   */
  async function visit(
    keyId = key,
    to = server,
    answer?: { status: number; body: string },
  ): Promise<Page> {
    const context = await browser!.newContext();
    const errors: string[] = [];
    visitors.push({ context, errors });
    await context.tracing.start({ screenshots: true, snapshots: true });
    // The page loads its fonts from Google. The test must not need the internet.
    await context.route((url) => url.hostname !== "127.0.0.1", (route) => route.abort());
    if (answer) {
      // Only the plain GET. A route does not see WebSockets.
      await context.route((url) => url.pathname === "/v1/connect", (route) => route.fulfill(answer));
    }
    const page = await context.newPage();
    page.on("pageerror", (err) => errors.push(err.stack ?? err.message));
    await page.goto(`${to.url}/?key=${keyId}`);
    return page;
  }

  /** Wait until a visitor can see the text, or fail with what was there instead. */
  async function shows(page: Page, selector: string, text: string): Promise<void> {
    const target = page.locator(selector);
    try {
      // One wait inside the browser. Asking again and again from here would
      // put a snapshot of the page into the trace each time.
      await target.filter({ hasText: text }).waitFor({ timeout: PATIENCE_MS });
    } catch (err) {
      expect(await target.textContent()).toContain(text);
      throw err;
    }
  }

  async function isLive(page: Page): Promise<void> {
    await shows(page, "#statusText", "Live");
    expect(await page.locator("#status").getAttribute("data-state")).toBe("live");
    expect(await page.locator("#btnPulse").isEnabled()).toBe(true);
  }

  it("connects", async () => {
    await isLive(await visit());
  });

  it("shows a visitor's pulse to another visitor", async () => {
    const one = await visit();
    const two = await visit();
    await isLive(one);
    await isLive(two);
    const socketId = await one.locator("#kvSocket").textContent();
    await one.locator("#btnPulse").click();
    await shows(two, "#feed", `Pulse from ·${socketId!.slice(-4)}`);
  });

  it("sends 4 of 10 pulses clicked at once and says why", async () => {
    const page = await visit();
    await isLive(page);
    const after = await page.evaluate(() => {
      // The page times its publishes with performance.now(). Holding that
      // still puts all ten clicks in one instant, however slow this machine is.
      const now = performance.now();
      performance.now = () => now;
      const button = document.querySelector<HTMLButtonElement>("#btnPulse")!;
      for (let i = 0; i < 10; i++) button.click();
      // Read before anything else runs, because the notice clears itself.
      return {
        published: document.querySelectorAll("#frames li[data-kind=publish]").length,
        notice: document.querySelector("#notice")!.textContent,
      };
    });
    expect(after.published).toBe(4);
    expect(after.notice).toContain("Pulses are capped at 4 a second");
  });

  it("says so when the link's key is revoked", async () => {
    const { id } = await server.createKey("revoked");
    await server.revokeKey(id);
    const page = await visit(id);
    await shows(page, "#statusText", "Key rejected");
    await shows(page, "#overlayTitle", "This demo link's key is no longer valid");
  });

  it("keeps the status in the header off the name on a narrow phone", async () => {
    const page = await visit("nope");
    await page.setViewportSize({ width: 320, height: 640 });
    // The longest label there is, and Reconnecting has as many letters.
    await shows(page, "#statusText", "Key rejected");
    const free = await page.evaluate(() => {
      const box = (selector: string) => document.querySelector(selector)!.getBoundingClientRect();
      return box("#status").left - box(".brand-name").right;
    });
    expect(free).toBeGreaterThan(0);
  });

  it("gives the server's reason once when the key may not use the channel", async () => {
    const { id } = await server.createKey("other channels", { channel_prefixes: ["other-"] });
    const page = await visit(id);
    await shows(page, "#overlayTitle", "Could not join #demo");
    expect(await page.locator("#overlayBody").textContent()).toBe(
      "FORBIDDEN_SCOPE: this API key may not use this channel",
    );
  });

  it("names a restart when the server says that it is shutting down", async () => {
    // The key makes its dials fail, as they do on a server that shuts down. A
    // page cannot see why, so it goes by the answer alone.
    const page = await visit("nope", server, { status: 503, body: "draining\n" });
    await shows(page, "#overlayTitle", "The server is restarting");
  });

  it("says so when the key is revoked while the page is open", async () => {
    const { id } = await server.createKey("revoked while open");
    const page = await visit(id);
    await isLive(page);
    await server.revokeKey(id);
    await shows(page, "#statusText", "Key rejected");
    await shows(page, "#overlayTitle", "This demo link's key is no longer valid");
  });

  describe("with a second server that allows one connection per address", () => {
    const capped = new TestServer({ WIREFAN_IP_CAP: "1" });
    beforeAll(() => capped.start(), 120_000);
    afterAll(() => capped.remove(), 120_000);

    it("names the connection cap when that is what keeps it out", async () => {
      const { id } = await capped.createKey("capped");
      await isLive(await visit(id, capped));
      const second = await visit(id, capped);
      await shows(second, "#overlayTitle", "Too many connections from your network");
    });

    it("still names the connection cap after it has given up", async () => {
      const { id } = await capped.createKey("capped for good");
      await isLive(await visit(id, capped));
      const second = await visit(id, capped);
      // Its retries take about 50 s. Load it again with a clock that can be moved on.
      await second.clock.install();
      await second.reload();
      await shows(second, "#overlayTitle", "Too many connections from your network");
      await second.clock.runFor("03:00");
      await shows(second, "#statusText", "Offline");
      const text = (selector: string) => second.locator(selector).textContent();
      expect(await text("#eyebrowText")).toBe("Offline: too many connections");
      expect(await text("#overlayTitle")).toBe("Too many connections from your network");
      expect(await text("#overlayBody")).toContain("Close a few demo tabs");
      expect(await text("#hint")).toContain("takes no more connections from your network");
    });

    it("lets a page on another origin find out that its key is refused", async () => {
      const page = await visit();
      // The library with its own defaults, as an app would use it. This is a
      // string because vitest would rewrite the import in a function.
      const reason = await page.evaluate(`(async () => {
        const { WirefanClient } = await import("/wirefan-client.js");
        const client = new WirefanClient({
          url: "${capped.url}",
          key: "nope",
          reconnect: { maxAttempts: 8 },
        });
        const closed = new Promise((resolve) => client.on("closed", resolve));
        client.connect().catch(() => {});
        return (await closed).reason;
      })()`);
      expect(reason).toBe("auth-failed");
    });
  });

  // Last, because it takes the server away.
  it("comes back by itself after a server restart", async () => {
    const page = await visit();
    await isLive(page);
    await server.stop();
    await shows(page, "#overlayTitle", "Connection lost");
    // The page keeps trying for at least 36 s, and this takes a few seconds.
    await server.start();
    await isLive(page);
    await page.locator("#btnPulse").click();
    await shows(page, "#feed", "Your pulse came back");
  });
});
