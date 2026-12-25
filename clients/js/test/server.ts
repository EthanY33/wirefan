// The real wirefan binary, run for the end-to-end suites. Every TestServer has
// its own ports, state directory and key database, because vitest runs test
// files side by side.

import { type ChildProcess, spawn } from "node:child_process";
import { once } from "node:events";
import { existsSync, mkdtempSync, rmSync } from "node:fs";
import { type AddressInfo, createServer } from "node:net";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const repoRoot = resolve(here, "..", "..", "..");
const ADMIN_TOKEN = "itest-admin-token";

function findBinary(): string | null {
  const fromEnv = process.env.WIREFAN_BIN;
  if (fromEnv) {
    // npm runs the tests in clients/js, so a path from the repo root is wrong here.
    if (!existsSync(fromEnv)) throw new Error(`WIREFAN_BIN: ${resolve(fromEnv)} does not exist`);
    return fromEnv;
  }
  for (const name of ["wirefan.exe", "wirefan"]) {
    const p = join(repoRoot, name);
    if (existsSync(p)) return p;
  }
  return null;
}

/** WIREFAN_BIN, or a binary built at the repo root; null when there is neither. */
export const binary = findBinary();

/** Two free ports. Both are held open at once, so they cannot be the same one. */
async function freePorts(): Promise<[number, number]> {
  const probes = [createServer(), createServer()];
  const ports: number[] = [];
  for (const probe of probes) {
    probe.listen(0, "127.0.0.1");
    await once(probe, "listening");
    ports.push((probe.address() as AddressInfo).port);
  }
  for (const probe of probes) {
    probe.close();
    await once(probe, "close");
  }
  return ports as [number, number];
}

export class TestServer {
  readonly #env: Record<string, string>;
  readonly #flags: string[];
  #port = 0;
  #adminPort = 0;
  #stateDir = "";
  #proc: ChildProcess | null = null;
  #log = "";

  /** `env` adds to the server's environment, for example WIREFAN_IP_CAP, and `flags` to its command line. */
  constructor(env: Record<string, string> = {}, flags: string[] = []) {
    this.#env = env;
    this.#flags = flags;
  }

  /** The public listener: the demo page, /v1/connect and /v1/auth/sign. */
  get url(): string {
    return `http://127.0.0.1:${this.#port}`;
  }

  get #adminUrl(): string {
    return `http://127.0.0.1:${this.#adminPort}`;
  }

  /**
   * Start the server and wait until it answers. After stop() it comes back on
   * the same ports with the same keys.
   */
  async start(): Promise<void> {
    if (!this.#stateDir) {
      [this.#port, this.#adminPort] = await freePorts();
      this.#stateDir = mkdtempSync(join(tmpdir(), "wirefan-itest-"));
    }
    const proc = spawn(
      binary!,
      [
        `--listen=127.0.0.1:${this.#port}`,
        `--admin-addr=127.0.0.1:${this.#adminPort}`,
        "--allowed-origins=*",
        "--dev",
        // sqlite store: minted keys must survive a restart.
        "--store=sqlite",
        `--db-path=${join(this.#stateDir, "itest.db")}`,
        ...this.#flags,
      ],
      {
        env: {
          ...process.env,
          ...this.#env,
          WIREFAN_ADMIN_TOKEN: ADMIN_TOKEN,
          WIREFAN_STATE_DIR: this.#stateDir,
        },
        stdio: ["ignore", "pipe", "pipe"],
      },
    );
    proc.stdout.on("data", (d: Buffer) => (this.#log += d.toString()));
    proc.stderr.on("data", (d: Buffer) => (this.#log += d.toString()));
    this.#proc = proc;
    await this.#waitForHealth(proc);
  }

  // Creating the database can take over 10 s on a busy disk, so the limit is
  // there to catch a hang, not a slow start.
  async #waitForHealth(proc: ChildProcess, ms = 30_000): Promise<void> {
    const start = Date.now();
    for (;;) {
      try {
        // The two listeners come up independently, so wait for both.
        const [health, metrics] = await Promise.all([
          fetch(`${this.url}/v1/health`),
          fetch(`${this.#adminUrl}/metrics`),
        ]);
        if (health.ok && metrics.ok) return;
      } catch {
        // not up yet
      }
      if (proc.exitCode !== null) {
        throw new Error(`server exited early (code ${proc.exitCode}):\n${this.#log}`);
      }
      if (Date.now() - start > ms) {
        throw new Error(`server did not become healthy in ${ms}ms:\n${this.#log}`);
      }
      await new Promise((r) => setTimeout(r, 100));
    }
  }

  /** Stop the server and wait until its process is gone. */
  async stop(): Promise<void> {
    const proc = this.#proc;
    this.#proc = null;
    if (!proc || proc.exitCode !== null || proc.signalCode !== null) return;
    const exited = once(proc, "exit");
    proc.kill();
    // A shutdown takes a few seconds at most. Never leave a stuck one behind.
    const timer = setTimeout(() => proc.kill("SIGKILL"), 20_000);
    await exited;
    clearTimeout(timer);
  }

  /** Stop the server for good and delete its state directory. */
  async remove(): Promise<void> {
    await this.stop();
    if (!this.#stateDir) return;
    // Windows can hold on to the database for a moment after the process ends.
    rmSync(this.#stateDir, { recursive: true, force: true, maxRetries: 10, retryDelay: 100 });
  }

  /** `scopes` limits what the key may do. Without it the key has full access. */
  async createKey(name: string, scopes?: object): Promise<{ id: string; secret: string }> {
    const res = await this.#admin("POST", "/v1/keys", { name, scopes });
    return (await res.json()) as { id: string; secret: string };
  }

  async revokeKey(id: string): Promise<void> {
    await this.#admin("DELETE", `/v1/keys/${id}`);
  }

  async #admin(method: string, path: string, body?: object): Promise<Response> {
    const res = await fetch(`${this.#adminUrl}${path}`, {
      method,
      headers: {
        Authorization: `Bearer ${ADMIN_TOKEN}`,
        "Content-Type": "application/json",
      },
      ...(body ? { body: JSON.stringify(body) } : {}),
    });
    if (!res.ok) throw new Error(`${method} ${path} failed: ${res.status} ${await res.text()}`);
    return res;
  }
}
