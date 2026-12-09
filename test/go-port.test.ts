import { readFile, writeFile } from "node:fs/promises";
import { fileURLToPath } from "node:url";
import {
  ADD_CAPABILITY_KEY_REQUEST_SCHEMA,
  ADMIN_OVERVIEW_SCHEMA,
  ADMIN_SPACE_DETAIL_SCHEMA,
  type AdminOverview,
  type AdminSpace,
  type AdminSpaceDetail,
  AdminWireError,
  API_TOKEN_MUTATION_SCHEMA,
  type ApiTokenMutation,
  CAPABILITY_KEY_MUTATION_SCHEMA,
  type CapabilityKeyMutation,
  CREATE_SPACE_REQUEST_SCHEMA,
  ISSUE_API_TOKEN_REQUEST_SCHEMA,
  ISSUED_API_TOKEN_SCHEMA,
  ISSUED_CAPABILITY_KEY_SCHEMA,
  type IssuedApiToken,
  type IssuedCapabilityKey,
  parseWire,
  RESOLVER_REQUEST_SCHEMA,
  RESOLVER_TEST_RESULT_SCHEMA,
  type ResolverTestResultWire,
  SPACE_MUTATION_SCHEMA,
  type SpaceMutation,
  TEST_RESOLVER_REQUEST_SCHEMA,
  UPDATE_SPACE_POLICY_REQUEST_SCHEMA,
} from "@shutter/admin-api";
import { type JsonObject, type JsonValue, parseSpacePolicy } from "@shutter/protocol";
import {
  buildControlPortFixtures,
  buildExecutorPortFixtures,
  type ControlPortFixtures,
  type ExecutorPortFixtures,
} from "@shutter/testkit";
import { expect, it } from "vitest";

const TESTDATA = new URL("../apps/go/internal/protocol/testdata/", import.meta.url);

async function expectCurrent(
  file: string,
  fixtures: ControlPortFixtures | ExecutorPortFixtures | AdminWireFixtures,
): Promise<void> {
  const path = fileURLToPath(new URL(file, TESTDATA));
  const expected = `${JSON.stringify(fixtures, null, 2)}\n`;
  if (process.env.UPDATE_EXECUTOR_PORT_FIXTURES === "1") await writeFile(path, expected);

  expect(await readFile(path, "utf8")).toBe(expected);
}

/**
 * The Go services' protocol tests read these files. Each is generated from the
 * TypeScript protocol, so a protocol change that reaches Control or an
 * Executor shows up here first. Regenerate them with:
 *
 *   UPDATE_EXECUTOR_PORT_FIXTURES=1 pnpm test:node
 */
it("keeps the Go Control's protocol fixtures current", async () => {
  await expectCurrent("control-port.json", await buildControlPortFixtures());
});

it("keeps the Go Executors' protocol fixtures current", async () => {
  await expectCurrent("executor-port.json", await buildExecutorPortFixtures());
});

// The admin wire. Request bodies travel as JSON text, so the Go side decodes
// the exact bytes; response bodies are the bytes Control answers with.

/**
 * `port` says how the Go port answers: `same` as TypeScript, or `stricter`,
 * where TypeScript accepts the body and Go refuses it because it holds an
 * origin Go cannot be sure to read the way the WHATWG URL parser does.
 */
interface RequestVector {
  name: string;
  input: string;
  /** The parsed request as JSON text; `null` when the body must be refused. */
  output: string | null;
  /** The one-line problem detail; `null` when the body is accepted. */
  error: string | null;
  port: "same" | "stricter";
}

type RequestSchema = Parameters<typeof parseWire>[0];

function requestVector(
  schema: RequestSchema,
  name: string,
  input: string,
  port: RequestVector["port"] = "same",
): RequestVector {
  const decoded: JsonValue = JSON.parse(input);
  try {
    return { name, input, output: JSON.stringify(parseWire(schema, decoded)), error: null, port };
  } catch (error) {
    if (!(error instanceof AdminWireError)) throw error;

    return { name, input, output: null, error: error.message, port };
  }
}

function requestVectors(
  schema: RequestSchema,
  bodies: readonly (readonly [string, string])[],
  stricter: readonly (readonly [string, string])[] = [],
): RequestVector[] {
  return [
    ...bodies.map(([name, input]) => requestVector(schema, name, input)),
    ...stricter.map(([name, input]) => requestVector(schema, name, input, "stricter")),
  ];
}

const CREATE: JsonObject = {
  id: "example-public",
  routeClass: "public",
  qualities: [60, 75, 90],
  defaultQuality: 75,
  allowedSourceOrigins: [
    { origin: "https://uploads.example.com" },
    { origin: "https://media.example.com", pathPrefix: "/allowed/" },
  ],
};

function body(base: JsonObject, changes: JsonObject, omitted: readonly string[] = []): string {
  const entries = Object.entries({ ...base, ...changes }).filter(
    ([field]) => !omitted.includes(field),
  );

  return JSON.stringify(Object.fromEntries(entries));
}

const CREATE_BODIES: readonly (readonly [string, string])[] = [
  ["a public Space", body(CREATE, {})],
  ["a private Space", body(CREATE, { id: "example-private", routeClass: "private" })],
  [
    "fields in another order",
    '{"allowedSourceOrigins":[{"pathPrefix":"/a","origin":"https://a.test"}],"defaultQuality":1,"qualities":[1],"routeClass":"public","id":"a"}',
  ],
  ["a list", "[]"],
  ["null", "null"],
  ["a missing identifier", body(CREATE, {}, ["id"])],
  ["an identifier that is not a string", body(CREATE, { id: 1 })],
  ["an invalid identifier", body(CREATE, { id: "Example" })],
  ["a route class that is not a string", body(CREATE, { routeClass: null })],
  ["an unknown route class", body(CREATE, { routeClass: "internal" })],
  ["qualities that are not a list", body(CREATE, { qualities: "75" })],
  ["a quality that is not a number", body(CREATE, { qualities: [60, "75"] })],
  ["a fractional quality", body(CREATE, { qualities: [60, 75.5] })],
  ["a quality out of range", body(CREATE, { qualities: [60, 75, 101] })],
  ["no qualities", body(CREATE, { qualities: [] })],
  ["a default quality that is not permitted", body(CREATE, { defaultQuality: 80 })],
  ["a missing default quality", body(CREATE, {}, ["defaultQuality"])],
  ["origins that are not a list", body(CREATE, { allowedSourceOrigins: {} })],
  ["no origins", body(CREATE, { allowedSourceOrigins: [] })],
  ["an origin rule that is a string", body(CREATE, { allowedSourceOrigins: ["https://a.test"] })],
  ["an origin that is not a string", body(CREATE, { allowedSourceOrigins: [{ origin: 1 }] })],
  [
    "a path prefix that is not a string",
    body(CREATE, { allowedSourceOrigins: [{ origin: "https://a.test", pathPrefix: 1 }] }),
  ],
  [
    "an origin rule with an unknown field",
    body(CREATE, {
      allowedSourceOrigins: [{ origin: "https://a.test" }, { origin: "https://b.test", note: 1 }],
    }),
  ],
  ["an insecure origin", body(CREATE, { allowedSourceOrigins: [{ origin: "http://a.test" }] })],
  [
    "repeated origins",
    body(CREATE, {
      allowedSourceOrigins: [{ origin: "https://a.test" }, { origin: "https://a.test/" }],
    }),
  ],
  ["an unknown field", body(CREATE, { note: "x" })],
  ["resolvers are not part of a create", body(CREATE, { resolvers: [] })],
  ["an unknown field beside an invalid identifier", body(CREATE, { id: "Example", note: "x" })],
  ["an unknown field beside a missing identifier", body(CREATE, { note: "x" }, ["id"])],
];

const STRICTER_CREATE_BODIES: readonly (readonly [string, string])[] = [
  [
    "an internationalized origin",
    body(CREATE, { allowedSourceOrigins: [{ origin: "https://bücher.example" }] }),
  ],
];

const UPDATE: JsonObject = {
  qualities: [60, 75],
  defaultQuality: 75,
  allowedSourceOrigins: [{ origin: "https://uploads.example.com", pathPrefix: "/files/" }],
};

const UPDATE_BODIES: readonly (readonly [string, string])[] = [
  ["an update", body(UPDATE, {})],
  [
    "qualities are not range-checked here",
    body(UPDATE, { qualities: [0, 500], defaultQuality: -1 }),
  ],
  ["no qualities", body(UPDATE, { qualities: [] })],
  ["a fractional quality", body(UPDATE, { qualities: [1.5] })],
  ["a quality too large for a number", body(UPDATE, {}).replace("[60,75]", "[1e400,75]")],
  [
    "a default quality too small for a number",
    body(UPDATE, {}).replace('"defaultQuality":75', '"defaultQuality":-1e400'),
  ],
  ["a missing default quality", body(UPDATE, {}, ["defaultQuality"])],
  ["no origins", body(UPDATE, { allowedSourceOrigins: [] })],
  ["origins that are not a list", body(UPDATE, { allowedSourceOrigins: "https://a.test" })],
  ["a missing origin", body(UPDATE, { allowedSourceOrigins: [{}] })],
  [
    "an origin with a path",
    body(UPDATE, { allowedSourceOrigins: [{ origin: "https://a.test/x" }] }),
  ],
  [
    "an origin rule with an unknown field",
    body(UPDATE, { allowedSourceOrigins: [{ origin: "https://a.test", note: 1 }] }),
  ],
  [
    "a path prefix without a leading slash",
    body(UPDATE, { allowedSourceOrigins: [{ origin: "https://a.test", pathPrefix: "x" }] }),
  ],
  [
    "repeated origins",
    body(UPDATE, {
      allowedSourceOrigins: [{ origin: "https://a.test" }, { origin: "https://a.test" }],
    }),
  ],
  ["resolvers are not part of an update", body(UPDATE, { resolvers: [] })],
  ["an identifier is not part of an update", body(UPDATE, { id: "example" })],
  ["a string", '"update"'],
];

const TEMPLATE: JsonObject = {
  id: "uploads",
  type: "template",
  url: "https://uploads.example.com/files/{folder}/{file}",
  placeholders: { folder: { allowed: ["a", "b"] }, file: {} },
};

const S3: JsonObject = {
  id: "bucket",
  type: "s3",
  endpoint: "https://s3.example.com",
  region: "auto",
  bucket: "media-bucket",
  pathStyle: true,
  keyTemplate: "tenants/{tenant}/{object}",
};

const CREDENTIAL: JsonObject = {
  accessKeyId: "AKIAEXAMPLE",
  secretAccessKey: "secret/with+symbols&<>",
};

const RESOLVER_BODIES: readonly (readonly [string, string])[] = [
  ["a template", JSON.stringify({ resolver: TEMPLATE })],
  ["an s3 resolver with its credential", JSON.stringify({ resolver: S3, credential: CREDENTIAL })],
  ["an s3 resolver that keeps its credential", JSON.stringify({ resolver: S3 })],
  ["a credential before the resolver", JSON.stringify({ credential: CREDENTIAL, resolver: S3 })],
  [
    "an uploadthing resolver",
    JSON.stringify({ resolver: { id: "legacy", type: "uploadthing", allowedProjectIds: ["abc"] } }),
  ],
  ["a missing resolver", "{}"],
  ["a resolver that is not an object", '{"resolver":"uploads"}'],
  ["a resolver of an unknown type", '{"resolver":{"id":"uploads","type":"ftp"}}'],
  ["a resolver without an identifier", `{"resolver":${body(TEMPLATE, {}, ["id"])}}`],
  ["a resolver with an unknown field", JSON.stringify({ resolver: { ...TEMPLATE, note: 1 } })],
  [
    "a template that is not https",
    JSON.stringify({ resolver: { ...TEMPLATE, url: "http://a/{folder}/{file}" } }),
  ],
  [
    "a placeholder with no allowed values",
    JSON.stringify({
      resolver: { ...TEMPLATE, placeholders: { folder: { allowed: [] }, file: {} } },
    }),
  ],
  [
    "a placeholder policy with an unknown field",
    JSON.stringify({
      resolver: { ...TEMPLATE, placeholders: { folder: { allowed: ["a"] }, file: { any: 1 } } },
    }),
  ],
  [
    "a placeholder whose name is not a field name",
    JSON.stringify({
      resolver: { ...TEMPLATE, placeholders: { folder: { allowed: ["a"] }, "Bad Name": 1 } },
    }),
  ],
  ["an s3 bucket that is not valid", JSON.stringify({ resolver: { ...S3, bucket: "A" } })],
  ["an s3 region that is empty", JSON.stringify({ resolver: { ...S3, region: "" } })],
  ["a credential that is not an object", JSON.stringify({ resolver: S3, credential: "secret" })],
  ["a credential that is null", JSON.stringify({ resolver: S3, credential: null })],
  [
    "a credential without a secret",
    JSON.stringify({ resolver: S3, credential: { accessKeyId: "AKIAEXAMPLE" } }),
  ],
  [
    "a credential with an empty access key",
    JSON.stringify({ resolver: S3, credential: { ...CREDENTIAL, accessKeyId: "" } }),
  ],
  [
    "a credential with an unknown field",
    JSON.stringify({ resolver: S3, credential: { ...CREDENTIAL, sessionToken: "x" } }),
  ],
  ["an unknown field", JSON.stringify({ resolver: TEMPLATE, create: true })],
  [
    "an invalid resolver beside an invalid credential",
    JSON.stringify({ resolver: { ...S3, region: "" }, credential: {} }),
  ],
];

const TEST_BODIES: readonly (readonly [string, string])[] = [
  ["a reference", '{"reference":["a","file.mp4"]}'],
  ["an empty reference", '{"reference":[]}'],
  ["an empty segment", '{"reference":["a",""]}'],
  ["a segment that is not a string", '{"reference":["a",1]}'],
  ["a reference that is a string", '{"reference":"a/file.mp4"}'],
  ["a missing reference", "{}"],
  ["an unknown field", '{"reference":["a"],"resolverId":"uploads"}'],
];

const TOKEN_BODIES: readonly (readonly [string, string])[] = [
  ["a label", '{"label":"production web"}'],
  ["a label of 128 characters", JSON.stringify({ label: "l".repeat(128) })],
  ["a label of 128 astral characters", JSON.stringify({ label: "😀".repeat(128) })],
  ["a label of 129 characters", JSON.stringify({ label: "l".repeat(129) })],
  ["an empty label", '{"label":""}'],
  ["a label that is not a string", '{"label":1}'],
  ["a missing label", "{}"],
  ["an unknown field", '{"label":"a","token":"shutter_api_x"}'],
  ["a list", "[]"],
];

const KEY_BODIES: readonly (readonly [string, string])[] = [
  ["a key ID", '{"keyId":"key-2026-07"}'],
  ["a key ID of 64 characters", JSON.stringify({ keyId: "k".repeat(64) })],
  ["a key ID of 65 characters", JSON.stringify({ keyId: "k".repeat(65) })],
  ["an empty key ID", '{"keyId":""}'],
  ["a missing key ID", "{}"],
  ["an unknown field", '{"keyId":"a","key":"x"}'],
];

// Responses. Each is built in the order Control's admin routes build it and
// must be a body the admin client's own schema accepts.

type ResponseBody =
  | AdminOverview
  | AdminSpaceDetail
  | SpaceMutation
  | ResolverTestResultWire
  | IssuedApiToken
  | ApiTokenMutation
  | IssuedCapabilityKey
  | CapabilityKeyMutation;

interface ResponseVector {
  name: string;
  body: string;
}

function responseVector(schema: RequestSchema, name: string, value: ResponseBody): ResponseVector {
  const text = JSON.stringify(value);
  const decoded: JsonValue = JSON.parse(text);
  // The admin client reads this body with the strict schema; a body it refuses is a broken fixture.
  parseWire(schema, decoded);

  return { name, body: text };
}

const PUBLIC_POLICY = parseSpacePolicy({
  id: "example-public",
  routeClass: "public",
  qualities: [60, 75, 90],
  defaultQuality: 75,
  allowedSourceOrigins: [
    { origin: "https://uploads.example.com", pathPrefix: "/files" },
    { origin: "https://s3.example.com", pathPrefix: "/media-bucket/tenants" },
    { origin: "https://amp.example.com", pathPrefix: "/a&b/<c>" },
  ],
  resolvers: [TEMPLATE, S3],
});

const PRIVATE_POLICY = parseSpacePolicy({
  id: "example-private",
  routeClass: "private",
  qualities: [80],
  defaultQuality: 80,
  allowedSourceOrigins: [{ origin: "https://uploads.example.com" }],
  resolvers: [],
});

const ACTIVE_SPACE: AdminSpace = {
  policy: PUBLIC_POLICY,
  status: "active",
  createdAt: "2026-07-01T00:00:00.000Z",
  updatedAt: "2026-12-08T09:10:11.012Z",
};

const DECOMMISSIONED_SPACE: AdminSpace = {
  policy: PRIVATE_POLICY,
  status: "decommissioned",
  createdAt: "2026-07-01T00:00:00.000Z",
  updatedAt: "2026-08-01T00:00:00.100Z",
  decommissionedAt: "2026-08-01T00:00:00.100Z",
};

const OVERVIEWS: readonly (readonly [string, AdminOverview])[] = [
  [
    "an empty registry",
    {
      generation: 0,
      registryUpdatedAt: "2026-07-01T00:00:00.000Z",
      spaces: [],
      coverage: { derivedValue: "", uncovered: [] },
    },
  ],
  [
    "Spaces, an Edge refresh, and a Media Store",
    {
      generation: 42,
      registryUpdatedAt: "2026-12-08T09:10:11.012Z",
      spaces: [ACTIVE_SPACE, DECOMMISSIONED_SPACE],
      coverage: {
        derivedValue: "https://media.example.com/masters/,https://uploads.example.com/files/",
        uncovered: ["https://uploads.example.com/files"],
        mediaStoreSource: "https://media.example.com/masters",
      },
      edgeRefresh: { generation: 41, refreshedAt: "2026-12-08T09:09:00.000Z" },
      edgeBaseUrl: "https://shutter.example.com",
    },
  ],
];

const DETAILS: readonly (readonly [string, AdminSpaceDetail])[] = [
  [
    "a Space without credentials",
    {
      generation: 1,
      space: DECOMMISSIONED_SPACE,
      apiTokens: [],
      capabilityKeys: [],
      resolverCredentials: [],
      coverage: { derivedValue: "https://uploads.example.com/", uncovered: [] },
    },
  ],
  [
    "a Space with credentials",
    {
      generation: 42,
      space: ACTIVE_SPACE,
      apiTokens: [
        {
          id: 1,
          label: "production <web> & api",
          displayPrefix: "shutter_api_AbCd",
          createdAt: "2026-07-01T00:00:00.000Z",
        },
        {
          id: 2,
          label: "imported",
          displayPrefix: "supplied-token",
          createdAt: "2026-07-02T00:00:00.000Z",
          lastUsedAt: "2026-12-08T09:00:00.000Z",
          revokedAt: "2026-12-08T09:10:00.999Z",
        },
      ],
      capabilityKeys: [
        { id: 1, keyId: "key-2026-07", acceptedAt: "2026-07-01T00:00:00.000Z" },
        {
          id: 9007199254740991,
          keyId: "2",
          acceptedAt: "2026-07-02T00:00:00.000Z",
          disabledAt: "2026-09-01T00:00:00.000Z",
        },
      ],
      resolverCredentials: [
        { resolverId: "bucket", accessKeyId: "AKIAEXAMPLE", updatedAt: "2026-07-03T00:00:00.000Z" },
      ],
      coverage: {
        derivedValue: "https://uploads.example.com/files/",
        uncovered: ["https://uploads.example.com/files"],
      },
      edgeBaseUrl: "https://shutter.example.com",
    },
  ],
];

const SPACE_MUTATIONS: readonly (readonly [string, SpaceMutation])[] = [
  ["a created Space", { generation: 7, space: ACTIVE_SPACE }],
  ["a decommissioned Space", { generation: 8, space: DECOMMISSIONED_SPACE }],
];

const TEST_RESULTS: readonly (readonly [string, ResolverTestResultWire])[] = [
  [
    "not configured",
    { outcome: "failed", message: "Resolver testing is not configured on this Control." },
  ],
  [
    "a private address",
    {
      outcome: "failed",
      message:
        "The location resolves to a private or loopback address, which Control will not fetch.",
      sourceId: "uploads/a/file.mp4",
      host: "uploads.example.com",
    },
  ],
  [
    "an answer without headers",
    {
      outcome: "failed",
      message: "The location answered 404.",
      sourceId: "uploads/a/file.mp4",
      host: "uploads.example.com:8443",
      status: 404,
    },
  ],
  [
    "an answer with bytes",
    {
      outcome: "ok",
      message: "The location answered with bytes.",
      sourceId: "uploads/a/file.mp4",
      host: "uploads.example.com",
      status: 206,
      contentType: "video/mp4",
      contentLength: 1048576,
    },
  ],
  [
    "an empty object",
    {
      outcome: "ok",
      message: "The location answered with bytes.",
      sourceId: "bucket/acme/empty",
      host: "s3.example.com",
      status: 200,
      contentLength: 0,
    },
  ],
];

const ISSUED_TOKEN: IssuedApiToken = {
  generation: 9,
  apiToken: {
    id: 3,
    label: "production web",
    displayPrefix: "shutter_api_AbCd",
    createdAt: "2026-12-08T09:10:11.012Z",
  },
  secret: "shutter_api_AbCdEfGhIjKlMnOpQrStUvWxYz0123456789-_AbCdE",
};

const TOKEN_MUTATION: ApiTokenMutation = {
  generation: 10,
  apiToken: {
    id: 3,
    label: "production web",
    displayPrefix: "shutter_api_AbCd",
    createdAt: "2026-12-08T09:10:11.012Z",
    revokedAt: "2026-12-08T09:11:00.000Z",
  },
};

const ISSUED_KEY: IssuedCapabilityKey = {
  generation: 11,
  capabilityKey: { id: 4, keyId: "key-2026-12", acceptedAt: "2026-12-08T09:10:11.012Z" },
  secret: "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8",
};

const KEY_MUTATION: CapabilityKeyMutation = {
  generation: 12,
  capabilityKey: {
    id: 4,
    keyId: "key-2026-12",
    acceptedAt: "2026-12-08T09:10:11.012Z",
    disabledAt: "2026-12-08T09:12:00.000Z",
  },
};

function responseVectors<Body extends ResponseBody>(
  schema: RequestSchema,
  bodies: readonly (readonly [string, Body])[],
): ResponseVector[] {
  return bodies.map(([name, value]) => responseVector(schema, name, value));
}

type AdminWireFixtures = ReturnType<typeof buildAdminWireFixtures>;

function buildAdminWireFixtures() {
  return {
    requests: {
      createSpace: requestVectors(
        CREATE_SPACE_REQUEST_SCHEMA,
        CREATE_BODIES,
        STRICTER_CREATE_BODIES,
      ),
      updateSpacePolicy: requestVectors(UPDATE_SPACE_POLICY_REQUEST_SCHEMA, UPDATE_BODIES),
      resolver: requestVectors(RESOLVER_REQUEST_SCHEMA, RESOLVER_BODIES),
      testResolver: requestVectors(TEST_RESOLVER_REQUEST_SCHEMA, TEST_BODIES),
      issueApiToken: requestVectors(ISSUE_API_TOKEN_REQUEST_SCHEMA, TOKEN_BODIES),
      addCapabilityKey: requestVectors(ADD_CAPABILITY_KEY_REQUEST_SCHEMA, KEY_BODIES),
    },
    responses: {
      overview: responseVectors(ADMIN_OVERVIEW_SCHEMA, OVERVIEWS),
      spaceDetail: responseVectors(ADMIN_SPACE_DETAIL_SCHEMA, DETAILS),
      spaceMutation: responseVectors(SPACE_MUTATION_SCHEMA, SPACE_MUTATIONS),
      resolverTestResult: responseVectors(RESOLVER_TEST_RESULT_SCHEMA, TEST_RESULTS),
      issuedApiToken: responseVectors(ISSUED_API_TOKEN_SCHEMA, [["an issued token", ISSUED_TOKEN]]),
      apiTokenMutation: responseVectors(API_TOKEN_MUTATION_SCHEMA, [
        ["a revoked token", TOKEN_MUTATION],
      ]),
      issuedCapabilityKey: responseVectors(ISSUED_CAPABILITY_KEY_SCHEMA, [
        ["an issued key", ISSUED_KEY],
      ]),
      capabilityKeyMutation: responseVectors(CAPABILITY_KEY_MUTATION_SCHEMA, [
        ["a disabled key", KEY_MUTATION],
      ]),
    },
  };
}

/**
 * The Go Control's admin wire tests read this file, generated from
 * `@shutter/admin-api`. Regenerate it the same way.
 */
it("keeps the Go Control's admin wire fixtures current", async () => {
  await expectCurrent("admin-wire.json", buildAdminWireFixtures());
});
