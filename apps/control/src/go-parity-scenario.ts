import { buildMasterPreviewKey } from "@shutter/protocol";
import type {
  BodyCapture,
  MintClaims,
  MintSpec,
  RecordedStep,
  ScenarioRecorder,
  StepRequest,
} from "./go-parity-recorder.js";

/*
 * The script of the Go parity scenario: every request the recorded scenario
 * sends, in order, with the status each was written to get. go-parity.test.ts
 * runs it against the real Control and writes the answers down.
 *
 * A step's expected status is the script's own check that the story still
 * reads the way it was written (a job that should be pending is pending); the
 * recorded answer, not this number, is what the Go Control is held to.
 */

export const STARTS_AT = "2026-08-15T12:00:00.000Z";
export const DATABASE_PLACEHOLDER = "<a migrated, empty test database>";

const ADMIN_TOKEN = "parity-admin-api-token-0123456789abcdefgh";
const EDGE_TOKEN = "parity-edge-config-token-0123456789abcdef";
const ORIGIN_TOKEN = "parity-origin-auth-token-0123456789abcdef";
const VIDEO_TOKEN = "parity-video-executor-token-0123456789abc";
const PDF_TOKEN = "parity-pdf-executor-token-0123456789abcde";
const UNKNOWN_API_TOKEN = `shutter_api_${"A".repeat(43)}`;

/**
 * Everything is configured. The stores Control would call out to sit on a
 * loopback port nothing listens on, so a request that reaches one is refused
 * at once and no step leaves the machine.
 */
export const FULL_ENVIRONMENT = {
  DATABASE_URL: DATABASE_PLACEHOLDER,
  SHUTTER_ENCRYPTION_KEY: "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f",
  EDGE_CONFIG_TOKEN: EDGE_TOKEN,
  ADMIN_API_TOKEN: ADMIN_TOKEN,
  S3_ENDPOINT: "https://127.0.0.1:1",
  S3_REGION: "auto",
  S3_BUCKET: "shutter-media",
  S3_ACCESS_KEY_ID: "parity-access-key",
  S3_SECRET_ACCESS_KEY: "parity-secret-key",
  CLOUDFLARE_ZONE_ID: "parity-zone",
  CLOUDFLARE_CACHE_PURGE_TOKEN: "parity-cache-purge-token-0123456789abcdef",
  EDGE_BASE_URL: "https://edge.parity.test",
  ORIGIN_AUTH_TOKEN: ORIGIN_TOKEN,
  IMGPROXY_BASE_URL: "http://127.0.0.1:1",
  IMGPROXY_KEY: "736563726574",
  IMGPROXY_SALT: "68656c6c6f",
  IMGPROXY_SECRET: "parity-imgproxy-secret-0123456789abcdefgh",
  IMGPROXY_ALLOWED_SOURCES:
    "https://uploads.example.com/, https://media.example.com/allowed ,not a url,https://127.0.0.1:1/shutter-media/",
  VIDEO_EXECUTOR_BASE_URL: "http://video.parity.test:3000",
  VIDEO_EXECUTOR_TOKEN: VIDEO_TOKEN,
  PDF_EXECUTOR_BASE_URL: "http://pdf.parity.test:3000",
  PDF_EXECUTOR_TOKEN: PDF_TOKEN,
} as const;

/** Only the tokens: no database, no Media Store, no imgproxy. Every feature answers as unconfigured. */
export const BARE_ENVIRONMENT = {
  EDGE_CONFIG_TOKEN: EDGE_TOKEN,
  ADMIN_API_TOKEN: ADMIN_TOKEN,
  ORIGIN_AUTH_TOKEN: ORIGIN_TOKEN,
  VIDEO_EXECUTOR_TOKEN: VIDEO_TOKEN,
  PDF_EXECUTOR_TOKEN: PDF_TOKEN,
} as const;

/** A request body as the script writes it. An `undefined` member is left out when it is sent. */
type Sent =
  | string
  | number
  | boolean
  | null
  | undefined
  | readonly Sent[]
  | { readonly [member: string]: Sent };

// Request builders

const JSON_TYPE = ["content-type", "application/json"] as const;

function bearer(token: string): readonly [string, string] {
  return ["authorization", `Bearer ${token}`];
}

function request(
  method: string,
  target: string,
  headers: readonly (readonly [string, string])[] = [],
  body: string | null = null,
): StepRequest {
  return { method, target, headers, body };
}

/** A request with a bearer token and, when it has a body, a JSON content type. */
function authorized(token: string, method: string, target: string, body?: Sent): StepRequest {
  return body === undefined
    ? request(method, target, [bearer(token)])
    : request(method, target, [bearer(token), JSON_TYPE], JSON.stringify(body));
}

function admin(method: string, target: string, body?: Sent): StepRequest {
  return authorized(ADMIN_TOKEN, method, target, body);
}

/** An admin request whose body is sent exactly as written. */
function adminRaw(method: string, target: string, body: string): StepRequest {
  return request(method, target, [bearer(ADMIN_TOKEN), JSON_TYPE], body);
}

function source(sourceId: string): string {
  return encodeURIComponent(sourceId);
}

const SECRET_API_TOKEN = "^shutter_api_[A-Za-z0-9_-]{43}$";
const API_TOKEN_PREFIX = "^shutter_api_[A-Za-z0-9_-]{4}$";
const INSTANT = "^\\d{4}-\\d{2}-\\d{2}T\\d{2}:\\d{2}:\\d{2}\\.\\d{3}Z$";
const KEY_MATERIAL = "^[A-Za-z0-9_-]{43}$";
const PROCESSING_TOKEN = "^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$";

function issuedToken(variable: string): readonly BodyCapture[] {
  return [
    { pointer: "/secret", variable, pattern: SECRET_API_TOKEN },
    {
      pointer: "/apiToken/displayPrefix",
      variable: `${variable}Prefix`,
      pattern: API_TOKEN_PREFIX,
    },
  ];
}

function issuedKey(variable: string): readonly BodyCapture[] {
  return [{ pointer: "/secret", variable, pattern: KEY_MATERIAL }];
}

function claimed(variable: string): readonly BodyCapture[] {
  return [{ pointer: "/processingToken", variable, pattern: PROCESSING_TOKEN }];
}

/** A well-formed processing token no claim ever handed out. */
const STRANGER = "00000000-0000-4000-8000-000000000000";

const PUBLIC = "acme-public";
const PRIVATE = "acme-private";

const PUBLIC_SPACE = {
  id: PUBLIC,
  routeClass: "public",
  qualities: [60, 75, 90],
  defaultQuality: 75,
  allowedSourceOrigins: [
    { origin: "https://uploads.example.com" },
    { origin: "https://media.example.com", pathPrefix: "/allowed/" },
  ],
} as const;

const PRIVATE_SPACE = {
  id: PRIVATE,
  routeClass: "private",
  qualities: [50, 80],
  defaultQuality: 80,
  allowedSourceOrigins: [
    { origin: "https://private.example.com" },
    { origin: "https://s3.example.com", pathPrefix: "/acme-bucket" },
    { origin: "https://acme-media.s3.example.com" },
    { origin: "https://127.0.0.1" },
  ],
} as const;

const PUBLIC_POLICY_WITH_CDN = {
  qualities: [40, 75, 90],
  defaultQuality: 90,
  allowedSourceOrigins: [
    { origin: "https://uploads.example.com" },
    { origin: "https://media.example.com", pathPrefix: "/allowed" },
    { origin: "https://a.cdn.example.com" },
    { origin: "https://b.cdn.example.com", pathPrefix: "/v" },
  ],
} as const;

const FILES_RESOLVER = {
  id: "files",
  type: "template",
  url: "https://uploads.example.com/f/{file}",
  placeholders: { file: {} },
} as const;

const HOSTED_RESOLVER = {
  id: "hosted",
  type: "template",
  url: "https://{project}.cdn.example.com/v/{file}",
  placeholders: { file: {}, project: { allowed: ["a", "b"] } },
} as const;

const NESTED_RESOLVER = {
  id: "nested",
  type: "template",
  url: "https://media.example.com/allowed/{folder}/{file}",
  placeholders: { folder: { allowed: ["x", "y"] }, file: {} },
} as const;

const TEMPORARY_RESOLVER = {
  id: "temporary",
  type: "template",
  url: "https://uploads.example.com/tmp/{file}",
  placeholders: { file: {} },
} as const;

const STORE_RESOLVER = {
  id: "store",
  type: "s3",
  endpoint: "https://s3.example.com",
  region: "eu-central-1",
  bucket: "acme-bucket",
  pathStyle: true,
  keyTemplate: "uploads/{tenant}/{file}",
} as const;

const VHOST_RESOLVER = {
  id: "vhost",
  type: "s3",
  endpoint: "https://s3.example.com",
  region: "us-east-1",
  bucket: "acme-media",
  pathStyle: false,
  keyTemplate: "{file}",
} as const;

const LOOPBACK_RESOLVER = {
  id: "loopback",
  type: "template",
  url: "https://127.0.0.1/{file}",
  placeholders: { file: {} },
} as const;

const STORE_CREDENTIAL = {
  accessKeyId: "AKIAPARITYEXAMPLE",
  secretAccessKey: "parity/store+secret",
};

/** Runs the whole scenario against the two running apps and returns its steps. */
export async function recordScenario(rec: ScenarioRecorder): Promise<readonly RecordedStep[]> {
  const surprises: string[] = [];

  /** Records one step. `status` is what the script was written to expect; a surprise fails the run. */
  const step = async (
    name: string,
    status: number,
    stepRequest: StepRequest,
    extras: { captures?: readonly BodyCapture[]; mint?: readonly MintSpec[]; app?: string } = {},
  ): Promise<void> => {
    const outcome = await rec
      .step({ name, app: extras.app ?? "full", request: stepRequest, ...extras })
      .catch((error: Error) => {
        // A step that cannot be recorded usually follows from an earlier surprise.
        throw new Error([error.message, ...surprises].join("\n"), { cause: error });
      });
    if (outcome.status !== status) {
      surprises.push(`${name}: expected ${status}, got ${outcome.status}`);
    }
  };

  const bare = { app: "bare" } as const;

  /** A capability for a v1 submission, issued a few seconds before the step that sends it. */
  const jobCapability = (
    variable: string,
    claims: {
      space?: string;
      sourceId: string;
      kind?: "video" | "pdf";
      locator?: string;
      issuedSecondsAgo?: number;
      lifetimeSeconds?: number;
    },
    key: { keyId?: string; key?: string; tamper?: true } = {},
  ): MintSpec => {
    const iat = rec.nextSeconds - (claims.issuedSecondsAgo ?? 5);
    const mintClaims: MintClaims = {
      space_id: claims.space ?? PUBLIC,
      source_id: claims.sourceId,
      purpose: "preview_job",
      iat,
      exp: iat + (claims.lifetimeSeconds ?? 80_000),
      kind: claims.kind ?? "video",
      locator: claims.locator ?? "https://uploads.example.com/originals/clip.mp4",
    };
    const spec: MintSpec = {
      variable,
      keyId: key.keyId ?? "k1",
      key: key.key ?? "{{key1}}",
      claims: mintClaims,
    };
    if (key.tamper === true) spec.tamper = true;

    return spec;
  };

  const submission = (capability: string): string =>
    JSON.stringify({ sourceCapability: capability });

  const v1Job = (space: string, sourceId: string, kind: string): string =>
    `/v1/spaces/${space}/sources/${source(sourceId)}/previews/${kind}`;

  const v2Job = (space: string, sourceId: string, kind: string): string =>
    `/v2/spaces/${space}/sources/${source(sourceId)}/previews/${kind}`;

  const executor = (kind: string, space: string, sourceId: string, action: string): string =>
    `/internal/v1/executors/${kind}/jobs/${space}/${source(sourceId)}/${action}`;

  const putJob = (token: string, target: string, capability: string): StepRequest =>
    request("PUT", target, [bearer(token), JSON_TYPE], submission(capability));

  // Static routes and routing

  await step("healthz", 200, request("GET", "/healthz"));
  await step("healthz: HEAD", 200, request("HEAD", "/healthz"));
  await step("healthz: a query is ignored", 200, request("GET", "/healthz?probe=1"));
  await step("healthz: trailing slash", 404, request("GET", "/healthz/"));
  await step("healthz: POST", 404, request("POST", "/healthz"));
  await step("healthz: DELETE", 404, request("DELETE", "/healthz"));
  await step("healthz: OPTIONS", 404, request("OPTIONS", "/healthz"));
  await step("healthz: a percent-encoded literal", 200, request("GET", "/%68ealthz"));
  await step(
    "healthz: an authorization header changes nothing",
    200,
    authorized("x", "GET", "/healthz"),
  );
  await step(
    "healthz: a request ID the client sent is not adopted",
    200,
    request("GET", "/healthz", [["x-request-id", "client-supplied"]]),
  );
  await step("root", 404, request("GET", "/"));
  await step("unknown path", 404, request("GET", "/nope"));
  await step("unknown path: HEAD", 404, request("HEAD", "/nope"));
  await step("unknown v1 path", 404, request("GET", "/v1/nope"));
  await step("unknown v2 path", 404, request("GET", "/v2/spaces"));
  await step("unknown internal path", 404, request("POST", "/internal/v1/nope"));
  await step("a dot segment is resolved", 200, request("GET", "/./healthz"));
  await step("a parent segment is resolved", 200, request("GET", "/v1/../healthz"));
  await step("an encoded dot segment is resolved", 200, request("GET", "/%2e/healthz"));
  await step("an empty segment", 404, request("GET", "//healthz"));
  await step("favicon: svg", 200, request("GET", "/favicon.svg"));
  await step("favicon: svg, HEAD", 200, request("HEAD", "/favicon.svg"));
  await step("favicon: ico", 200, request("GET", "/favicon.ico"));
  await step("favicon: POST", 404, request("POST", "/favicon.ico"));

  // Admin: authentication, limits, and body handling

  await step("admin: no credential", 401, request("GET", "/v1/admin/overview"));
  await step("admin: wrong token", 401, authorized(EDGE_TOKEN, "GET", "/v1/admin/overview"));
  await step("admin: short token", 401, authorized("short", "GET", "/v1/admin/overview"));
  await step(
    "admin: lowercase scheme",
    401,
    request("GET", "/v1/admin/overview", [["authorization", `bearer ${ADMIN_TOKEN}`]]),
  );
  await step(
    "admin: basic scheme",
    401,
    request("GET", "/v1/admin/overview", [["authorization", `Basic ${ADMIN_TOKEN}`]]),
  );
  await step(
    "admin: token with a trailing character",
    401,
    authorized(`${ADMIN_TOKEN}x`, "GET", "/v1/admin/overview"),
  );
  await step(
    "admin: a token outside ASCII",
    401,
    authorized(`${ADMIN_TOKEN.slice(0, -2)}éß`, "GET", "/v1/admin/overview"),
  );
  await step("admin: unknown path without a credential", 401, request("GET", "/v1/admin/unknown"));
  await step("admin: unknown path", 404, admin("GET", "/v1/admin/unknown"));
  await step("admin: the bare prefix", 404, admin("GET", "/v1/admin"));
  await step("admin: the prefix with a slash", 404, admin("GET", "/v1/admin/"));
  await step("admin: overview with a trailing slash", 404, admin("GET", "/v1/admin/overview/"));
  await step("admin: overview, wrong method", 404, admin("POST", "/v1/admin/overview"));
  await step("admin: overview, HEAD", 200, admin("HEAD", "/v1/admin/overview"));
  // The registry's first timestamp is written by the migration, on the database's own clock.
  await step("admin: empty registry overview", 200, admin("GET", "/v1/admin/overview"), {
    captures: [{ pointer: "/registryUpdatedAt", variable: "migratedAt", pattern: INSTANT }],
  });

  // One byte over the limit, counted by the padding the recorder appends.
  const oversized = (target: string, headers: StepRequest["headers"]): StepRequest => ({
    method: "POST",
    target,
    headers,
    body: JSON.stringify(PUBLIC_SPACE),
    bodyPadding: 32 * 1_024 + 1 - JSON.stringify(PUBLIC_SPACE).length,
  });

  await step(
    "admin: oversized body",
    413,
    oversized("/v1/admin/spaces", [bearer(ADMIN_TOKEN), JSON_TYPE]),
  );
  await step(
    "admin: oversized body without a credential",
    401,
    oversized("/v1/admin/spaces", [JSON_TYPE]),
  );
  await step(
    "admin: oversized body on an unknown path",
    413,
    oversized("/v1/admin/unknown", [bearer(ADMIN_TOKEN), JSON_TYPE]),
  );
  await step(
    "admin: no content type",
    400,
    request("POST", "/v1/admin/spaces", [bearer(ADMIN_TOKEN)], JSON.stringify(PUBLIC_SPACE)),
  );
  await step(
    "admin: text content type",
    400,
    request(
      "POST",
      "/v1/admin/spaces",
      [bearer(ADMIN_TOKEN), ["content-type", "text/plain"]],
      JSON.stringify(PUBLIC_SPACE),
    ),
  );
  await step("admin: invalid JSON", 400, adminRaw("POST", "/v1/admin/spaces", '{"id":'));
  await step("admin: empty body", 400, adminRaw("POST", "/v1/admin/spaces", ""));
  await step(
    "admin: no body at all",
    400,
    request("POST", "/v1/admin/spaces", [bearer(ADMIN_TOKEN), JSON_TYPE]),
  );
  await step("admin: a JSON number", 400, adminRaw("POST", "/v1/admin/spaces", "5"));
  await step("admin: a JSON list", 400, adminRaw("POST", "/v1/admin/spaces", "[]"));
  await step("admin: JSON null", 400, adminRaw("POST", "/v1/admin/spaces", "null"));

  // Admin: creating Spaces

  const invalidSpaces: readonly (readonly [string, Sent])[] = [
    ["missing identifier", { ...PUBLIC_SPACE, id: undefined }],
    ["identifier is not a string", { ...PUBLIC_SPACE, id: 7 }],
    ["identifier is not lowercase", { ...PUBLIC_SPACE, id: "Acme" }],
    ["identifier is too long", { ...PUBLIC_SPACE, id: "a".repeat(65) }],
    ["unknown route class", { ...PUBLIC_SPACE, routeClass: "internal" }],
    ["route class is not a string", { ...PUBLIC_SPACE, routeClass: null }],
    ["qualities are not a list", { ...PUBLIC_SPACE, qualities: "75" }],
    ["qualities are empty", { ...PUBLIC_SPACE, qualities: [] }],
    ["a quality of zero", { ...PUBLIC_SPACE, qualities: [0, 75] }],
    ["a quality above one hundred", { ...PUBLIC_SPACE, qualities: [75, 101] }],
    ["a fractional quality", { ...PUBLIC_SPACE, qualities: [75.5] }],
    ["a quality that is a string", { ...PUBLIC_SPACE, qualities: [60, "75"] }],
    ["repeated qualities", { ...PUBLIC_SPACE, qualities: [75, 75] }],
    ["default quality not permitted", { ...PUBLIC_SPACE, defaultQuality: 80 }],
    ["default quality missing", { ...PUBLIC_SPACE, defaultQuality: undefined }],
    ["origins are empty", { ...PUBLIC_SPACE, allowedSourceOrigins: [] }],
    ["origins are missing", { ...PUBLIC_SPACE, allowedSourceOrigins: undefined }],
    ["an http origin", { ...PUBLIC_SPACE, allowedSourceOrigins: [{ origin: "http://a.test" }] }],
    [
      "an origin with a path",
      { ...PUBLIC_SPACE, allowedSourceOrigins: [{ origin: "https://a.test/path" }] },
    ],
    [
      "an origin with credentials",
      { ...PUBLIC_SPACE, allowedSourceOrigins: [{ origin: "https://user:pass@a.test" }] },
    ],
    [
      "an origin with a query",
      { ...PUBLIC_SPACE, allowedSourceOrigins: [{ origin: "https://a.test?x=1" }] },
    ],
    ["an origin that is not a URL", { ...PUBLIC_SPACE, allowedSourceOrigins: [{ origin: "a" }] }],
    [
      "repeated origins",
      {
        ...PUBLIC_SPACE,
        allowedSourceOrigins: [{ origin: "https://a.test" }, { origin: "https://A.test:443" }],
      },
    ],
    [
      "a relative path prefix",
      { ...PUBLIC_SPACE, allowedSourceOrigins: [{ origin: "https://a.test", pathPrefix: "x" }] },
    ],
    [
      "a path prefix with a query",
      { ...PUBLIC_SPACE, allowedSourceOrigins: [{ origin: "https://a.test", pathPrefix: "/x?y" }] },
    ],
    [
      "an origin rule with an unknown field",
      { ...PUBLIC_SPACE, allowedSourceOrigins: [{ origin: "https://a.test", note: "x" }] },
    ],
    [
      "an origin rule that is a string",
      { ...PUBLIC_SPACE, allowedSourceOrigins: ["https://a.test"] },
    ],
    ["an unknown field", { ...PUBLIC_SPACE, note: "x" }],
    ["resolvers on a create", { ...PUBLIC_SPACE, resolvers: [] }],
    ["two defects, the first reported", { ...PUBLIC_SPACE, id: "Acme", qualities: [] }],
  ];

  for (const [name, body] of invalidSpaces) {
    await step(`admin: create Space, ${name}`, 400, admin("POST", "/v1/admin/spaces", body));
  }

  await step(
    "admin: create the public Space",
    201,
    admin("POST", "/v1/admin/spaces", PUBLIC_SPACE),
  );
  await step("admin: create it again", 409, admin("POST", "/v1/admin/spaces", PUBLIC_SPACE));
  await step("admin: a body at the size limit", 409, {
    ...oversized("/v1/admin/spaces", [bearer(ADMIN_TOKEN), JSON_TYPE]),
    bodyPadding: 32 * 1_024 - JSON.stringify(PUBLIC_SPACE).length,
  });
  await step(
    "admin: create the private Space, with a byte order mark and a charset",
    201,
    request(
      "POST",
      "/v1/admin/spaces",
      [bearer(ADMIN_TOKEN), ["content-type", "Application/JSON; charset=utf-8"]],
      `\uFEFF${JSON.stringify(PRIVATE_SPACE)}`,
    ),
  );
  await step("admin: spaces, wrong method", 404, admin("GET", "/v1/admin/spaces"));
  await step("admin: overview of two Spaces", 200, admin("GET", "/v1/admin/overview?expand=all"));
  await step("admin: public Space detail", 200, admin("GET", `/v1/admin/spaces/${PUBLIC}`));
  await step(
    "admin: Space detail with an escaped hyphen",
    200,
    admin("GET", "/v1/admin/spaces/acme%2Dpublic"),
  );
  await step("admin: private Space detail", 200, admin("GET", `/v1/admin/spaces/${PRIVATE}`));
  await step("admin: unknown Space detail", 404, admin("GET", "/v1/admin/spaces/missing"));
  await step(
    "admin: Space detail with an encoded identifier",
    404,
    admin("GET", "/v1/admin/spaces/Not%20A%2FSpace"),
  );
  await step(
    "admin: Space detail with a trailing slash",
    404,
    admin("GET", `/v1/admin/spaces/${PUBLIC}/`),
  );

  // Admin: editing a policy

  const policyTarget = `/v1/admin/spaces/${PUBLIC}/policy`;
  const invalidPolicies: readonly (readonly [string, Sent])[] = [
    ["qualities are empty", { ...PUBLIC_POLICY_WITH_CDN, qualities: [] }],
    ["qualities are missing", { ...PUBLIC_POLICY_WITH_CDN, qualities: undefined }],
    ["a quality out of range", { ...PUBLIC_POLICY_WITH_CDN, qualities: [0] }],
    ["default quality not permitted", { ...PUBLIC_POLICY_WITH_CDN, defaultQuality: 41 }],
    ["default quality is a string", { ...PUBLIC_POLICY_WITH_CDN, defaultQuality: "90" }],
    ["origins are empty", { ...PUBLIC_POLICY_WITH_CDN, allowedSourceOrigins: [] }],
    [
      "an origin with a fragment",
      { ...PUBLIC_POLICY_WITH_CDN, allowedSourceOrigins: [{ origin: "https://a.test#x" }] },
    ],
    ["an identifier", { ...PUBLIC_POLICY_WITH_CDN, id: PUBLIC }],
    ["a route class", { ...PUBLIC_POLICY_WITH_CDN, routeClass: "private" }],
    ["resolvers", { ...PUBLIC_POLICY_WITH_CDN, resolvers: [] }],
  ];

  for (const [name, body] of invalidPolicies) {
    await step(`admin: edit policy, ${name}`, 400, admin("PUT", policyTarget, body));
  }

  await step("admin: edit policy, invalid JSON", 400, adminRaw("PUT", policyTarget, "{"));
  await step(
    "admin: edit policy, a quality too large for a number",
    400,
    adminRaw(
      "PUT",
      policyTarget,
      '{"qualities":[1e400],"defaultQuality":75,"allowedSourceOrigins":[{"origin":"https://uploads.example.com"}]}',
    ),
  );
  await step(
    "admin: edit policy of an unknown Space",
    404,
    admin("PUT", "/v1/admin/spaces/missing/policy", PUBLIC_POLICY_WITH_CDN),
  );
  await step(
    "admin: edit policy, wrong method",
    404,
    admin("POST", policyTarget, PUBLIC_POLICY_WITH_CDN),
  );

  // Admin: resolvers

  const publicResolvers = `/v1/admin/spaces/${PUBLIC}/resolvers`;
  const privateResolvers = `/v1/admin/spaces/${PRIVATE}/resolvers`;

  await step(
    "admin: add a template resolver",
    201,
    admin("POST", publicResolvers, { resolver: FILES_RESOLVER }),
  );
  await step(
    "admin: add the same resolver again",
    409,
    admin("POST", publicResolvers, { resolver: FILES_RESOLVER }),
  );
  await step(
    "admin: add a resolver outside the allowed origins",
    400,
    admin("POST", publicResolvers, { resolver: HOSTED_RESOLVER }),
  );
  await step(
    "admin: edit the public policy",
    200,
    admin("PUT", policyTarget, PUBLIC_POLICY_WITH_CDN),
  );
  await step(
    "admin: add a resolver with a hostname placeholder",
    201,
    admin("POST", publicResolvers, { resolver: HOSTED_RESOLVER }),
  );
  await step(
    "admin: add a resolver with an allowed path value",
    201,
    admin("POST", publicResolvers, { resolver: NESTED_RESOLVER }),
  );
  await step(
    "admin: add a resolver to remove later",
    201,
    admin("POST", publicResolvers, { resolver: TEMPORARY_RESOLVER }),
  );
  await step(
    "admin: edit a policy so a resolver falls outside it",
    400,
    admin("PUT", policyTarget, {
      ...PUBLIC_POLICY_WITH_CDN,
      allowedSourceOrigins: [{ origin: "https://uploads.example.com" }],
    }),
  );
  await step(
    "admin: add a template resolver with a credential",
    400,
    admin("POST", publicResolvers, {
      resolver: { ...FILES_RESOLVER, id: "files-two" },
      credential: STORE_CREDENTIAL,
    }),
  );

  const invalidResolvers: readonly (readonly [string, Sent])[] = [
    ["no resolver", {}],
    ["resolver is a string", { resolver: "files" }],
    ["unknown type", { resolver: { ...FILES_RESOLVER, id: "other", type: "ftp" } }],
    ["missing type", { resolver: { id: "other", url: FILES_RESOLVER.url, placeholders: {} } }],
    [
      "the retired uploadthing type",
      { resolver: { id: "legacy", type: "uploadthing", allowedProjectIds: ["abc123"] } },
    ],
    ["invalid identifier", { resolver: { ...FILES_RESOLVER, id: "Files" } }],
    [
      "an http template",
      { resolver: { ...FILES_RESOLVER, id: "other", url: "http://a.test/{file}" } },
    ],
    [
      "a template with a query",
      {
        resolver: { ...FILES_RESOLVER, id: "other", url: "https://uploads.example.com/{file}?x=1" },
      },
    ],
    [
      "a template without a placeholder",
      {
        resolver: {
          id: "other",
          type: "template",
          url: "https://uploads.example.com/f",
          placeholders: {},
        },
      },
    ],
    [
      "a placeholder inside a segment",
      { resolver: { ...FILES_RESOLVER, id: "other", url: "https://uploads.example.com/f-{file}" } },
    ],
    [
      "a repeated placeholder",
      {
        resolver: {
          ...FILES_RESOLVER,
          id: "other",
          url: "https://uploads.example.com/{file}/{file}",
        },
      },
    ],
    [
      "two hostname placeholders",
      {
        resolver: {
          id: "other",
          type: "template",
          url: "https://{a}.{b}.example.com/{file}",
          placeholders: { a: { allowed: ["x"] }, b: { allowed: ["y"] }, file: {} },
        },
      },
    ],
    [
      "placeholders that do not match the template",
      { resolver: { ...FILES_RESOLVER, id: "other", placeholders: {} } },
    ],
    [
      "an extra placeholder",
      { resolver: { ...FILES_RESOLVER, id: "other", placeholders: { file: {}, extra: {} } } },
    ],
    [
      "a hostname placeholder without allowed values",
      { resolver: { ...HOSTED_RESOLVER, id: "other", placeholders: { project: {}, file: {} } } },
    ],
    [
      "a hostname value that is not a label",
      {
        resolver: {
          ...HOSTED_RESOLVER,
          id: "other",
          placeholders: { project: { allowed: ["a.b"] }, file: {} },
        },
      },
    ],
    [
      "an allowed value that is not a reference segment",
      {
        resolver: { ...FILES_RESOLVER, id: "other", placeholders: { file: { allowed: ["a/b"] } } },
      },
    ],
    [
      "allowed values that repeat",
      {
        resolver: {
          ...FILES_RESOLVER,
          id: "other",
          placeholders: { file: { allowed: ["a", "a"] } },
        },
      },
    ],
    [
      "allowed values that are empty",
      { resolver: { ...FILES_RESOLVER, id: "other", placeholders: { file: { allowed: [] } } } },
    ],
    [
      "a placeholder policy with an unknown field",
      { resolver: { ...FILES_RESOLVER, id: "other", placeholders: { file: { pattern: "x" } } } },
    ],
    [
      "placeholders that are a list",
      { resolver: { ...FILES_RESOLVER, id: "other", placeholders: [] } },
    ],
    [
      "a template resolver with an unknown field",
      { resolver: { ...FILES_RESOLVER, id: "other", region: "x" } },
    ],
    [
      "an s3 endpoint with a path",
      { resolver: { ...STORE_RESOLVER, endpoint: "https://s3.example.com/x" } },
    ],
    ["an s3 region that is empty", { resolver: { ...STORE_RESOLVER, region: "" } }],
    [
      "an s3 bucket that is not a bucket name",
      { resolver: { ...STORE_RESOLVER, bucket: "Acme_Bucket" } },
    ],
    ["an s3 bucket that is an address", { resolver: { ...STORE_RESOLVER, bucket: "192.168.1.1" } }],
    [
      "a dotted bucket without path style",
      { resolver: { ...STORE_RESOLVER, bucket: "acme.bucket", pathStyle: false } },
    ],
    ["a path style that is a string", { resolver: { ...STORE_RESOLVER, pathStyle: "true" } }],
    [
      "a key template with a leading slash",
      { resolver: { ...STORE_RESOLVER, keyTemplate: "/{file}" } },
    ],
    [
      "a key template without a placeholder",
      { resolver: { ...STORE_RESOLVER, keyTemplate: "uploads" } },
    ],
    [
      "an s3 resolver without a key template",
      { resolver: { ...STORE_RESOLVER, keyTemplate: undefined } },
    ],
    [
      "a credential without a secret",
      { resolver: STORE_RESOLVER, credential: { accessKeyId: "AKIA" } },
    ],
    [
      "a credential with an empty access key",
      { resolver: STORE_RESOLVER, credential: { accessKeyId: "", secretAccessKey: "x" } },
    ],
    [
      "a credential with an unknown field",
      { resolver: STORE_RESOLVER, credential: { ...STORE_CREDENTIAL, sessionToken: "x" } },
    ],
    ["an unknown field beside the resolver", { resolver: FILES_RESOLVER, note: "x" }],
  ];

  for (const [name, body] of invalidResolvers) {
    await step(`admin: add resolver, ${name}`, 400, admin("POST", privateResolvers, body));
  }

  await step(
    "admin: add an s3 resolver without a credential",
    400,
    admin("POST", privateResolvers, { resolver: STORE_RESOLVER }),
  );
  await step(
    "admin: add a path-style s3 resolver",
    201,
    admin("POST", privateResolvers, { resolver: STORE_RESOLVER, credential: STORE_CREDENTIAL }),
  );
  await step(
    "admin: add a virtual-hosted s3 resolver",
    201,
    admin("POST", privateResolvers, {
      resolver: VHOST_RESOLVER,
      credential: { accessKeyId: "AKIAPARITYVHOST", secretAccessKey: "vhost-secret" },
    }),
  );
  await step(
    "admin: add a loopback template resolver",
    201,
    admin("POST", privateResolvers, { resolver: LOOPBACK_RESOLVER }),
  );
  await step(
    "admin: add a resolver to an unknown Space",
    404,
    admin("POST", "/v1/admin/spaces/missing/resolvers", { resolver: FILES_RESOLVER }),
  );
  await step(
    "admin: private Space detail with resolvers",
    200,
    admin("GET", `/v1/admin/spaces/${PRIVATE}`),
  );

  rec.advance(30);
  await step(
    "admin: replace a template resolver",
    200,
    admin("PUT", `${publicResolvers}/temporary`, {
      resolver: { ...TEMPORARY_RESOLVER, url: "https://uploads.example.com/temporary/{file}" },
    }),
  );
  await step(
    "admin: replace a resolver under another identifier",
    400,
    admin("PUT", `${publicResolvers}/temporary`, { resolver: FILES_RESOLVER }),
  );
  await step(
    "admin: replace an unknown resolver",
    404,
    admin("PUT", `${publicResolvers}/missing`, { resolver: { ...FILES_RESOLVER, id: "missing" } }),
  );
  await step(
    "admin: replace a resolver of an unknown Space",
    404,
    admin("PUT", "/v1/admin/spaces/missing/resolvers/files", { resolver: FILES_RESOLVER }),
  );
  await step(
    "admin: replace a resolver with an invalid body",
    400,
    admin("PUT", `${publicResolvers}/temporary`, { resolver: { ...TEMPORARY_RESOLVER, url: 5 } }),
  );
  await step(
    "admin: replace an s3 resolver and keep its credential",
    200,
    admin("PUT", `${privateResolvers}/store`, {
      resolver: { ...STORE_RESOLVER, region: "eu-west-1" },
    }),
  );
  await step(
    "admin: replace an s3 resolver with a new credential",
    200,
    admin("PUT", `${privateResolvers}/vhost`, {
      resolver: VHOST_RESOLVER,
      credential: { accessKeyId: "AKIAPARITYROTATED", secretAccessKey: "rotated-secret" },
    }),
  );
  await step(
    "admin: replace an s3 resolver with a template",
    200,
    admin("PUT", `${privateResolvers}/loopback`, { resolver: LOOPBACK_RESOLVER }),
  );
  await step(
    "admin: private Space detail after replacements",
    200,
    admin("GET", `/v1/admin/spaces/${PRIVATE}`),
  );
  await step("admin: resolver, wrong method", 404, admin("GET", `${publicResolvers}/files`));

  const testTarget = (space: string, resolverId: string): string =>
    `/v1/admin/spaces/${space}/resolvers/${resolverId}/test`;

  await step(
    "admin: test a resolver with a reference that does not fit",
    200,
    admin("POST", testTarget(PUBLIC, "files"), { reference: ["a", "b"] }),
  );
  await step(
    "admin: test a resolver with a value outside its allowed list",
    200,
    admin("POST", testTarget(PUBLIC, "hosted"), { reference: ["c", "clip.mp4"] }),
  );
  await step(
    "admin: test a resolver that points at a loopback address",
    200,
    admin("POST", testTarget(PRIVATE, "loopback"), { reference: ["clip.mp4"] }),
  );
  await step(
    "admin: test an unknown resolver",
    404,
    admin("POST", testTarget(PUBLIC, "missing"), { reference: ["a"] }),
  );
  await step(
    "admin: test a resolver of an unknown Space",
    404,
    admin("POST", testTarget("missing", "files"), { reference: ["a"] }),
  );
  await step(
    "admin: test a resolver with an empty reference",
    400,
    admin("POST", testTarget(PUBLIC, "files"), { reference: [] }),
  );
  await step(
    "admin: test a resolver with an empty segment",
    400,
    admin("POST", testTarget(PUBLIC, "files"), { reference: [""] }),
  );
  await step(
    "admin: test a resolver without a reference",
    400,
    admin("POST", testTarget(PUBLIC, "files"), {}),
  );

  // Admin: API tokens

  const publicTokens = `/v1/admin/spaces/${PUBLIC}/api-tokens`;
  const privateTokens = `/v1/admin/spaces/${PRIVATE}/api-tokens`;
  const invalidLabels: readonly (readonly [string, Sent])[] = [
    ["no label", {}],
    ["an empty label", { label: "" }],
    ["a blank label", { label: "   " }],
    ["a label that is too long", { label: "l".repeat(129) }],
    ["a label that is a number", { label: 5 }],
    ["an unknown field", { label: "web", scope: "all" }],
  ];

  for (const [name, body] of invalidLabels) {
    await step(`admin: issue API token, ${name}`, 400, admin("POST", publicTokens, body));
  }

  await step("admin: issue an API token", 201, admin("POST", publicTokens, { label: "web" }), {
    captures: issuedToken("publicToken"),
  });
  await step(
    "admin: issue a second API token, with a padded label",
    201,
    admin("POST", publicTokens, { label: "  ci runner  " }),
    { captures: issuedToken("revokedToken") },
  );
  await step(
    "admin: issue an API token for the private Space",
    201,
    admin("POST", privateTokens, { label: "l".repeat(128) }),
    { captures: issuedToken("privateToken") },
  );
  await step(
    "admin: issue an API token for an unknown Space",
    404,
    admin("POST", "/v1/admin/spaces/missing/api-tokens", { label: "web" }),
  );
  await step("admin: API tokens, wrong method", 404, admin("GET", publicTokens));

  rec.advance(30);
  await step("admin: revoke an API token", 200, admin("POST", `${publicTokens}/2/revoke`));
  await step("admin: revoke it again", 200, admin("POST", `${publicTokens}/2/revoke`));
  await step(
    "admin: revoke an unknown API token",
    404,
    admin("POST", `${publicTokens}/999/revoke`),
  );
  await step(
    "admin: revoke another Space's API token",
    404,
    admin("POST", `${publicTokens}/3/revoke`),
  );
  await step("admin: revoke API token zero", 400, admin("POST", `${publicTokens}/0/revoke`));
  await step("admin: revoke a named API token", 400, admin("POST", `${publicTokens}/web/revoke`));
  await step(
    "admin: revoke an API token with a leading zero",
    400,
    admin("POST", `${publicTokens}/02/revoke`),
  );
  await step(
    "admin: revoke an API token with seventeen digits",
    400,
    admin("POST", `${publicTokens}/12345678901234567/revoke`),
  );
  await step(
    "admin: revoke an API token of an unknown Space",
    404,
    admin("POST", "/v1/admin/spaces/missing/api-tokens/1/revoke"),
  );

  // Admin: Capability Keys

  const publicKeys = `/v1/admin/spaces/${PUBLIC}/capability-keys`;
  const invalidKeyIds: readonly (readonly [string, Sent])[] = [
    ["no key identifier", {}],
    ["an empty key identifier", { keyId: "" }],
    ["a key identifier with a space", { keyId: "bad id" }],
    ["a key identifier with a dot", { keyId: "v1.key" }],
    ["a key identifier that is too long", { keyId: "k".repeat(65) }],
    ["a key identifier that is a number", { keyId: 1 }],
    ["an unknown field", { keyId: "k9", key: "x" }],
  ];

  for (const [name, body] of invalidKeyIds) {
    await step(`admin: add Capability Key, ${name}`, 400, admin("POST", publicKeys, body));
  }

  await step("admin: add a Capability Key", 201, admin("POST", publicKeys, { keyId: "k1" }), {
    captures: issuedKey("key1"),
  });
  await step(
    "admin: add the same Capability Key again",
    409,
    admin("POST", publicKeys, { keyId: "k1" }),
  );
  await step(
    "admin: add a second Capability Key",
    201,
    admin("POST", publicKeys, { keyId: "k2" }),
    {
      captures: issuedKey("key2"),
    },
  );
  await step(
    "admin: add a Capability Key with the longest identifier",
    201,
    admin("POST", publicKeys, { keyId: "K".repeat(64) }),
    { captures: issuedKey("key3") },
  );
  await step(
    "admin: add a Capability Key to the private Space",
    201,
    admin("POST", `/v1/admin/spaces/${PRIVATE}/capability-keys`, { keyId: "k1" }),
    { captures: issuedKey("privateKey") },
  );
  await step(
    "admin: add a Capability Key to an unknown Space",
    404,
    admin("POST", "/v1/admin/spaces/missing/capability-keys", { keyId: "k1" }),
  );

  rec.advance(30);
  await step("admin: disable a Capability Key", 200, admin("POST", `${publicKeys}/k2/disable`));
  await step("admin: disable it again", 200, admin("POST", `${publicKeys}/k2/disable`));
  await step(
    "admin: disable an unknown Capability Key",
    404,
    admin("POST", `${publicKeys}/missing/disable`),
  );
  await step(
    "admin: disable a Capability Key of an unknown Space",
    404,
    admin("POST", "/v1/admin/spaces/missing/capability-keys/k1/disable"),
  );
  await step(
    "admin: disable a Capability Key with an encoded identifier",
    404,
    admin("POST", `${publicKeys}/bad%20id/disable`),
  );
  await step(
    "admin: public Space detail with credentials",
    200,
    admin("GET", `/v1/admin/spaces/${PUBLIC}`),
  );
  await step("admin: overview after the registry filled", 200, admin("GET", "/v1/admin/overview"));

  // The Edge configuration

  const edgeConfig = "/internal/v1/edge/config";
  const edgeRefresh = "/internal/v1/edge/config/refresh";

  await step("edge config: no credential", 401, request("GET", edgeConfig));
  await step("edge config: the admin token", 401, authorized(ADMIN_TOKEN, "GET", edgeConfig));
  await step("edge config: wrong method", 404, authorized(EDGE_TOKEN, "POST", edgeConfig));
  await step("edge config: first read", 200, authorized(EDGE_TOKEN, "GET", edgeConfig));
  await step("edge config: HEAD", 200, authorized(EDGE_TOKEN, "HEAD", edgeConfig));

  const serving = (value: string): StepRequest =>
    request("GET", edgeConfig, [bearer(EDGE_TOKEN), ["x-shutter-edge-generation", value]]);

  await step("edge config: a malformed serving generation", 200, serving("latest"));
  await step("edge config: a serving generation with a leading zero", 200, serving("012"));
  await step("edge config: a negative serving generation", 200, serving("-1"));
  await step("edge config: serving an old generation", 200, serving("3"));
  await step(
    "admin: overview shows the old Edge generation",
    200,
    admin("GET", "/v1/admin/overview"),
  );
  await step("edge config: read after a report", 200, authorized(EDGE_TOKEN, "GET", edgeConfig));

  const refresh = (body: string, headers = [bearer(EDGE_TOKEN), JSON_TYPE]): StepRequest =>
    request("POST", edgeRefresh, headers, body);

  await step("edge refresh: no credential", 401, request("POST", edgeRefresh, [JSON_TYPE], "{}"));
  await step("edge refresh: wrong token", 401, refresh("{}", [bearer(ORIGIN_TOKEN), JSON_TYPE]));
  await step(
    "edge refresh: no content type",
    400,
    refresh('{"generation":5}', [bearer(EDGE_TOKEN)]),
  );
  await step("edge refresh: invalid JSON", 400, refresh("{"));
  await step("edge refresh: empty object", 400, refresh("{}"));
  await step("edge refresh: a negative generation", 400, refresh('{"generation":-1}'));
  await step("edge refresh: a fractional generation", 400, refresh('{"generation":1.5}'));
  await step("edge refresh: a string generation", 400, refresh('{"generation":"5"}'));
  await step("edge refresh: an unknown field", 400, refresh('{"generation":5,"isolate":"a"}'));
  await step("edge refresh: wrong method", 404, authorized(EDGE_TOKEN, "GET", edgeRefresh));
  await step("edge refresh: a report", 204, refresh('{"generation":5}'));
  await step("edge refresh: an older report", 204, refresh('{"generation":4}'));
  await step("admin: overview shows the Edge refresh", 200, admin("GET", "/v1/admin/overview"));

  rec.advance(301);
  await step(
    "edge config: read after the report went quiet",
    200,
    authorized(EDGE_TOKEN, "GET", edgeConfig),
  );

  // v1 Preview Jobs: authorization

  const clip = v1Job(PUBLIC, "video-1", "video");

  await step("v1 job: no credential", 401, request("PUT", clip, [JSON_TYPE], submission("x")));
  await step("v1 job: read without a credential", 401, request("GET", clip));
  await step("v1 job: a malformed token", 401, putJob("short", clip, "x"));
  await step("v1 job: an unknown token", 401, putJob(UNKNOWN_API_TOKEN, clip, "x"));
  await step("v1 job: a revoked token", 401, putJob("{{revokedToken}}", clip, "x"));
  await step("v1 job: another Space's token", 401, putJob("{{privateToken}}", clip, "x"));
  await step("v1 job: the admin token", 401, putJob(ADMIN_TOKEN, clip, "x"));
  await step(
    "v1 job: a lowercase scheme",
    401,
    request("PUT", clip, [["authorization", "bearer {{publicToken}}"], JSON_TYPE], submission("x")),
  );
  await step(
    "v1 job: an unknown Space",
    404,
    putJob("{{publicToken}}", v1Job("missing", "video-1", "video"), "x"),
  );
  await step(
    "v1 job: an unknown Space without a credential",
    404,
    request("GET", v1Job("missing", "video-1", "video")),
  );
  await step(
    "v1 job: an unknown kind",
    404,
    putJob("{{publicToken}}", v1Job(PUBLIC, "video-1", "audio"), "x"),
  );
  await step(
    "v1 job: an unknown kind without a credential",
    404,
    request("GET", v1Job(PUBLIC, "video-1", "audio")),
  );
  await step("v1 job: wrong method", 404, authorized("{{publicToken}}", "POST", clip));
  await step("v1 job: read before any submission", 404, authorized("{{publicToken}}", "GET", clip));

  // v1 Preview Jobs: the submission body and the capability

  const submit = (body: string, headers = [bearer("{{publicToken}}"), JSON_TYPE]): StepRequest =>
    request("PUT", clip, headers, body);

  await step("v1 job: no content type", 400, submit(submission("x"), [bearer("{{publicToken}}")]));
  await step("v1 job: invalid JSON", 503, submit("{"));
  await step("v1 job: empty body", 503, submit(""));
  await step("v1 job: empty object", 400, submit("{}"));
  await step("v1 job: an empty capability", 400, submit(submission("")));
  await step("v1 job: a capability that is a number", 400, submit('{"sourceCapability":5}'));
  await step("v1 job: an unknown field", 400, submit('{"sourceCapability":"x","note":"y"}'));
  await step("v1 job: a JSON list", 400, submit("[]"));
  await step("v1 job: a capability with one segment", 400, submit(submission("garbage")));
  await step("v1 job: a capability with five segments", 400, submit(submission("v1.k1.a.b.c")));
  await step("v1 job: an unknown version", 400, submit(submission("v2.k1.AAAAAAAAAAAAAAAA.AAAA")));
  await step(
    "v1 job: a key identifier that is not a segment",
    400,
    submit(submission("v1.k 1.AAAAAAAAAAAAAAAA.AAAA")),
  );
  await step("v1 job: an unknown key", 400, submit(submission("v1.k9.AAAAAAAAAAAAAAAA.AAAA")));
  await step("v1 job: an IV of the wrong length", 400, submit(submission("v1.k1.AAAA.AAAA")));
  await step(
    "v1 job: an IV that is not base64url",
    400,
    submit(submission("v1.k1.AAAAAAAAAAAAAAA=.AAAA")),
  );
  await step(
    "v1 job: a ciphertext that is not canonical",
    400,
    submit(submission("v1.k1.AAAAAAAAAAAAAAAA.AAB")),
  );
  await step(
    "v1 job: a ciphertext shorter than its tag",
    400,
    submit(submission("v1.k1.AAAAAAAAAAAAAAAA.AAAA")),
  );
  await step(
    "v1 job: a capability that is too large",
    400,
    submit(submission(`v1.k1.AAAAAAAAAAAAAAAA.${"A".repeat(8_200)}`)),
  );

  const refused = async (name: string, mint: MintSpec): Promise<void> => {
    await step(`v1 job: ${name}`, 400, submit(submission(`{{${mint.variable}}}`)), {
      mint: [mint],
    });
  };

  await refused(
    "a tampered capability",
    jobCapability("tamperedCapability", { sourceId: "video-1" }, { tamper: true }),
  );
  await refused(
    "a capability sealed with another key",
    jobCapability("wrongKeyCapability", { sourceId: "video-1" }, { key: "{{key3}}" }),
  );
  await refused(
    "a capability under a disabled key",
    jobCapability(
      "disabledKeyCapability",
      { sourceId: "video-1" },
      { keyId: "k2", key: "{{key2}}" },
    ),
  );
  await refused(
    "a capability under a key of another Space",
    jobCapability("otherSpaceKeyCapability", { sourceId: "video-1" }, { key: "{{privateKey}}" }),
  );
  await refused(
    "a capability for another Space",
    jobCapability("otherSpaceCapability", { space: PRIVATE, sourceId: "video-1" }),
  );
  await refused(
    "a capability for another source",
    jobCapability("otherSourceCapability", { sourceId: "video-2" }),
  );
  await refused(
    "a capability for another kind",
    jobCapability("otherKindCapability", { sourceId: "video-1", kind: "pdf" }),
  );
  await refused(
    "an expired capability",
    jobCapability("expiredCapability", {
      sourceId: "video-1",
      issuedSecondsAgo: 600,
      lifetimeSeconds: 300,
    }),
  );
  await refused(
    "a capability that expires this second",
    jobCapability("justExpiredCapability", {
      sourceId: "video-1",
      issuedSecondsAgo: 60,
      lifetimeSeconds: 60,
    }),
  );
  await refused(
    "a capability issued in the future",
    jobCapability("futureCapability", { sourceId: "video-1", issuedSecondsAgo: -30 }),
  );
  await refused(
    "a capability for a locator outside the allowed origins",
    jobCapability("foreignCapability", {
      sourceId: "video-1",
      locator: "https://evil.example.org/clip.mp4",
    }),
  );
  await refused(
    "a capability for a locator outside the allowed path",
    jobCapability("outsidePathCapability", {
      sourceId: "video-1",
      locator: "https://media.example.com/other/clip.mp4",
    }),
  );
  await refused(
    "a capability for a locator that escapes the allowed path",
    jobCapability("escapingCapability", {
      sourceId: "video-1",
      locator: "https://media.example.com/allowed/../other/clip.mp4",
    }),
  );
  await step(
    "v1 job: a capability with another purpose",
    400,
    submit(submission("{{imageCapability}}")),
    {
      mint: [
        {
          variable: "imageCapability",
          keyId: "k1",
          key: "{{key1}}",
          claims: {
            space_id: PUBLIC,
            source_id: "video-1",
            purpose: "image_source",
            iat: rec.nextSeconds - 5,
            exp: rec.nextSeconds + 600,
            locator: "https://uploads.example.com/originals/clip.mp4",
          },
        },
      ],
    },
  );

  // v1 Preview Jobs: one job from submission to ready

  await step("v1 job: created", 202, submit(submission("{{clipCapability}}")), {
    mint: [jobCapability("clipCapability", { sourceId: "video-1" })],
  });
  await step("v1 job: submitted again", 202, submit(submission("{{clipCapability}}")));
  await step(
    "v1 job: submitted again with a fresh capability",
    202,
    submit(submission("{{clipCapabilityTwo}}")),
    {
      mint: [jobCapability("clipCapabilityTwo", { sourceId: "video-1" })],
    },
  );
  await step("v1 job: read while pending", 202, authorized("{{publicToken}}", "GET", clip));
  await step("v1 job: HEAD while pending", 202, authorized("{{publicToken}}", "HEAD", clip));
  await step(
    "v1 job: read with a trailing slash",
    404,
    authorized("{{publicToken}}", "GET", `${clip}/`),
  );
  await step(
    "v1 job: read the other kind of the same source",
    404,
    authorized("{{publicToken}}", "GET", v1Job(PUBLIC, "video-1", "pdf")),
  );
  await step(
    "admin: public Space detail after a token was used",
    200,
    admin("GET", `/v1/admin/spaces/${PUBLIC}`),
  );

  const videoClaim = "/internal/v1/executors/video/claim";
  const pdfClaim = "/internal/v1/executors/pdf/claim";

  await step("claim: no credential", 401, request("POST", videoClaim));
  await step("claim: the other Executor's token", 401, authorized(PDF_TOKEN, "POST", videoClaim));
  await step("claim: an API token", 401, authorized("{{publicToken}}", "POST", videoClaim));
  await step(
    "claim: an unknown kind",
    401,
    authorized(VIDEO_TOKEN, "POST", "/internal/v1/executors/audio/claim"),
  );
  await step("claim: wrong method", 404, authorized(VIDEO_TOKEN, "GET", videoClaim));
  await step("claim: nothing of this kind", 204, authorized(PDF_TOKEN, "POST", pdfClaim));
  await step("claim: the video job", 200, authorized(VIDEO_TOKEN, "POST", videoClaim), {
    captures: claimed("clipAttempt"),
  });
  await step("claim: nothing left", 204, authorized(VIDEO_TOKEN, "POST", videoClaim));
  await step("v1 job: read while processing", 202, authorized("{{publicToken}}", "GET", clip));
  await step("v1 job: submitted while processing", 202, submit(submission("{{clipCapability}}")));

  const heartbeat = executor("video", PUBLIC, "video-1", "heartbeat");
  const complete = executor("video", PUBLIC, "video-1", "complete");
  const fail = executor("video", PUBLIC, "video-1", "fail");
  const beat = { processingToken: "{{clipAttempt}}" };

  await step(
    "heartbeat: no credential",
    401,
    request("POST", heartbeat, [JSON_TYPE], JSON.stringify(beat)),
  );
  await step(
    "heartbeat: the other Executor's token",
    401,
    authorized(PDF_TOKEN, "POST", heartbeat, beat),
  );
  await step(
    "heartbeat: an unknown kind",
    401,
    authorized(VIDEO_TOKEN, "POST", executor("audio", PUBLIC, "video-1", "heartbeat"), beat),
  );
  await step(
    "heartbeat: no content type",
    400,
    request("POST", heartbeat, [bearer(VIDEO_TOKEN)], JSON.stringify(beat)),
  );
  await step(
    "heartbeat: invalid JSON",
    400,
    request("POST", heartbeat, [bearer(VIDEO_TOKEN), JSON_TYPE], "{"),
  );
  await step("heartbeat: empty object", 400, authorized(VIDEO_TOKEN, "POST", heartbeat, {}));
  await step(
    "heartbeat: an unknown field",
    400,
    authorized(VIDEO_TOKEN, "POST", heartbeat, { ...beat, progress: 0.5 }),
  );
  await step(
    "heartbeat: another attempt's token",
    409,
    authorized(VIDEO_TOKEN, "POST", heartbeat, { processingToken: STRANGER }),
  );
  await step(
    "heartbeat: a job that does not exist",
    409,
    authorized(VIDEO_TOKEN, "POST", executor("video", PUBLIC, "video-9", "heartbeat"), beat),
  );
  await step("heartbeat: accepted", 204, authorized(VIDEO_TOKEN, "POST", heartbeat, beat));
  await step("heartbeat: wrong method", 404, authorized(VIDEO_TOKEN, "PUT", heartbeat, beat));

  const completion = {
    processingToken: "{{clipAttempt}}",
    masterKey: await buildMasterPreviewKey(PUBLIC, "video-1", "video"),
    width: 1_920,
    height: 1_080,
    format: "webp",
    objectEtag: '"9b2cf535f27731c974343645a3985328"',
  };

  await step("complete: no credential", 401, request("POST", complete, [JSON_TYPE], "{}"));
  await step(
    "complete: the other Executor's token",
    401,
    authorized(PDF_TOKEN, "POST", complete, completion),
  );
  await step(
    "complete: no content type",
    400,
    request("POST", complete, [bearer(VIDEO_TOKEN)], JSON.stringify(completion)),
  );
  await step("complete: empty object", 400, authorized(VIDEO_TOKEN, "POST", complete, {}));
  await step(
    "complete: a fractional width",
    400,
    authorized(VIDEO_TOKEN, "POST", complete, { ...completion, width: 1_920.5 }),
  );
  await step(
    "complete: another format",
    400,
    authorized(VIDEO_TOKEN, "POST", complete, { ...completion, format: "png" }),
  );
  await step(
    "complete: no object tag",
    400,
    authorized(VIDEO_TOKEN, "POST", complete, { ...completion, objectEtag: undefined }),
  );
  await step(
    "complete: an unknown field",
    400,
    authorized(VIDEO_TOKEN, "POST", complete, { ...completion, pages: 3 }),
  );
  await step(
    "complete: another master key",
    400,
    authorized(VIDEO_TOKEN, "POST", complete, {
      ...completion,
      masterKey: "masters/v1/acme-public/other/video.webp",
    }),
  );
  await step(
    "complete: another attempt's token",
    409,
    authorized(VIDEO_TOKEN, "POST", complete, { ...completion, processingToken: STRANGER }),
  );

  rec.advance(16 * 60);
  await step(
    "heartbeat: accepted after the lease ran out",
    204,
    authorized(VIDEO_TOKEN, "POST", heartbeat, beat),
  );
  await step(
    "claim: a job past its lease is not handed out again",
    204,
    authorized(VIDEO_TOKEN, "POST", videoClaim),
  );
  await step("complete: accepted", 204, authorized(VIDEO_TOKEN, "POST", complete, completion));
  await step("complete: sent again", 409, authorized(VIDEO_TOKEN, "POST", complete, completion));
  await step("heartbeat: after completion", 409, authorized(VIDEO_TOKEN, "POST", heartbeat, beat));
  await step(
    "fail: after completion",
    409,
    authorized(VIDEO_TOKEN, "POST", fail, { ...beat, retryable: true }),
  );
  await step("v1 job: read when ready", 200, authorized("{{publicToken}}", "GET", clip));
  await step("v1 job: HEAD when ready", 200, authorized("{{publicToken}}", "HEAD", clip));
  await step("v1 job: submitted when ready", 200, submit(submission("{{clipCapabilityThree}}")), {
    mint: [jobCapability("clipCapabilityThree", { sourceId: "video-1" })],
  });
  await step("v1 job: an invalid submission when ready", 400, submit(submission("garbage")));

  // v1 Preview Jobs: retries, exhaustion, and a new execution cycle

  const flaky = v1Job(PUBLIC, "video-2", "video");
  const flakyFail = executor("video", PUBLIC, "video-2", "fail");
  const flakyHeartbeat = executor("video", PUBLIC, "video-2", "heartbeat");

  const claimVideo = async (name: string, variable: string): Promise<void> => {
    await step(name, 200, authorized(VIDEO_TOKEN, "POST", videoClaim), {
      captures: claimed(variable),
    });
  };

  const claimPdf = async (name: string, variable: string): Promise<void> => {
    await step(name, 200, authorized(PDF_TOKEN, "POST", pdfClaim), { captures: claimed(variable) });
  };

  await step(
    "retry: a job is created",
    202,
    putJob("{{publicToken}}", flaky, "{{flakyCapability}}"),
    {
      mint: [jobCapability("flakyCapability", { sourceId: "video-2" })],
    },
  );
  await claimVideo("retry: first attempt", "flakyOne");

  await step("fail: no credential", 401, request("POST", flakyFail, [JSON_TYPE], "{}"));
  await step("fail: the other Executor's token", 401, authorized(PDF_TOKEN, "POST", flakyFail, {}));
  await step(
    "fail: an unknown kind",
    401,
    authorized(VIDEO_TOKEN, "POST", executor("audio", PUBLIC, "video-2", "fail"), {}),
  );
  await step("fail: empty object", 400, authorized(VIDEO_TOKEN, "POST", flakyFail, {}));
  await step(
    "fail: no content type",
    400,
    request("POST", flakyFail, [bearer(VIDEO_TOKEN)], '{"processingToken":"x","retryable":true}'),
  );
  await step(
    "fail: retryable is a string",
    400,
    authorized(VIDEO_TOKEN, "POST", flakyFail, {
      processingToken: "{{flakyOne}}",
      retryable: "yes",
    }),
  );
  await step(
    "fail: an unknown code",
    400,
    authorized(VIDEO_TOKEN, "POST", flakyFail, {
      processingToken: "{{flakyOne}}",
      retryable: false,
      code: "out_of_coffee",
    }),
  );
  await step(
    "fail: an unknown field",
    400,
    authorized(VIDEO_TOKEN, "POST", flakyFail, {
      processingToken: "{{flakyOne}}",
      retryable: true,
      message: "x",
    }),
  );
  await step(
    "fail: another attempt's token",
    409,
    authorized(VIDEO_TOKEN, "POST", flakyFail, { processingToken: STRANGER, retryable: true }),
  );
  await step("fail: wrong method", 404, authorized(VIDEO_TOKEN, "GET", flakyFail));

  const retryDelays = [60, 300, 1_800, 7_200];
  const attempts = ["flakyOne", "flakyTwo", "flakyThree", "flakyFour", "flakyFive"];
  for (const [index, attempt] of attempts.entries()) {
    const number = index + 1;
    if (index > 0) await claimVideo(`retry: attempt ${number}`, attempt);

    const failedAt = rec.nextSeconds;
    await step(
      `retry: attempt ${number} fails`,
      204,
      authorized(VIDEO_TOKEN, "POST", flakyFail, {
        processingToken: `{{${attempt}}}`,
        retryable: true,
      }),
    );
    const delay = retryDelays[index];
    if (delay === undefined) break;

    await step(
      `retry: pending after attempt ${number}`,
      202,
      authorized("{{publicToken}}", "GET", flaky),
    );
    if (index === 0) {
      await step(
        "retry: the failed attempt's token is spent",
        409,
        authorized(VIDEO_TOKEN, "POST", flakyHeartbeat, { processingToken: "{{flakyOne}}" }),
      );
    }
    // One second short of the retry time, then the next claim lands exactly on it.
    rec.advance(failedAt + delay - 1 - rec.nextSeconds);
    await step(
      `retry: not due after attempt ${number}`,
      204,
      authorized(VIDEO_TOKEN, "POST", videoClaim),
    );
  }

  await step("retry: failed after five attempts", 200, authorized("{{publicToken}}", "GET", flaky));
  await step("retry: nothing to claim", 204, authorized(VIDEO_TOKEN, "POST", videoClaim));
  await step(
    "retry: a submission starts a new cycle",
    202,
    putJob("{{publicToken}}", flaky, "{{flakyCapabilityTwo}}"),
    { mint: [jobCapability("flakyCapabilityTwo", { sourceId: "video-2" })] },
  );
  await claimVideo("retry: first attempt of the second cycle", "flakySix");
  await step(
    "retry: a failure that cannot be retried",
    204,
    authorized(VIDEO_TOKEN, "POST", flakyFail, {
      processingToken: "{{flakySix}}",
      retryable: false,
      code: "source_corrupt",
    }),
  );
  await step("retry: failed for good", 200, authorized("{{publicToken}}", "GET", flaky));
  await step(
    "retry: a submission does not revive it",
    200,
    putJob("{{publicToken}}", flaky, "{{flakyCapabilityThree}}"),
    { mint: [jobCapability("flakyCapabilityThree", { sourceId: "video-2" })] },
  );

  // Every failure code an Executor may report, on PDF jobs claimed oldest first.

  const failureCodes = [
    "source_expired",
    "attempts_exhausted",
    "source_missing",
    "unsupported_media",
    "source_too_large",
    "pdf_password_protected",
    "configuration_error",
    "internal_invariant",
    undefined,
  ] as const;

  for (const index of failureCodes.keys()) {
    await step(
      `failure codes: document ${index} is submitted`,
      202,
      putJob(
        "{{publicToken}}",
        v1Job(PUBLIC, `document-${index}`, "pdf"),
        `{{documentCapability${index}}}`,
      ),
      {
        mint: [
          jobCapability(`documentCapability${index}`, {
            sourceId: `document-${index}`,
            kind: "pdf",
            locator: `https://media.example.com/allowed/documents/${index}.pdf`,
          }),
        ],
      },
    );
  }
  for (const [index, code] of failureCodes.entries()) {
    const label = code ?? "no code";
    await claimPdf(`failure codes: document ${index} is claimed`, `documentAttempt${index}`);
    await step(
      `failure codes: ${label}`,
      204,
      authorized(PDF_TOKEN, "POST", executor("pdf", PUBLIC, `document-${index}`, "fail"), {
        processingToken: `{{documentAttempt${index}}}`,
        retryable: false,
        code,
      }),
    );
    await step(
      `failure codes: read after ${label}`,
      200,
      authorized("{{publicToken}}", "GET", v1Job(PUBLIC, `document-${index}`, "pdf")),
    );
  }
  await step("failure codes: nothing left", 204, authorized(PDF_TOKEN, "POST", pdfClaim));

  // A PDF job, with a Source ID that needs encoding

  const report = v1Job(PUBLIC, "reports/Q3 summary~v2.pdf", "pdf");
  const reportKey = await buildMasterPreviewKey(PUBLIC, "reports/Q3 summary~v2.pdf", "pdf");

  await step("pdf job: created", 202, putJob("{{publicToken}}", report, "{{reportCapability}}"), {
    mint: [
      jobCapability("reportCapability", {
        sourceId: "reports/Q3 summary~v2.pdf",
        kind: "pdf",
        locator: "https://media.example.com/allowed/reports/Q3%20summary.pdf?version=2",
      }),
    ],
  });
  await step(
    "pdf job: read with lowercase escapes and a query",
    202,
    authorized(
      "{{publicToken}}",
      "GET",
      `/v1/spaces/${PUBLIC}/sources/reports%2fQ3%20summary%7ev2.pdf/previews/pdf?wait=1`,
    ),
  );
  await step(
    "pdf job: read with an unencoded slash",
    404,
    authorized(
      "{{publicToken}}",
      "GET",
      `/v1/spaces/${PUBLIC}/sources/reports/Q3%20summary~v2.pdf/previews/pdf`,
    ),
  );
  await step(
    "pdf job: the video Executor finds nothing",
    204,
    authorized(VIDEO_TOKEN, "POST", videoClaim),
  );
  await claimPdf("pdf job: claimed", "reportAttempt");
  await step(
    "pdf job: completed on the video route",
    401,
    authorized(
      PDF_TOKEN,
      "POST",
      executor("video", PUBLIC, "reports/Q3 summary~v2.pdf", "complete"),
      {},
    ),
  );
  await step(
    "pdf job: completed",
    204,
    authorized(
      PDF_TOKEN,
      "POST",
      executor("pdf", PUBLIC, "reports/Q3 summary~v2.pdf", "complete"),
      {
        processingToken: "{{reportAttempt}}",
        masterKey: reportKey,
        width: 0,
        height: -1,
        format: "webp",
        objectEtag: "",
      },
    ),
  );
  await step("pdf job: read when ready", 200, authorized("{{publicToken}}", "GET", report));

  // Claims Control settles itself

  const shortLived = v1Job(PUBLIC, "video-3", "video");

  await step(
    "expiry: a job under a short capability",
    202,
    putJob("{{publicToken}}", shortLived, "{{shortCapability}}"),
    {
      mint: [jobCapability("shortCapability", { sourceId: "video-3", lifetimeSeconds: 120 })],
    },
  );
  rec.advance(200);
  await step(
    "expiry: read before any claim",
    202,
    authorized("{{publicToken}}", "GET", shortLived),
  );
  await step("expiry: the claim finds nothing", 204, authorized(VIDEO_TOKEN, "POST", videoClaim));
  await step("expiry: failed as expired", 200, authorized("{{publicToken}}", "GET", shortLived));
  await step(
    "expiry: the old capability is refused",
    400,
    putJob("{{publicToken}}", shortLived, "{{shortCapability}}"),
  );
  await step(
    "expiry: a fresh capability starts a new cycle",
    202,
    putJob("{{publicToken}}", shortLived, "{{shortCapabilityTwo}}"),
    { mint: [jobCapability("shortCapabilityTwo", { sourceId: "video-3" })] },
  );

  await step(
    "claim faults: a job under a key that is then disabled",
    202,
    putJob("{{publicToken}}", v1Job(PUBLIC, "video-4", "video"), "{{disabledLaterCapability}}"),
    {
      mint: [
        jobCapability(
          "disabledLaterCapability",
          { sourceId: "video-4" },
          { keyId: "K".repeat(64), key: "{{key3}}" },
        ),
      ],
    },
  );
  await step(
    "claim faults: the key is disabled",
    200,
    admin("POST", `${publicKeys}/${"K".repeat(64)}/disable`),
  );
  await claimVideo(
    "claim faults: the new cycle of the expired job is claimed first",
    "shortAttempt",
  );
  await step(
    "claim faults: a capability whose key is gone",
    409,
    authorized(VIDEO_TOKEN, "POST", videoClaim),
  );
  await step(
    "claim faults: read after the key was disabled",
    200,
    authorized("{{publicToken}}", "GET", v1Job(PUBLIC, "video-4", "video")),
  );

  await step(
    "claim faults: an origin is added",
    200,
    admin("PUT", policyTarget, {
      ...PUBLIC_POLICY_WITH_CDN,
      allowedSourceOrigins: [
        ...PUBLIC_POLICY_WITH_CDN.allowedSourceOrigins,
        { origin: "https://extra.example.com:8443" },
      ],
    }),
  );
  await step(
    "claim faults: a job on the new origin",
    202,
    putJob("{{publicToken}}", v1Job(PUBLIC, "video-5", "video"), "{{extraCapability}}"),
    {
      mint: [
        jobCapability("extraCapability", {
          sourceId: "video-5",
          locator: "https://extra.example.com:8443/clip.mp4",
        }),
      ],
    },
  );
  await step(
    "claim faults: the origin is removed",
    200,
    admin("PUT", policyTarget, PUBLIC_POLICY_WITH_CDN),
  );
  await step(
    "claim faults: a locator the policy no longer allows",
    409,
    authorized(VIDEO_TOKEN, "POST", videoClaim),
  );
  await step(
    "claim faults: read after the origin was removed",
    200,
    authorized("{{publicToken}}", "GET", v1Job(PUBLIC, "video-5", "video")),
  );

  // v2 Preview Jobs: resolver sources

  const resolved = v2Job(PUBLIC, "files/clip.mp4", "video");

  await step("v2 job: no credential", 401, request("PUT", resolved, [JSON_TYPE], "{}"));
  await step("v2 job: read without a credential", 401, request("GET", resolved));
  await step("v2 job: a revoked token", 401, authorized("{{revokedToken}}", "PUT", resolved, {}));
  await step(
    "v2 job: another Space's token",
    401,
    authorized("{{privateToken}}", "PUT", resolved, {}),
  );
  await step(
    "v2 job: an unknown Space",
    404,
    authorized("{{publicToken}}", "PUT", v2Job("missing", "files/clip.mp4", "video"), {}),
  );
  await step(
    "v2 job: an unknown kind",
    404,
    authorized("{{publicToken}}", "PUT", v2Job(PUBLIC, "files/clip.mp4", "audio"), {}),
  );
  await step(
    "v2 job: an unknown kind without a credential",
    404,
    request("GET", v2Job(PUBLIC, "files/clip.mp4", "audio")),
  );
  await step(
    "v2 job: a source that names no resolver",
    404,
    authorized("{{publicToken}}", "PUT", v2Job(PUBLIC, "video-1", "video"), {}),
  );
  await step(
    "v2 job: an unknown resolver",
    404,
    authorized("{{publicToken}}", "PUT", v2Job(PUBLIC, "nope/clip.mp4", "video"), {}),
  );
  await step(
    "v2 job: a reference with too many segments",
    404,
    authorized("{{publicToken}}", "PUT", v2Job(PUBLIC, "files/a/clip.mp4", "video"), {}),
  );
  await step(
    "v2 job: a reference value that is not allowed",
    404,
    authorized("{{publicToken}}", "PUT", v2Job(PUBLIC, "hosted/c/clip.mp4", "video"), {}),
  );
  await step(
    "v2 job: an unencoded reference",
    404,
    authorized(
      "{{publicToken}}",
      "PUT",
      `/v2/spaces/${PUBLIC}/sources/files/clip.mp4/previews/video`,
      {},
    ),
  );
  await step(
    "v2 job: no content type",
    400,
    request("PUT", resolved, [bearer("{{publicToken}}")], "{}"),
  );
  await step(
    "v2 job: invalid JSON",
    400,
    request("PUT", resolved, [bearer("{{publicToken}}"), JSON_TYPE], "{"),
  );
  await step(
    "v2 job: a body with a field",
    400,
    authorized("{{publicToken}}", "PUT", resolved, { sourceCapability: "x" }),
  );
  await step(
    "v2 job: a JSON list",
    400,
    request("PUT", resolved, [bearer("{{publicToken}}"), JSON_TYPE], "[]"),
  );
  await step("v2 job: wrong method", 404, authorized("{{publicToken}}", "POST", resolved, {}));
  await step(
    "v2 job: read before any submission",
    404,
    authorized("{{publicToken}}", "GET", resolved),
  );
  await step(
    "v2 job: read a source that names no resolver",
    404,
    authorized("{{publicToken}}", "GET", v2Job(PUBLIC, "video-1", "video")),
  );
  await step("v2 job: created", 202, authorized("{{publicToken}}", "PUT", resolved, {}));
  await step("v2 job: submitted again", 202, authorized("{{publicToken}}", "PUT", resolved, {}));
  await step("v2 job: read while pending", 202, authorized("{{publicToken}}", "GET", resolved));
  await step(
    "v2 job: read through the v1 route",
    202,
    authorized("{{publicToken}}", "GET", v1Job(PUBLIC, "files/clip.mp4", "video")),
  );
  await step(
    "v2 job: a hostname placeholder",
    202,
    authorized("{{publicToken}}", "PUT", v2Job(PUBLIC, "hosted/b/Clip_One.v2.mp4", "video"), {}),
  );
  await step(
    "v2 job: a source to remove the resolver of",
    202,
    authorized("{{publicToken}}", "PUT", v2Job(PUBLIC, "temporary/gone.mp4", "video"), {}),
  );
  await claimVideo("v2 job: claimed with a template locator", "resolvedAttempt");
  await step(
    "v2 job: completed",
    204,
    authorized(VIDEO_TOKEN, "POST", executor("video", PUBLIC, "files/clip.mp4", "complete"), {
      processingToken: "{{resolvedAttempt}}",
      masterKey: await buildMasterPreviewKey(PUBLIC, "files/clip.mp4", "video"),
      width: 640,
      height: 360,
      format: "webp",
      objectEtag: '"etag"',
    }),
  );
  await step("v2 job: read when ready", 200, authorized("{{publicToken}}", "GET", resolved));
  await step(
    "v2 job: submitted when ready",
    200,
    authorized("{{publicToken}}", "PUT", resolved, {}),
  );
  await claimVideo("v2 job: claimed with a hostname placeholder", "hostedAttempt");

  await step("admin: delete a resolver", 200, admin("DELETE", `${publicResolvers}/temporary`));
  await step("admin: delete it again", 404, admin("DELETE", `${publicResolvers}/temporary`));
  await step(
    "admin: delete a resolver of an unknown Space",
    404,
    admin("DELETE", "/v1/admin/spaces/missing/resolvers/files"),
  );
  await step(
    "v2 job: claimed after its resolver was removed",
    409,
    authorized(VIDEO_TOKEN, "POST", videoClaim),
  );
  await step(
    "v2 job: still readable after its resolver was removed",
    200,
    authorized("{{publicToken}}", "GET", v2Job(PUBLIC, "temporary/gone.mp4", "video")),
  );
  await step(
    "v2 job: not submittable after its resolver was removed",
    404,
    authorized("{{publicToken}}", "PUT", v2Job(PUBLIC, "temporary/gone.mp4", "video"), {}),
  );

  const stored = v2Job(PRIVATE, "store/tenant-a/annual-report.pdf", "pdf");

  await step("v2 job: an s3 source", 202, authorized("{{privateToken}}", "PUT", stored, {}));
  await step(
    "v2 job: an s3 source on a virtual-hosted bucket",
    202,
    authorized("{{privateToken}}", "PUT", v2Job(PRIVATE, "vhost/scan.pdf", "pdf"), {}),
  );
  await step(
    "v2 job: a loopback template source",
    202,
    authorized("{{privateToken}}", "PUT", v2Job(PRIVATE, "loopback/local.pdf", "pdf"), {}),
  );
  await claimPdf("v2 job: claimed with a presigned path-style locator", "storedAttempt");
  await claimPdf("v2 job: claimed with a presigned virtual-hosted locator", "vhostAttempt");
  await claimPdf("v2 job: claimed with a loopback locator", "loopbackAttempt");
  await step("v2 job: read while processing", 202, authorized("{{privateToken}}", "GET", stored));

  // Source purge

  const purge = (version: string, space: string, sourceId: string): string =>
    `/${version}/spaces/${space}/sources/${source(sourceId)}/purge`;

  await step("purge: no credential", 401, request("POST", purge("v1", PUBLIC, "video-1")));
  await step(
    "purge: a revoked token",
    401,
    authorized("{{revokedToken}}", "POST", purge("v1", PUBLIC, "video-1")),
  );
  await step(
    "purge: an unknown Space",
    404,
    authorized("{{publicToken}}", "POST", purge("v1", "missing", "video-1")),
  );
  await step(
    "purge: wrong method",
    404,
    authorized("{{publicToken}}", "GET", purge("v1", PUBLIC, "video-1")),
  );
  await step(
    "purge: the Media Store cannot be reached",
    503,
    authorized("{{publicToken}}", "POST", purge("v1", PUBLIC, "video-1")),
  );
  await step(
    "purge: the job is gone all the same",
    404,
    authorized("{{publicToken}}", "GET", clip),
  );
  await step(
    "purge v2: no credential",
    401,
    request("POST", purge("v2", PUBLIC, "files/clip.mp4")),
  );
  await step(
    "purge v2: an unknown Space",
    404,
    authorized("{{publicToken}}", "POST", purge("v2", "missing", "files/clip.mp4")),
  );
  await step(
    "purge v2: a source that names no resolver",
    404,
    authorized("{{publicToken}}", "POST", purge("v2", PUBLIC, "video-2")),
  );
  await step(
    "purge v2: wrong method",
    404,
    authorized("{{publicToken}}", "PUT", purge("v2", PUBLIC, "files/clip.mp4")),
  );
  await step(
    "purge v2: the Media Store cannot be reached",
    503,
    authorized("{{publicToken}}", "POST", purge("v2", PUBLIC, "files/clip.mp4")),
  );
  await step(
    "purge v2: the job is gone all the same",
    404,
    authorized("{{publicToken}}", "GET", resolved),
  );
  await step(
    "purge v2: a source whose resolver was removed",
    503,
    authorized("{{publicToken}}", "POST", purge("v2", PUBLIC, "temporary/gone.mp4")),
  );

  // Resolve

  const origin = (target: string, body: Sent): StepRequest =>
    authorized(ORIGIN_TOKEN, "POST", target, body);
  const resolveTarget = "/internal/v2/resolve";
  const filesReference = { spaceId: PUBLIC, resolverId: "files", reference: ["clip.mp4"] };

  await step(
    "resolve: no credential",
    401,
    request("POST", resolveTarget, [JSON_TYPE], JSON.stringify(filesReference)),
  );
  await step(
    "resolve: the Edge config token",
    401,
    authorized(EDGE_TOKEN, "POST", resolveTarget, filesReference),
  );
  await step(
    "resolve: an API token",
    401,
    authorized("{{publicToken}}", "POST", resolveTarget, filesReference),
  );
  await step("resolve: wrong method", 404, authorized(ORIGIN_TOKEN, "GET", resolveTarget));
  await step(
    "resolve: no content type",
    400,
    request("POST", resolveTarget, [bearer(ORIGIN_TOKEN)], JSON.stringify(filesReference)),
  );
  await step(
    "resolve: invalid JSON",
    400,
    request("POST", resolveTarget, [bearer(ORIGIN_TOKEN), JSON_TYPE], "{"),
  );
  await step("resolve: empty object", 400, origin(resolveTarget, {}));
  await step(
    "resolve: an empty reference",
    400,
    origin(resolveTarget, { ...filesReference, reference: [] }),
  );
  await step(
    "resolve: an empty segment",
    400,
    origin(resolveTarget, { ...filesReference, reference: [""] }),
  );
  await step(
    "resolve: a reference that is a string",
    400,
    origin(resolveTarget, { ...filesReference, reference: "clip.mp4" }),
  );
  await step(
    "resolve: an unknown field",
    400,
    origin(resolveTarget, { ...filesReference, width: 320 }),
  );
  await step(
    "resolve: an unknown Space",
    404,
    origin(resolveTarget, { ...filesReference, spaceId: "missing" }),
  );
  await step(
    "resolve: an unknown resolver",
    404,
    origin(resolveTarget, { ...filesReference, resolverId: "missing" }),
  );
  await step(
    "resolve: a removed resolver",
    404,
    origin(resolveTarget, { ...filesReference, resolverId: "temporary" }),
  );
  await step(
    "resolve: a reference with too many segments",
    404,
    origin(resolveTarget, { ...filesReference, reference: ["a", "clip.mp4"] }),
  );
  await step(
    "resolve: a reference value that is not allowed",
    404,
    origin(resolveTarget, { spaceId: PUBLIC, resolverId: "hosted", reference: ["c", "clip.mp4"] }),
  );
  await step(
    "resolve: a segment outside the reference grammar",
    404,
    origin(resolveTarget, { ...filesReference, reference: ["summer clip #1?.mp4"] }),
  );
  await step(
    "resolve: a dot segment",
    404,
    origin(resolveTarget, { ...filesReference, reference: [".."] }),
  );
  await step("resolve: a template", 200, origin(resolveTarget, filesReference));
  await step(
    "resolve: a template with a hostname placeholder",
    200,
    origin(resolveTarget, {
      spaceId: PUBLIC,
      resolverId: "hosted",
      reference: ["a", "Summer_Clip-1.final.mp4"],
    }),
  );
  await step(
    "resolve: a template with an allowed path value",
    200,
    origin(resolveTarget, { spaceId: PUBLIC, resolverId: "nested", reference: ["y", "clip.mp4"] }),
  );
  await step(
    "resolve: a path-style s3 reference",
    200,
    origin(resolveTarget, {
      spaceId: PRIVATE,
      resolverId: "store",
      reference: ["tenant-a", "annual-report.pdf"],
    }),
  );
  await step(
    "resolve: a virtual-hosted s3 reference",
    200,
    origin(resolveTarget, { spaceId: PRIVATE, resolverId: "vhost", reference: ["scan.v2.pdf"] }),
  );
  await step(
    "resolve: an s3 reference with too few segments",
    404,
    origin(resolveTarget, {
      spaceId: PRIVATE,
      resolverId: "store",
      reference: ["annual-report.pdf"],
    }),
  );

  // Optimize

  const optimizeTarget = "/internal/v2/optimize";
  const located = {
    spaceId: PUBLIC,
    input: { type: "located", sourceUrl: "https://uploads.example.com/originals/photo.jpg" },
    width: 640,
    quality: 75,
  };

  await step(
    "optimize: no credential",
    401,
    request("POST", optimizeTarget, [JSON_TYPE], JSON.stringify(located)),
  );
  await step(
    "optimize: the admin token",
    401,
    authorized(ADMIN_TOKEN, "POST", optimizeTarget, located),
  );
  await step("optimize: wrong method", 404, authorized(ORIGIN_TOKEN, "GET", optimizeTarget));
  await step(
    "optimize: no content type",
    400,
    request("POST", optimizeTarget, [bearer(ORIGIN_TOKEN)], JSON.stringify(located)),
  );
  await step(
    "optimize: invalid JSON",
    400,
    request("POST", optimizeTarget, [bearer(ORIGIN_TOKEN), JSON_TYPE], "{"),
  );
  await step("optimize: empty object", 400, origin(optimizeTarget, {}));
  await step("optimize: a width of zero", 400, origin(optimizeTarget, { ...located, width: 0 }));
  await step(
    "optimize: a fractional width",
    400,
    origin(optimizeTarget, { ...located, width: 0.5 }),
  );
  await step(
    "optimize: a quality above one hundred",
    400,
    origin(optimizeTarget, { ...located, quality: 101 }),
  );
  await step(
    "optimize: an unknown input type",
    400,
    origin(optimizeTarget, { ...located, input: { type: "upload" } }),
  );
  await step(
    "optimize: an input with a field of another type",
    400,
    origin(optimizeTarget, { ...located, input: { ...located.input, kind: "video" } }),
  );
  await step(
    "optimize: an unknown field",
    400,
    origin(optimizeTarget, { ...located, format: "avif" }),
  );
  await step(
    "optimize: an unknown Space",
    404,
    origin(optimizeTarget, { ...located, spaceId: "missing" }),
  );
  await step(
    "optimize: a locator outside the allowed origins",
    403,
    origin(optimizeTarget, {
      ...located,
      input: { type: "located", sourceUrl: "https://evil.example.org/photo.jpg" },
    }),
  );
  await step(
    "optimize: a locator that is not a URL",
    403,
    origin(optimizeTarget, { ...located, input: { type: "located", sourceUrl: "photo.jpg" } }),
  );
  await step(
    "optimize: an http locator",
    403,
    origin(optimizeTarget, {
      ...located,
      input: { type: "located", sourceUrl: "http://uploads.example.com/photo.jpg" },
    }),
  );
  await step(
    "optimize: a locator too long to be one",
    403,
    origin(optimizeTarget, {
      ...located,
      input: { type: "located", sourceUrl: `https://uploads.example.com/${"a".repeat(4100)}` },
    }),
  );
  await step(
    "optimize: a located source, imgproxy unreachable",
    502,
    origin(optimizeTarget, located),
  );
  await step(
    "optimize: a quality the Space does not list is not Control's to refuse",
    502,
    origin(optimizeTarget, { ...located, quality: 1 }),
  );
  await step(
    "optimize: a Master Preview, imgproxy unreachable",
    502,
    origin(optimizeTarget, {
      ...located,
      input: { type: "master", sourceId: "video-1", kind: "video" },
    }),
  );
  await step(
    "optimize: a Master Preview of an unknown kind",
    400,
    origin(optimizeTarget, {
      ...located,
      input: { type: "master", sourceId: "video-1", kind: "audio" },
    }),
  );
  await step(
    "optimize: a resolved source, imgproxy unreachable",
    502,
    origin(optimizeTarget, {
      ...located,
      input: { type: "resolved", resolverId: "files", reference: ["photo.jpg"] },
    }),
  );
  await step(
    "optimize: a resolved s3 source, imgproxy unreachable",
    502,
    origin(optimizeTarget, {
      ...located,
      spaceId: PRIVATE,
      quality: 80,
      input: { type: "resolved", resolverId: "store", reference: ["tenant-a", "photo.jpg"] },
    }),
  );
  await step(
    "optimize: an unknown resolver",
    404,
    origin(optimizeTarget, {
      ...located,
      input: { type: "resolved", resolverId: "missing", reference: ["photo.jpg"] },
    }),
  );
  await step(
    "optimize: a reference that does not fit",
    404,
    origin(optimizeTarget, {
      ...located,
      input: { type: "resolved", resolverId: "files", reference: ["a", "b"] },
    }),
  );

  // Decommissioning a Space

  const RETIRED = "acme-retired";
  const retired = `/v1/admin/spaces/${RETIRED}`;

  await step(
    "decommission: a Space to retire",
    201,
    admin("POST", "/v1/admin/spaces", { ...PUBLIC_SPACE, id: RETIRED }),
  );
  await step(
    "decommission: its resolver",
    201,
    admin("POST", `${retired}/resolvers`, { resolver: FILES_RESOLVER }),
  );
  await step(
    "decommission: its token",
    201,
    admin("POST", `${retired}/api-tokens`, { label: "retired" }),
    {
      captures: issuedToken("retiredToken"),
    },
  );
  await step(
    "decommission: its key",
    201,
    admin("POST", `${retired}/capability-keys`, { keyId: "k1" }),
    {
      captures: issuedKey("retiredKey"),
    },
  );
  await step(
    "decommission: a capability job",
    202,
    putJob("{{retiredToken}}", v1Job(RETIRED, "video-1", "video"), "{{retiredCapability}}"),
    {
      mint: [
        jobCapability(
          "retiredCapability",
          { space: RETIRED, sourceId: "video-1" },
          { key: "{{retiredKey}}" },
        ),
      ],
    },
  );
  await step(
    "decommission: a resolver job",
    202,
    authorized("{{retiredToken}}", "PUT", v2Job(RETIRED, "files/clip.mp4", "pdf"), {}),
  );
  await step("decommission: wrong method", 404, admin("GET", `${retired}/decommission`));
  await step(
    "decommission: an unknown Space",
    404,
    admin("POST", "/v1/admin/spaces/missing/decommission"),
  );
  rec.advance(30);
  await step("decommission: the Space is retired", 200, admin("POST", `${retired}/decommission`));
  await step("decommission: retired again", 404, admin("POST", `${retired}/decommission`));
  await step("decommission: detail of a retired Space", 200, admin("GET", retired));
  // A retired Space's jobs are still handed out: the claim reads the Space whatever its status.
  await claimVideo("decommission: its capability job is still claimed", "retiredAttempt");
  await claimPdf("decommission: its resolver job is still claimed", "retiredResolverAttempt");
  await step(
    "decommission: its capability job can still fail",
    204,
    authorized(VIDEO_TOKEN, "POST", executor("video", RETIRED, "video-1", "fail"), {
      processingToken: "{{retiredAttempt}}",
      retryable: true,
    }),
  );
  await step(
    "decommission: its policy cannot be edited",
    404,
    admin("PUT", `${retired}/policy`, PUBLIC_POLICY_WITH_CDN),
  );
  await step(
    "decommission: it takes no resolver",
    404,
    admin("POST", `${retired}/resolvers`, { resolver: TEMPORARY_RESOLVER }),
  );
  await step(
    "decommission: its resolver cannot be removed",
    404,
    admin("DELETE", `${retired}/resolvers/files`),
  );
  await step(
    "decommission: it takes no token",
    404,
    admin("POST", `${retired}/api-tokens`, { label: "late" }),
  );
  await step(
    "decommission: its token can still be revoked",
    200,
    admin("POST", `${retired}/api-tokens/4/revoke`),
  );
  await step(
    "decommission: it takes no key",
    404,
    admin("POST", `${retired}/capability-keys`, { keyId: "k2" }),
  );
  await step(
    "decommission: its key can still be disabled",
    200,
    admin("POST", `${retired}/capability-keys/k1/disable`),
  );
  await step(
    "decommission: its resolver can still be tested",
    200,
    admin("POST", testTarget(RETIRED, "files"), { reference: ["a", "b"] }),
  );
  await step(
    "decommission: its identifier is not free",
    409,
    admin("POST", "/v1/admin/spaces", { ...PUBLIC_SPACE, id: RETIRED }),
  );
  await step(
    "decommission: its token reads nothing",
    404,
    authorized("{{retiredToken}}", "GET", v1Job(RETIRED, "video-1", "video")),
  );
  await step(
    "decommission: its token submits nothing",
    404,
    authorized("{{retiredToken}}", "PUT", v2Job(RETIRED, "files/clip.mp4", "pdf"), {}),
  );
  await step(
    "decommission: it resolves nothing",
    404,
    origin(resolveTarget, { ...filesReference, spaceId: RETIRED }),
  );
  await step(
    "decommission: it optimizes nothing",
    404,
    origin(optimizeTarget, { ...located, spaceId: RETIRED }),
  );
  rec.advance(60);
  await step(
    "decommission: a retried claim finds its key disabled",
    409,
    authorized(VIDEO_TOKEN, "POST", videoClaim),
  );
  await step(
    "decommission: the Edge configuration leaves it out",
    200,
    authorized(EDGE_TOKEN, "GET", edgeConfig),
  );
  await step("decommission: the overview keeps it", 200, admin("GET", "/v1/admin/overview"));

  // A day later

  await step(
    "a day later: a capability job is handed back for a retry",
    204,
    authorized(VIDEO_TOKEN, "POST", executor("video", PUBLIC, "video-3", "fail"), {
      processingToken: "{{shortAttempt}}",
      retryable: true,
    }),
  );
  await step(
    "a day later: a resolver job is handed back for a retry",
    204,
    authorized(VIDEO_TOKEN, "POST", executor("video", PUBLIC, "hosted/b/Clip_One.v2.mp4", "fail"), {
      processingToken: "{{hostedAttempt}}",
      retryable: true,
      code: "source_missing",
    }),
  );
  rec.advance(23 * 60 * 60);
  await step(
    "a day later: pending jobs have run out of time",
    204,
    authorized(VIDEO_TOKEN, "POST", videoClaim),
  );
  await step(
    "a day later: no PDF job is left either",
    204,
    authorized(PDF_TOKEN, "POST", pdfClaim),
  );
  await step(
    "a day later: a capability job failed as expired",
    200,
    authorized("{{publicToken}}", "GET", shortLived),
  );
  await step(
    "a day later: a resolver job failed as exhausted",
    200,
    authorized("{{publicToken}}", "GET", v2Job(PUBLIC, "hosted/b/Clip_One.v2.mp4", "video")),
  );
  await step(
    "a day later: a resolver job starts a new cycle",
    202,
    authorized("{{publicToken}}", "PUT", v2Job(PUBLIC, "hosted/b/Clip_One.v2.mp4", "video"), {}),
  );
  await step(
    "a day later: a processing job is still processing",
    202,
    authorized("{{privateToken}}", "GET", stored),
  );
  await step("a day later: public Space detail", 200, admin("GET", `/v1/admin/spaces/${PUBLIC}`));
  await step("a day later: private Space detail", 200, admin("GET", `/v1/admin/spaces/${PRIVATE}`));
  // The generation is an ordinary number; capturing it here lets the next step send it back.
  await step(
    "a day later: the Edge configuration",
    200,
    authorized(EDGE_TOKEN, "GET", edgeConfig),
    {
      captures: [{ pointer: "/generation", variable: "generation", pattern: "^[1-9]\\d{0,15}$" }],
    },
  );
  await step(
    "a day later: the Edge reports the generation it serves",
    200,
    serving("{{generation}}"),
  );
  await step(
    "a day later: an Edge that is current is not asked to report",
    200,
    authorized(EDGE_TOKEN, "GET", edgeConfig),
  );
  await step(
    "a day later: the overview shows a current Edge",
    200,
    admin("GET", "/v1/admin/overview"),
  );
  await step("a day later: an Edge ahead of the registry is current too", 200, serving("1000"));
  rec.advance(301);
  await step(
    "a day later: a report that went quiet is asked for again",
    200,
    authorized(EDGE_TOKEN, "GET", edgeConfig),
  );

  // A Control with nothing configured

  await step("bare: healthz", 200, request("GET", "/healthz"), bare);
  await step("bare: favicon", 200, request("GET", "/favicon.svg"), bare);
  await step("bare: unknown path", 404, request("GET", "/nope"), bare);
  await step("bare: admin without a credential", 401, request("GET", "/v1/admin/overview"), bare);
  await step("bare: admin overview", 503, admin("GET", "/v1/admin/overview"), bare);
  await step("bare: admin unknown path", 503, admin("GET", "/v1/admin/unknown"), bare);
  await step("bare: admin create", 503, admin("POST", "/v1/admin/spaces", PUBLIC_SPACE), bare);
  await step(
    "bare: admin create with an invalid body",
    503,
    admin("POST", "/v1/admin/spaces", {}),
    bare,
  );
  await step(
    "bare: admin oversized body",
    503,
    oversized("/v1/admin/spaces", [bearer(ADMIN_TOKEN), JSON_TYPE]),
    bare,
  );
  await step("bare: Edge config without a credential", 401, request("GET", edgeConfig), bare);
  await step("bare: Edge config", 503, authorized(EDGE_TOKEN, "GET", edgeConfig), bare);
  await step("bare: Edge refresh", 204, refresh('{"generation":5}'), bare);
  await step("bare: Edge refresh with an invalid body", 400, refresh("{}"), bare);
  await step("bare: v1 job", 503, putJob(UNKNOWN_API_TOKEN, clip, "x"), bare);
  await step("bare: v1 job read without a credential", 503, request("GET", clip), bare);
  await step(
    "bare: v1 job of an unknown kind",
    503,
    request("GET", v1Job(PUBLIC, "video-1", "audio")),
    bare,
  );
  await step("bare: v1 job, wrong method", 503, request("DELETE", clip), bare);
  await step("bare: v1 purge", 503, request("POST", purge("v1", PUBLIC, "video-1")), bare);
  await step("bare: v2 job", 503, authorized(UNKNOWN_API_TOKEN, "PUT", resolved, {}), bare);
  await step("bare: v2 purge", 503, request("POST", purge("v2", PUBLIC, "files/clip.mp4")), bare);
  await step("bare: claim", 503, authorized(VIDEO_TOKEN, "POST", videoClaim), bare);
  await step("bare: claim without a credential", 503, request("POST", videoClaim), bare);
  await step(
    "bare: heartbeat",
    503,
    authorized(VIDEO_TOKEN, "POST", heartbeat, { processingToken: "x" }),
    bare,
  );
  await step("bare: complete", 503, authorized(VIDEO_TOKEN, "POST", complete, {}), bare);
  await step("bare: fail", 503, authorized(VIDEO_TOKEN, "POST", fail, {}), bare);
  await step(
    "bare: resolve without a credential",
    401,
    request("POST", resolveTarget, [JSON_TYPE], "{}"),
    bare,
  );
  await step("bare: resolve", 503, origin(resolveTarget, filesReference), bare);
  await step("bare: resolve with an invalid body", 400, origin(resolveTarget, {}), bare);
  await step(
    "bare: optimize without a credential",
    401,
    request("POST", optimizeTarget, [JSON_TYPE], "{}"),
    bare,
  );
  await step("bare: optimize", 503, origin(optimizeTarget, located), bare);
  await step("bare: optimize with an invalid body", 400, origin(optimizeTarget, {}), bare);

  return finish(rec, surprises);
}

function finish(rec: ScenarioRecorder, surprises: readonly string[]): readonly RecordedStep[] {
  if (surprises.length > 0) {
    throw new Error(`the scenario did not go as written:\n${surprises.join("\n")}`);
  }

  return rec.steps;
}
