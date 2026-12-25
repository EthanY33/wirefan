// How the end-to-end suites find the server binary they test.

import { resolve } from "node:path";
import { expect, it, vi } from "vitest";

it("fails when WIREFAN_BIN names a file that does not exist", async () => {
  // Taking another build, or skipping, would pass without testing what was asked for.
  vi.stubEnv("WIREFAN_BIN", "bin/not-built");
  await expect(import("./server.js")).rejects.toThrow(
    `WIREFAN_BIN: ${resolve("bin/not-built")} does not exist`,
  );
});
