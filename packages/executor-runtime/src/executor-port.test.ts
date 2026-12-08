import { readFile, writeFile } from "node:fs/promises";
import { fileURLToPath } from "node:url";
import { buildExecutorPortFixtures } from "@shutter/testkit";
import { expect, it } from "vitest";

const FIXTURES = fileURLToPath(
  new URL(
    "../../../apps/executor-go/internal/protocol/testdata/executor-port.json",
    import.meta.url,
  ),
);

/**
 * The Go Executors' protocol tests read this file. It is generated from the
 * TypeScript protocol, so a protocol change that reaches an Executor shows up
 * here first. Regenerate it with:
 *
 *   UPDATE_EXECUTOR_PORT_FIXTURES=1 pnpm test:node
 */
it("keeps the Go Executors' protocol fixtures current", async () => {
  const expected = `${JSON.stringify(await buildExecutorPortFixtures(), null, 2)}\n`;
  if (process.env.UPDATE_EXECUTOR_PORT_FIXTURES === "1") await writeFile(FIXTURES, expected);

  expect(await readFile(FIXTURES, "utf8")).toBe(expected);
});
