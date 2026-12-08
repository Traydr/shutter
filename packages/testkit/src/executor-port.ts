import {
  EXECUTOR_WAKE_ROUTE,
  type ExecutorClaim,
  type JsonObject,
  type JsonValue,
  normalizeSourceOriginPathPrefix,
  type OperationalEvent,
  parseExecutorClaim,
  type SourceOriginRule,
  sanitizeOperationalEvent,
  sourceFingerprint,
  validateSourceLocator,
} from "@shutter/protocol";

/**
 * The vectors that pin the Go Executors (apps/executor-go) to this protocol.
 * Every expected value is computed here by the TypeScript implementation and
 * written to a JSON file the Go tests read, so the port cannot drift from it
 * unnoticed: `packages/executor-runtime/src/executor-port.test.ts` fails when
 * that file is stale.
 */
export interface ExecutorPortFixtures {
  wake: { route: string; replies: { processed: string; idle: string } };
  fingerprints: readonly FingerprintVector[];
  pathPrefixes: readonly (readonly [string, string])[];
  locators: readonly LocatorVector[];
  claims: readonly ClaimVector[];
  events: readonly EventVector[];
}

interface FingerprintVector {
  spaceId: string;
  sourceId: string;
  fingerprint: string;
}

/**
 * `port` says how the Go port answers: `same` as TypeScript, or `stricter`,
 * where TypeScript allows the locator and Go refuses it because it cannot be
 * sure to read it the way the WHATWG URL parser does.
 */
interface LocatorVector {
  locator: string;
  rules: readonly SourceOriginRule[];
  allowed: boolean;
  /** Origin, path, and query of the URL that is requested; `null` when refused. */
  target: string | null;
  port: "same" | "stricter";
}

interface ClaimVector {
  name: string;
  /** The claim response body, as text. */
  body: string;
  /** The parsed claim; `null` when the body must be refused. */
  claim: ExecutorClaim | null;
  /**
   * `stricter` claims hold an allowed origin the Go port cannot read. It still
   * accepts the claim, without that origin, so the origin allows nothing there.
   */
  port: "same" | "stricter";
}

interface EventVector {
  input: JsonObject;
  sanitized: OperationalEvent;
}

const RULES: readonly SourceOriginRule[] = [
  { origin: "https://uploads.example.com" },
  { origin: "https://media.example.com", pathPrefix: "/allowed" },
  { origin: "https://objects.example.test:8443", pathPrefix: "/bucket" },
  { origin: "https://192.0.2.7" },
];

const SAME_LOCATORS: readonly string[] = [
  "https://uploads.example.com/a.mp4",
  "HTTPS://UPLOADS.EXAMPLE.COM/a.mp4",
  "https://uploads.example.com:443/a.mp4",
  "https://uploads.example.com:0443/a.mp4",
  "https://uploads.example.com:8443/a.mp4",
  "https://uploads.example.com",
  "https://uploads.example.com/",
  "https://uploads.example.com/a?x=1&y=it's",
  "https://uploads.example.com/a?",
  "https://uploads.example.com/a#",
  "https://uploads.example.com/a#fragment",
  "https://uploads.example.com/a b/ü.mp4?q=ü z",
  'https://uploads.example.com/a"<>`{}^b',
  "https://uploads.example.com/a%2Fb/%41",
  "https://uploads.example.com//double//slash",
  " https://uploads.example.com/trimmed\n",
  "https://uploads.example.com/ta\tb",
  "https://media.example.com/allowed",
  "https://media.example.com/allowed/",
  "https://media.example.com/allowed/file.pdf",
  "https://media.example.com/allowedx/file.pdf",
  "https://media.example.com/other/file.pdf",
  "https://media.example.com/allowed/../secret.pdf",
  "https://media.example.com/allowed/%2e%2e/secret.pdf",
  "https://media.example.com/allowed/.%2E/secret.pdf",
  "https://media.example.com/allowed/./file.pdf",
  "https://media.example.com/allowed/sub/..",
  "https://media.example.com/other/../allowed/file.pdf",
  "https://media.example.com\\allowed\\file.pdf",
  "https://media.example.com/ALLOWED/file.pdf",
  "https://objects.example.test:8443/bucket/key",
  "https://objects.example.test/bucket/key",
  "https://objects.example.test:8443/bucket",
  "https://192.0.2.7/a.mp4",
  "https://192.0.2.8/a.mp4",
  "https://192.0.2.256/a.mp4",
  "https://192.0.2.7.example.com/a.mp4",
  "https://uploads.example.com./a.mp4",
  "http://uploads.example.com/a.mp4",
  "https://user:secret@uploads.example.com/a.mp4",
  "https://uploads.example.com.evil.test/a.mp4",
  "https://evil.test/https://uploads.example.com/a.mp4",
  "https://evil.test\\@uploads.example.com/a.mp4",
  "ftp://uploads.example.com/a.mp4",
  "//uploads.example.com/a.mp4",
  "not a url",
  "",
  `https://uploads.example.com/${"a".repeat(4096)}`,
];

/** Locators TypeScript allows that the Go port deliberately refuses. */
const STRICTER_LOCATORS: readonly (readonly [string, readonly SourceOriginRule[]])[] = [
  ["https://@uploads.example.com/a.mp4", RULES],
  ["https:uploads.example.com/a.mp4", RULES],
  ["https://uploads.example.com/a%zz", RULES],
  ["https://uploads.example.com/a|b", RULES],
  ["https://127.1/a.mp4", [{ origin: "https://127.0.0.1" }]],
  ["https://192.0.519/a.mp4", RULES],
  ["https://192.0.2.007/a.mp4", RULES],
  ["https://0xc0.0.2.7/a.mp4", RULES],
  ["https://192.0.2.7./a.mp4", RULES],
  ["https://3221225991/a.mp4", RULES],
  ["https://bücher.example/a.mp4", [{ origin: "https://xn--bcher-kva.example" }]],
];

const CLAIM = {
  spaceId: "example-private",
  sourceId: "sha256:fixture-source",
  kind: "video",
  locator: "https://uploads.example.com/a.mp4",
  outputKey: "masters/v1/example-private/fingerprint/video.webp",
  processingToken: "processing-token",
  executionCycle: 0,
  attemptNumber: 1,
  allowedSourceOrigins: [{ origin: "https://uploads.example.com" }],
};

function claimBody(changes: JsonObject, omitted: readonly string[] = []): string {
  const entries = Object.entries({ ...CLAIM, ...changes }).filter(
    ([field]) => !omitted.includes(field),
  );

  return JSON.stringify(Object.fromEntries(entries));
}

/** JSON.stringify never writes an exponent, so this body is spelled by hand. */
const EXPONENT_CLAIM_BODY = claimBody({ executionCycle: -1, attemptNumber: 100 }).replace(
  '"attemptNumber":100',
  '"attemptNumber":1e2',
);

const CLAIM_BODIES: readonly (readonly [string, string])[] = [
  ["a video claim", claimBody({})],
  ["a pdf claim", claimBody({ kind: "pdf" })],
  [
    "origins and path prefixes are normalized",
    claimBody({
      allowedSourceOrigins: [
        { origin: "HTTPS://Uploads.Example.com:443/" },
        { origin: "https://media.example.com", pathPrefix: "/allowed///" },
        { origin: "https://objects.example.test:8443", pathPrefix: "/" },
      ],
    }),
  ],
  ["integers may be negative or written with an exponent", EXPONENT_CLAIM_BODY],
  ["an unknown field", claimBody({ extra: true })],
  ["a field in the wrong case", claimBody({ SpaceId: "example-private" }, ["spaceId"])],
  ["a missing field", claimBody({}, ["processingToken"])],
  ["an empty string", claimBody({ spaceId: "" })],
  ["an unknown kind", claimBody({ kind: "image" })],
  ["a fractional integer", claimBody({ executionCycle: 1.5 })],
  ["an integer as a string", claimBody({ attemptNumber: "1" })],
  ["an integer beyond the safe range", claimBody({ attemptNumber: 9007199254740992 })],
  ["no allowed origins", claimBody({ allowedSourceOrigins: [] })],
  [
    "allowed origins that are not a list",
    claimBody({ allowedSourceOrigins: "https://uploads.example.com" }),
  ],
  [
    "duplicate origins after normalization",
    claimBody({
      allowedSourceOrigins: [
        { origin: "https://media.example.com", pathPrefix: "/allowed" },
        { origin: "https://media.example.com", pathPrefix: "/allowed/" },
      ],
    }),
  ],
  [
    "an origin with a path",
    claimBody({ allowedSourceOrigins: [{ origin: "https://uploads.example.com/files" }] }),
  ],
  [
    "an origin with a query",
    claimBody({ allowedSourceOrigins: [{ origin: "https://uploads.example.com/?a=1" }] }),
  ],
  [
    "an insecure origin",
    claimBody({ allowedSourceOrigins: [{ origin: "http://uploads.example.com" }] }),
  ],
  [
    "an origin with credentials",
    claimBody({ allowedSourceOrigins: [{ origin: "https://user@uploads.example.com" }] }),
  ],
  [
    "a path prefix without a leading slash",
    claimBody({
      allowedSourceOrigins: [{ origin: "https://uploads.example.com", pathPrefix: "files" }],
    }),
  ],
  [
    "a path prefix with a query",
    claimBody({
      allowedSourceOrigins: [{ origin: "https://uploads.example.com", pathPrefix: "/files?a" }],
    }),
  ],
  [
    "an origin rule with an unknown field",
    claimBody({ allowedSourceOrigins: [{ origin: "https://uploads.example.com", extra: 1 }] }),
  ],
  ["not an object", "[]"],
  ["not JSON", "{"],
  ["trailing data", `${claimBody({})} {}`],
];

/** Claims TypeScript accepts whose unreadable origins the Go port leaves out. */
const STRICTER_CLAIM_BODIES: readonly (readonly [string, string])[] = [
  [
    "an origin Go cannot read beside one it can",
    claimBody({
      allowedSourceOrigins: [
        { origin: "https://uploads.example.com" },
        { origin: "https://[2001:db8::1]" },
        { origin: "https://bücher.example", pathPrefix: "/files" },
      ],
    }),
  ],
  [
    "only origins Go cannot read",
    claimBody({
      allowedSourceOrigins: [{ origin: "https://127.1" }, { origin: "https:uploads.example.com" }],
    }),
  ],
];

const HASH = "iukmE_DLjqEZ4a1OL3XXVcrPxnoR-aPpRVAhE0w0VBc";

const EVENT_INPUTS: readonly JsonObject[] = [
  {
    event: "executor.completed",
    sourceHash: HASH,
    processingTokenHash: HASH,
    kind: "video",
    executionCycle: 0,
    attemptNumber: 3,
    durationMs: 1234,
    outcome: "ready",
  },
  {
    event: "executor.claimed",
    kind: "pdf",
    executionCycle: 2,
    attemptNumber: 1,
    outcome: "accepted",
  },
  { event: "executor.failed", kind: "video", outcome: "failed", failureCode: "source_corrupt" },
  { event: "executor.failed", outcome: "failed", failureCode: "stale_attempt" },
  { event: "executor.stale_completion", outcome: "failed", failureCode: "stale_attempt" },
  {
    event: "executor.heartbeat_failed",
    outcome: "failed",
    failureCode: "service_unavailable",
    httpStatusCode: 503,
  },
  {
    event: "executor.heartbeat_failed",
    outcome: "failed",
    failureCode: "service_unavailable",
    errorType: "TimeoutError",
  },
  { event: "executor.failed", sourceHash: "too-short", processingTokenHash: `${HASH}=` },
  { event: "executor.failed", kind: "image", outcome: "exploded", failureCode: "secret_leak" },
  { event: "executor.failed", executionCycle: -1, attemptNumber: -2, durationMs: -3 },
  { event: "executor.failed", httpStatusCode: 99 },
  { event: "executor.failed", httpStatusCode: 600 },
  { event: "executor.failed", errorType: "connect ECONNREFUSED 10.0.0.1:8080" },
  { event: "executor.unknown", kind: "video", outcome: "failed" },
];

function locatorVector(
  locator: string,
  rules: readonly SourceOriginRule[],
  port: LocatorVector["port"],
): LocatorVector {
  try {
    validateSourceLocator(locator, rules);
    const url = new URL(locator);

    return {
      locator,
      rules,
      allowed: true,
      target: `${url.origin}${url.pathname}${url.search}`,
      port,
    };
  } catch {
    return { locator, rules, allowed: false, target: null, port };
  }
}

function claimVector(name: string, body: string, port: ClaimVector["port"]): ClaimVector {
  try {
    const decoded: JsonValue = JSON.parse(body);

    return { name, body, claim: parseExecutorClaim(decoded), port };
  } catch {
    return { name, body, claim: null, port };
  }
}

/**
 * The inputs include values no OperationalEvent may hold, which is what the
 * sanitizer exists to drop, so they are copied onto an event untyped.
 */
function eventVector(input: JsonObject): EventVector {
  const event: OperationalEvent = { event: "executor.failed" };
  Object.assign(event, input);

  return { input, sanitized: sanitizeOperationalEvent(event) };
}

async function fingerprintVector(spaceId: string, sourceId: string): Promise<FingerprintVector> {
  return { spaceId, sourceId, fingerprint: await sourceFingerprint(spaceId, sourceId) };
}

export async function buildExecutorPortFixtures(): Promise<ExecutorPortFixtures> {
  return {
    wake: {
      route: EXECUTOR_WAKE_ROUTE,
      replies: { processed: '{"result":"processed"}', idle: '{"result":"idle"}' },
    },
    fingerprints: await Promise.all([
      fingerprintVector("example-private", "sha256:fixture-source"),
      fingerprintVector("processing-token", "raw-processing-token"),
      fingerprintVector("", ""),
      fingerprintVector("spåce", "söurce/ü"),
    ]),
    pathPrefixes: ["", "/", "//", "files", "/files", "/files/", "/files///", "/a/b/"].map(
      (prefix) => [prefix, normalizeSourceOriginPathPrefix(prefix)] as const,
    ),
    locators: [
      ...SAME_LOCATORS.map((locator) => locatorVector(locator, RULES, "same")),
      ...STRICTER_LOCATORS.map(([locator, rules]) => locatorVector(locator, rules, "stricter")),
    ],
    claims: [
      ...CLAIM_BODIES.map(([name, body]) => claimVector(name, body, "same")),
      ...STRICTER_CLAIM_BODIES.map(([name, body]) => claimVector(name, body, "stricter")),
    ],
    events: EVENT_INPUTS.map(eventVector),
  };
}
