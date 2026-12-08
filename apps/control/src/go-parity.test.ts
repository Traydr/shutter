import { randomUUID } from "node:crypto";
import { readFile, writeFile } from "node:fs/promises";
import type { AddressInfo } from "node:net";
import { fileURLToPath } from "node:url";
import { serve } from "@hono/node-server";
import { CONTROL_HTTP_ROUTES } from "@shutter/protocol";
import { Pool } from "pg";
import { afterAll, beforeAll, expect, it, vi } from "vitest";
import { createControlApp } from "./app.js";
import { createServerEnv, env } from "./env/server.js";
import type { WakeRequest } from "./executor-dispatch.js";
import {
  type CaptureSpec,
  EVERY_STEP_CAPTURES,
  IGNORED_RESPONSE_HEADERS,
  type RecordedStep,
  SCENARIO_HOST,
  ScenarioRecorder,
} from "./go-parity-recorder.js";
import {
  BARE_ENVIRONMENT,
  DATABASE_PLACEHOLDER,
  FULL_ENVIRONMENT,
  recordScenario,
  STARTS_AT,
} from "./go-parity-scenario.js";
import type { ControlLogger } from "./logging.js";
import { applyMigrations } from "./postgres-test.js";
import { buildControlRuntime } from "./runtime.js";

/*
 * The recorded HTTP scenario the Go Control replays (apps/go/internal/parity).
 *
 * This test runs the real Control (the same `buildControlRuntime` and
 * `createControlApp` the service boots with, behind the same HTTP server, over
 * real Postgres) through a few hundred requests and writes down every answer:
 * status, headers, and body bytes. The Go implementation is built from the
 * `config` below and must answer each request the same way, so the file is the
 * end-to-end statement of what "the same service" means.
 *
 * It fails when the checked-in file is stale. Regenerate it with:
 *
 *   UPDATE_EXECUTOR_PORT_FIXTURES=1 pnpm test:node
 *
 * The requests themselves are scripted in go-parity-scenario.ts.
 */

const FIXTURE = fileURLToPath(
  new URL("../../go/internal/parity/testdata/scenario.json", import.meta.url),
);

// The wall clock's day, read before the clock is pinned. No recorded answer may carry it.
const WALL_DAY = new Date().toISOString().slice(0, 10);

interface Scenario {
  format: 1;
  config: {
    startsAt: string;
    host: string;
    ignoredResponseHeaders: readonly string[];
    databaseVariable: "DATABASE_URL";
    databasePlaceholder: string;
    captures: readonly CaptureSpec[];
    apps: {
      full: { environment: Readonly<Record<string, string>> };
      bare: { environment: Readonly<Record<string, string>> };
    };
    stubs: typeof STUBS;
  };
  steps: readonly RecordedStep[];
}

/**
 * What stands in for the services Control would otherwise call, written into
 * the file so the Go harness is built the same way. The Media Store and
 * imgproxy need no stub: the environment points them at a closed loopback port.
 */
const STUBS = {
  executorWake: 'every wake is answered 200 {"result":"idle"} without a network call',
  outboundHttp: "every request to Cloudflare or the Edge fails to connect",
  recovery: "not started: no sweep and no retry timer runs during the scenario",
  clock: "one clock, set to each step's `at` before the step is sent",
} as const;

const NOOP_LOGGER: ControlLogger = { emit() {}, async shutdown() {} };

/** The Executor is never reached: every wake is answered as an idle invocation. */
const idleWake: WakeRequest = async () => ({
  status: 200,
  body: JSON.stringify({ result: "idle" }),
});

/** Cloudflare and the Edge are never reached: every outbound request fails to connect. */
const refusedFetch: typeof globalThis.fetch = async () => {
  throw new TypeError("fetch failed");
};

interface RunningApp {
  port: number;
  close(): Promise<void>;
}

async function startApp(environment: NodeJS.ProcessEnv): Promise<RunningApp> {
  const runtime = buildControlRuntime(createServerEnv(environment), {
    logger: NOOP_LOGGER,
    fetch: refusedFetch,
    wakeRequest: idleWake,
    now: () => new Date(),
  });
  const app = createControlApp(runtime.config);
  const server = serve({ fetch: app.fetch, port: 0, hostname: "127.0.0.1" });
  await new Promise<void>((resolve) => {
    server.once("listening", () => {
      resolve();
    });
  });
  // SAFETY: the server listens on a TCP port, so `address()` is an AddressInfo, not a pipe name.
  const { port } = server.address() as AddressInfo;

  return {
    port,
    async close() {
      await new Promise<void>((resolve, reject) => {
        server.close((error) => {
          if (error === undefined) resolve();
          else reject(error);
        });
      });
      await runtime.close();
    },
  };
}

async function createDatabase(): Promise<string> {
  const adminUrl = env.TEST_POSTGRES_URL;
  if (adminUrl === undefined) throw new Error("TEST_POSTGRES_URL is not configured");

  const database = `shutter_parity_${randomUUID().replaceAll("-", "")}`;
  const admin = new Pool({ connectionString: adminUrl, max: 1 });
  try {
    await admin.query(`create database ${database}`);
  } finally {
    await admin.end();
  }

  const databaseUrl = new URL(adminUrl);
  databaseUrl.pathname = `/${database}`;
  const pool = new Pool({ connectionString: databaseUrl.toString(), max: 1 });
  try {
    await applyMigrations(pool);
  } finally {
    await pool.end();
  }

  return databaseUrl.toString();
}

let scenario: Scenario | undefined;
let leaked: readonly string[] = [];
const running: RunningApp[] = [];

beforeAll(async () => {
  const databaseUrl = await createDatabase();
  const poolQueries = vi.spyOn(Pool.prototype, "query");

  vi.useFakeTimers({ toFake: ["Date"], now: new Date(STARTS_AT) });

  const full = await startApp({ ...FULL_ENVIRONMENT, DATABASE_URL: databaseUrl });
  running.push(full);
  const bare = await startApp(BARE_ENVIRONMENT);
  running.push(bare);

  const recorder = new ScenarioRecorder({
    ports: new Map([
      ["full", full.port],
      ["bare", bare.port],
    ]),
    startsAt: new Date(STARTS_AT),
    setTime: (at) => {
      vi.setSystemTime(at);
    },
    // A request may leave one write behind (an API token's last use). Every
    // statement goes through the pool, so waiting for the pool's own promises
    // is waiting for exactly that write.
    settle: async () => {
      await Promise.allSettled(poolQueries.mock.results.map((result) => result.value));
      poolQueries.mockClear();
    },
  });

  scenario = {
    format: 1,
    config: {
      startsAt: STARTS_AT,
      host: SCENARIO_HOST,
      ignoredResponseHeaders: IGNORED_RESPONSE_HEADERS,
      databaseVariable: "DATABASE_URL",
      databasePlaceholder: DATABASE_PLACEHOLDER,
      captures: EVERY_STEP_CAPTURES,
      apps: {
        full: { environment: FULL_ENVIRONMENT },
        bare: { environment: BARE_ENVIRONMENT },
      },
      stubs: STUBS,
    },
    steps: await recordScenario(recorder),
  };
  leaked = recorder.leakedInto(JSON.stringify(scenario));
}, 120_000);

afterAll(async () => {
  vi.useRealTimers();
  vi.restoreAllMocks();
  for (const app of running) await app.close();
});

it("keeps the Go Control's parity scenario current", async () => {
  if (scenario === undefined) throw new Error("the scenario was not recorded");

  const expected = `${JSON.stringify(scenario, null, 2)}\n`;
  // Every instant in an answer comes from the scenario clock, never from the machine's.
  expect(expected.split("\n").filter((line) => line.includes(WALL_DAY))).toEqual([]);
  expect(leaked).toEqual([]);
  if (process.env.UPDATE_EXECUTOR_PORT_FIXTURES === "1") await writeFile(FIXTURE, expected);

  expect(await readFile(FIXTURE, "utf8")).toBe(expected);
});

it("sends a request to every route Control serves", () => {
  if (scenario === undefined) throw new Error("the scenario was not recorded");

  // A route added to the protocol's table without a step here would reach the
  // Go Control with no recorded answer to hold it to.
  const targets = scenario.steps.map((step) => step.request.target.split("?")[0] ?? "");
  const unvisited = Object.values(CONTROL_HTTP_ROUTES).filter((route) => {
    const pattern = new RegExp(`^${route.replaceAll(/:[A-Za-z]+/gu, "[^/]+")}$`, "u");

    return !targets.some((target) => pattern.test(target));
  });

  expect(unvisited).toEqual([]);
});
