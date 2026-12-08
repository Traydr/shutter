import {
  buildMasterPreviewKey,
  buildMasterPurgePrefix,
  buildR2CacheKey,
  buildR2CachePurgePrefix,
  buildSourceCacheTag,
  createFailedJobRepresentation,
  decodeCapabilityKey,
  EDGE_REFRESH_REPORT_HEADER,
  EDGE_SERVING_GENERATION_HEADER,
  EdgeConfigValidationError,
  encodeCapabilityKey,
  expandPublicResolver,
  expandS3Resolver,
  FAILURE_ACTIONS,
  type JobFailureCode,
  type JsonObject,
  type JsonValue,
  type OptimizationInput,
  type PreviewJobRepresentation,
  type PreviewKind,
  ProtocolError,
  parseEdgeConfigRefreshReport,
  parseEdgeServingGeneration,
  parseExecutorClaim,
  parseExecutorCompleteRequest,
  parseExecutorFailRequest,
  parseExecutorHeartbeatRequest,
  parseExecutorWakeReply,
  parseKeyTemplate,
  parseOptimizeRequest,
  parsePreviewJobSubmission,
  parsePreviewJobSubmissionV2,
  parseResolveRequest,
  parseResolveResponse,
  parseSourceReference,
  parseUrlTemplate,
  ResolverTemplateError,
  type RouteClass,
  resolverOriginPrefixes,
  SOURCE_ORIGIN_RULES_SCHEMA,
  SOURCE_RESOLVER_SCHEMA,
  type SourceCapabilityClaims,
  type SourceOriginRule,
  type SourceResolverPolicy,
  SPACE_POLICY_SCHEMA,
  type SpacePolicy,
  serializeEdgeConfigSnapshot,
  type TemplatePart,
  verifySourceCapability,
} from "@shutter/protocol";
import { issueSourceCapabilityWithIv } from "@shutter/protocol/testing";

/**
 * The vectors that pin the Go Control (apps/go) to this protocol. Every
 * expected value is computed here by the TypeScript implementation and written
 * to a JSON file the Go tests read, so the port cannot drift from it
 * unnoticed: `control-port.test.ts` fails when that file is stale.
 *
 * Documents travel as JSON text, not as values, so the Go side decodes the
 * exact bytes: key order and number spelling decide which issue is first.
 */
export interface ControlPortFixtures {
  policies: readonly SchemaVector[];
  originRules: readonly SchemaVector[];
  resolvers: readonly SchemaVector[];
  urlTemplates: readonly UrlTemplateVector[];
  keyTemplates: readonly KeyTemplateVector[];
  references: readonly ReferenceVector[];
  expansions: readonly ExpansionVector[];
  uriComponents: readonly (readonly [string, string])[];
  capabilityKeys: readonly CapabilityKeyVector[];
  cacheIdentities: readonly CacheIdentityVector[];
  capabilityIssues: readonly CapabilityIssueVector[];
  capabilityVerifications: readonly CapabilityVerificationVector[];
  edge: {
    servingGenerationHeader: string;
    reportHeader: string;
    servingGenerations: readonly (readonly [string, number | null])[];
    refreshReports: readonly RefreshReportVector[];
    snapshots: readonly EdgeSnapshotVector[];
  };
  wire: {
    submissions: readonly WireVector[];
    submissionsV2: readonly WireVector[];
    heartbeats: readonly WireVector[];
    completions: readonly WireVector[];
    failures: readonly WireVector[];
    wakeReplies: readonly WireVector[];
    optimizeRequests: readonly WireVector[];
    resolveRequests: readonly WireVector[];
  };
  jobRepresentations: readonly JobRepresentationVector[];
  failureActions: Readonly<Record<JobFailureCode, string>>;
  resolveResponses: readonly ResolveResponseVector[];
  executorClaims: readonly ExecutorClaimVector[];
}

/**
 * `port` says how the Go port answers: `same` as TypeScript, or `stricter`,
 * where TypeScript accepts the document and Go refuses it because it holds a
 * URL Go cannot be sure to read the way the WHATWG URL parser does.
 */
type Port = "same" | "stricter";

interface Issue {
  code: string;
  /** Object keys and array indexes, each as text. */
  path: readonly string[];
  message: string;
}

/** One document parsed by a zod schema: its output as JSON text, or its first issue. */
interface SchemaVector {
  name: string;
  input: string;
  output: string | null;
  issue: Issue | null;
  port: Port;
}

/** One document parsed by a protocol wire parser: its output as JSON text, or the error. */
interface WireVector {
  name: string;
  input: string;
  output: string | null;
  error: { code: string; message: string } | null;
}

interface PortTemplatePart {
  placeholder: boolean;
  value: string;
}

interface UrlTemplateVector {
  template: string;
  parsed: {
    hostLabels: readonly PortTemplatePart[];
    pathSegments: readonly PortTemplatePart[];
    placeholders: readonly string[];
    hostPlaceholder: string | null;
  } | null;
  error: string | null;
}

interface KeyTemplateVector {
  template: string;
  parsed: { segments: readonly PortTemplatePart[]; placeholders: readonly string[] } | null;
  error: string | null;
}

interface ReferenceVector {
  /** The resolver, as JSON text. */
  resolver: string;
  segments: readonly string[];
  reference: { sourceId: string; values: readonly string[] } | null;
}

interface ExpansionVector {
  /** The resolver, as JSON text. */
  resolver: string;
  values: readonly string[];
  /** The fetch location of a template or uploadthing resolver; `null` when it has none or the values do not fit. */
  publicLocation: string | null;
  /** The object an s3 resolver names; `null` for another kind or values that do not fit. */
  s3Location: { key: string; url: string } | null;
  originPrefixes: readonly string[];
}

interface CapabilityKeyVector {
  value: string;
  /** The decoded key in hex; `null` when the value must be refused. */
  hex: string | null;
  /** The key written back as base64url; `null` when the value must be refused. */
  encoded: string | null;
}

interface CacheIdentityVector {
  spaceId: string;
  sourceId: string;
  masterKeys: Readonly<Record<PreviewKind, string>>;
  masterPurgePrefix: string;
  cachePurgePrefixes: Readonly<Record<RouteClass, string>>;
  cacheTag: string;
  r2Keys: readonly {
    routeClass: RouteClass;
    master: PreviewKind | null;
    width: number;
    quality: number;
    key: string;
  }[];
}

interface CapabilityIssueVector {
  name: string;
  claims: SourceCapabilityClaims;
  kid: string;
  keyHex: string;
  ivHex: string;
  token: string | null;
  errorCode: string | null;
}

interface CapabilityVerificationVector {
  name: string;
  token: string;
  spaceId: string;
  expectedPurpose: SourceCapabilityClaims["purpose"];
  /** Key IDs to keys in hex. */
  keys: Readonly<Record<string, string>>;
  now: number;
  allowedSourceOrigins: readonly SourceOriginRule[];
  expectedSourceId: string | null;
  expectedKind: PreviewKind | null;
  claims: SourceCapabilityClaims | null;
  errorCode: string | null;
  port: Port;
}

interface RefreshReportVector {
  input: string;
  generation: number | null;
  error: string | null;
}

interface EdgeSnapshotVector {
  name: string;
  generation: number;
  generatedAt: string;
  /** Each Space policy, as JSON text, in snapshot order. */
  spaces: readonly string[];
  /** Per Space, its keys in registry order: key ID and key in hex. */
  capabilityKeys: readonly (readonly [string, readonly (readonly [string, string])[]])[];
  body: string;
}

interface JobRepresentationVector {
  status: PreviewJobRepresentation["status"];
  failureCode: JobFailureCode | null;
  master: { sourceId: string; kind: PreviewKind; width: number; height: number } | null;
  body: string;
}

interface ResolveResponseVector {
  locator: string;
  expiresAt: string;
  body: string;
}

interface ExecutorClaimVector {
  spaceId: string;
  sourceId: string;
  kind: PreviewKind;
  locator: string;
  outputKey: string;
  processingToken: string;
  executionCycle: number;
  attemptNumber: number;
  allowedSourceOrigins: readonly SourceOriginRule[];
  body: string;
}

/** The part of a zod schema these vectors use; the protocol's schemas all fit it. */
interface DocumentSchema<Output> {
  safeParse(value: JsonValue):
    | { success: true; data: Output }
    | {
        success: false;
        error: {
          issues: readonly { code?: string; path: readonly PropertyKey[]; message: string }[];
        };
      };
}

function decode(text: string): JsonValue {
  const decoded: JsonValue = JSON.parse(text);

  return decoded;
}

function hex(bytes: Uint8Array): string {
  return Array.from(bytes, (byte) => byte.toString(16).padStart(2, "0")).join("");
}

function unhex(text: string): Uint8Array<ArrayBuffer> {
  return Uint8Array.from(text.match(/.{2}/gu) ?? [], (byte) => Number.parseInt(byte, 16));
}

function base64Url(bytes: Uint8Array): string {
  let binary = "";
  for (const byte of bytes) binary += String.fromCharCode(byte);

  return btoa(binary).replaceAll("+", "-").replaceAll("/", "_").replace(/=+$/u, "");
}

function schemaVector<Output>(
  schema: DocumentSchema<Output>,
  name: string,
  input: string,
  port: Port = "same",
): SchemaVector {
  const result = schema.safeParse(decode(input));
  if (result.success) {
    return { name, input, output: JSON.stringify(result.data), issue: null, port };
  }

  const first = result.error.issues[0];
  if (first === undefined) throw new Error(`${name}: a failed parse reported no issue`);

  return {
    name,
    input,
    output: null,
    issue: {
      code: first.code ?? "custom",
      path: first.path.map(String),
      message: first.message,
    },
    port,
  };
}

function wireVector<Output>(
  parse: (input: JsonValue) => Output,
  name: string,
  input: string,
): WireVector {
  try {
    const output = parse(decode(input));

    return { name, input, output: JSON.stringify(output ?? null), error: null };
  } catch (error) {
    if (!(error instanceof ProtocolError)) throw error;

    return { name, input, output: null, error: { code: error.code, message: error.message } };
  }
}

// Space policies

const POLICY: JsonObject = {
  id: "example-public",
  routeClass: "public",
  qualities: [60, 75, 90],
  defaultQuality: 75,
  allowedSourceOrigins: [
    { origin: "https://uploads.example.com" },
    { origin: "https://media.example.com", pathPrefix: "/allowed" },
  ],
  resolvers: [],
};

const TEMPLATE_RESOLVER: JsonObject = {
  id: "uploads",
  type: "template",
  url: "https://uploads.example.com/files/{folder}/{file}",
  placeholders: { folder: { allowed: ["a", "b"] }, file: {} },
};

const HOST_TEMPLATE_RESOLVER: JsonObject = {
  id: "ufs",
  type: "template",
  url: "https://{project}.ufs.sh/f/{file}",
  placeholders: { project: { allowed: ["abc123", "Def_456"] }, file: {} },
};

const S3_RESOLVER: JsonObject = {
  id: "bucket",
  type: "s3",
  endpoint: "https://s3.example.com",
  region: "auto",
  bucket: "media-bucket",
  pathStyle: true,
  keyTemplate: "tenants/{tenant}/{object}",
};

const VIRTUAL_S3_RESOLVER: JsonObject = {
  id: "virtual",
  type: "s3",
  endpoint: "https://s3.example.com:8443",
  region: "eu-central-1",
  bucket: "media-bucket",
  pathStyle: false,
  keyTemplate: "{object}",
};

const UPLOADTHING_RESOLVER: JsonObject = {
  id: "legacy",
  type: "uploadthing",
  allowedProjectIds: ["abc123", "Def_456"],
};

const RESOLVER_ORIGINS: readonly JsonObject[] = [
  { origin: "https://uploads.example.com", pathPrefix: "/files" },
  { origin: "https://abc123.ufs.sh", pathPrefix: "/f" },
  { origin: "https://def_456.ufs.sh" },
  { origin: "https://s3.example.com", pathPrefix: "/media-bucket/tenants" },
  { origin: "https://media-bucket.s3.example.com:8443" },
];

function without(document: JsonObject, field: string): JsonObject {
  return Object.fromEntries(Object.entries(document).filter(([key]) => key !== field));
}

function policy(changes: JsonObject, omitted: readonly string[] = []): string {
  const entries = Object.entries({ ...POLICY, ...changes }).filter(
    ([field]) => !omitted.includes(field),
  );

  return JSON.stringify(Object.fromEntries(entries));
}

function withResolvers(resolvers: readonly JsonValue[], changes: JsonObject = {}): string {
  return policy({ allowedSourceOrigins: RESOLVER_ORIGINS, resolvers, ...changes });
}

const POLICY_DOCUMENTS: readonly (readonly [string, string])[] = [
  ["a public policy", policy({})],
  ["a private policy", policy({ id: "example-private", routeClass: "private" })],
  [
    "every resolver kind",
    withResolvers([
      TEMPLATE_RESOLVER,
      HOST_TEMPLATE_RESOLVER,
      S3_RESOLVER,
      VIRTUAL_S3_RESOLVER,
      UPLOADTHING_RESOLVER,
    ]),
  ],
  [
    "origins and prefixes are normalized",
    policy({
      allowedSourceOrigins: [
        { origin: "HTTPS://Uploads.Example.com:443/" },
        { origin: "https://media.example.com", pathPrefix: "/allowed///" },
        { origin: "https://objects.example.test:8443", pathPrefix: "/" },
        { origin: "https://amp.example.com", pathPrefix: "/a&b/<c>" },
      ],
    }),
  ],
  [
    "placeholders are stored in template order",
    withResolvers([
      {
        ...TEMPLATE_RESOLVER,
        placeholders: { file: {}, folder: { allowed: ["a", "b"] } },
      },
    ]),
  ],
  ["a single quality", policy({ qualities: [1], defaultQuality: 1 })],
  ["the highest quality", policy({ qualities: [100, 1], defaultQuality: 100 })],
  [
    "integers written with a fraction or an exponent",
    policy({}).replace("[60,75,90]", "[60.0,7.5e1,9e1]"),
  ],
  ["a quality too large for a number", policy({}).replace("[60,75,90]", "[1e400,75,90]")],
  [
    "an identifier that is a number too small for one",
    policy({ id: 7 }).replace('"id":7', '"id":-1e400'),
  ],
  ["a single-character identifier", policy({ id: "a" })],
  ["a 64-character identifier", policy({ id: `a${"b".repeat(62)}c` })],
  ["a numeric identifier", policy({ id: "123" })],
  [
    "an s3 region with markup characters",
    withResolvers([{ ...S3_RESOLVER, region: "<a&b>\u2028" }]),
  ],
  ["not an object", "[]"],
  ["a string", '"policy"'],
  ["null", "null"],
  ["an unknown field", policy({ extra: true })],
  ["several unknown fields", policy({ zeta: 1, alpha: 2 })],
  ["an unknown field named with a quote and a control character", policy({ 'no"te\\\u0001': 1 })],
  ["a missing identifier", policy({}, ["id"])],
  ["an identifier that is not a string", policy({ id: 7 })],
  ["an uppercase identifier", policy({ id: "Example" })],
  ["an identifier with a trailing separator", policy({ id: "example-" })],
  ["a 65-character identifier", policy({ id: "a".repeat(65) })],
  ["an empty identifier", policy({ id: "" })],
  ["a missing route class", policy({}, ["routeClass"])],
  ["a route class that is not a string", policy({ routeClass: 1 })],
  ["an unknown route class", policy({ routeClass: "internal" })],
  ["no qualities", policy({ qualities: [] })],
  ["qualities that are not a list", policy({ qualities: 75 })],
  ["missing qualities", policy({}, ["qualities"])],
  ["a quality of zero", policy({ qualities: [0, 75] })],
  ["a quality above one hundred", policy({ qualities: [75, 101] })],
  ["a fractional quality", policy({ qualities: [75.5] })],
  ["a quality as a string", policy({ qualities: ["75"] })],
  ["a quality beyond the safe range", policy({}).replace("[60,75,90]", "[1e400]")],
  ["repeated qualities", policy({ qualities: [75, 75] })],
  ["a default quality that is not permitted", policy({ defaultQuality: 80 })],
  ["a fractional default quality", policy({ defaultQuality: 75.5 })],
  ["a missing default quality", policy({}, ["defaultQuality"])],
  ["no allowed origins", policy({ allowedSourceOrigins: [] })],
  ["allowed origins that are not a list", policy({ allowedSourceOrigins: {} })],
  ["an origin rule that is not an object", policy({ allowedSourceOrigins: ["https://a.test"] })],
  ["an origin rule without an origin", policy({ allowedSourceOrigins: [{}] })],
  [
    "an origin rule with an unknown field",
    policy({ allowedSourceOrigins: [{ origin: "https://uploads.example.com", extra: 1 }] }),
  ],
  ["an origin that is not a string", policy({ allowedSourceOrigins: [{ origin: 1 }] })],
  [
    "a path prefix that is not a string",
    policy({ allowedSourceOrigins: [{ origin: "https://uploads.example.com", pathPrefix: 1 }] }),
  ],
  [
    "an insecure origin",
    policy({ allowedSourceOrigins: [{ origin: "http://uploads.example.com" }] }),
  ],
  [
    "an origin with a path",
    policy({ allowedSourceOrigins: [{ origin: "https://uploads.example.com/files" }] }),
  ],
  [
    "an origin with a query",
    policy({ allowedSourceOrigins: [{ origin: "https://uploads.example.com/?a=1" }] }),
  ],
  [
    "an origin with credentials",
    policy({ allowedSourceOrigins: [{ origin: "https://user@uploads.example.com" }] }),
  ],
  ["an origin that is not a URL", policy({ allowedSourceOrigins: [{ origin: "uploads" }] })],
  [
    "a path prefix without a leading slash",
    policy({ allowedSourceOrigins: [{ origin: "https://uploads.example.com", pathPrefix: "f" }] }),
  ],
  [
    "a path prefix with a comma",
    policy({
      allowedSourceOrigins: [{ origin: "https://uploads.example.com", pathPrefix: "/a,b" }],
    }),
  ],
  [
    "a path prefix with a fragment",
    policy({
      allowedSourceOrigins: [{ origin: "https://uploads.example.com", pathPrefix: "/a#b" }],
    }),
  ],
  [
    "duplicate origins after normalization",
    policy({
      allowedSourceOrigins: [
        { origin: "https://media.example.com", pathPrefix: "/allowed" },
        { origin: "https://MEDIA.example.com:443", pathPrefix: "/allowed/" },
      ],
    }),
  ],
  [
    "an origin and its root prefix repeat each other",
    policy({
      allowedSourceOrigins: [
        { origin: "https://media.example.com" },
        { origin: "https://media.example.com", pathPrefix: "/" },
      ],
    }),
  ],
  ["resolvers that are not a list", policy({ resolvers: {} })],
  ["missing resolvers", policy({}, ["resolvers"])],
  ["a resolver that is not an object", withResolvers(["uploads"])],
  ["a resolver without a type", withResolvers([{ id: "uploads" }])],
  ["a resolver of an unknown type", withResolvers([{ id: "uploads", type: "ftp" }])],
  ["a resolver with an unknown field", withResolvers([{ ...TEMPLATE_RESOLVER, extra: 1 }])],
  ["a resolver with an invalid identifier", withResolvers([{ ...TEMPLATE_RESOLVER, id: "Up" }])],
  ["a template without a url", withResolvers([{ id: "t", type: "template", placeholders: {} }])],
  [
    "a template whose placeholders are a list",
    withResolvers([{ ...TEMPLATE_RESOLVER, placeholders: [] }]),
  ],
  [
    "a placeholder policy with an unknown field",
    withResolvers([
      { ...TEMPLATE_RESOLVER, placeholders: { folder: { allowed: ["a"] }, file: { any: true } } },
    ]),
  ],
  [
    "a placeholder policy that is not an object",
    withResolvers([{ ...TEMPLATE_RESOLVER, placeholders: { folder: "a", file: {} } }]),
  ],
  [
    "allowed values that are not a list",
    withResolvers([{ ...TEMPLATE_RESOLVER, placeholders: { folder: { allowed: "a" }, file: {} } }]),
  ],
  [
    "no allowed values",
    withResolvers([{ ...TEMPLATE_RESOLVER, placeholders: { folder: { allowed: [] }, file: {} } }]),
  ],
  [
    "an allowed value that is not a string",
    withResolvers([{ ...TEMPLATE_RESOLVER, placeholders: { folder: { allowed: [1] }, file: {} } }]),
  ],
  [
    "repeated allowed values",
    withResolvers([
      { ...TEMPLATE_RESOLVER, placeholders: { folder: { allowed: ["a", "a"] }, file: {} } },
    ]),
  ],
  [
    "an allowed value outside the reference grammar",
    withResolvers([
      { ...TEMPLATE_RESOLVER, placeholders: { folder: { allowed: ["a/b"] }, file: {} } },
    ]),
  ],
  [
    "an allowed value that is a dot segment",
    withResolvers([
      { ...TEMPLATE_RESOLVER, placeholders: { folder: { allowed: [".."] }, file: {} } },
    ]),
  ],
  [
    "a hostname placeholder without allowed values",
    withResolvers([{ ...HOST_TEMPLATE_RESOLVER, placeholders: { project: {}, file: {} } }]),
  ],
  [
    "a hostname placeholder value that is not a label",
    withResolvers([
      { ...HOST_TEMPLATE_RESOLVER, placeholders: { project: { allowed: ["a.b"] }, file: {} } },
    ]),
  ],
  [
    "placeholders that miss one in the url",
    withResolvers([{ ...TEMPLATE_RESOLVER, placeholders: { folder: { allowed: ["a"] } } }]),
  ],
  [
    "placeholders that name one not in the url",
    withResolvers([
      { ...TEMPLATE_RESOLVER, placeholders: { folder: { allowed: ["a"] }, other: {} } },
    ]),
  ],
  [
    "a template url that is not https",
    withResolvers([{ ...TEMPLATE_RESOLVER, url: "http://uploads.example.com/{folder}/{file}" }]),
  ],
  [
    "a template url with a query",
    withResolvers([{ ...TEMPLATE_RESOLVER, url: "https://uploads.example.com/{folder}?{file}" }]),
  ],
  [
    "a template url with a partial placeholder",
    withResolvers([{ ...TEMPLATE_RESOLVER, url: "https://uploads.example.com/x{folder}/{file}" }]),
  ],
  [
    "a template url without placeholders",
    withResolvers([{ ...TEMPLATE_RESOLVER, url: "https://uploads.example.com/files" }]),
  ],
  [
    "a template outside the allowed origins",
    withResolvers([{ ...TEMPLATE_RESOLVER, url: "https://other.example.com/{folder}/{file}" }]),
  ],
  [
    "a template above the allowed path prefix",
    withResolvers([{ ...TEMPLATE_RESOLVER, url: "https://uploads.example.com/{folder}/{file}" }]),
  ],
  [
    "a hostname placeholder value outside the allowed origins",
    withResolvers([
      {
        ...HOST_TEMPLATE_RESOLVER,
        placeholders: { project: { allowed: ["abc123", "other"] }, file: {} },
      },
    ]),
  ],
  ["an s3 resolver without an endpoint", withResolvers([without(S3_RESOLVER, "endpoint")])],
  [
    "an s3 endpoint with a path",
    withResolvers([{ ...S3_RESOLVER, endpoint: "https://s3.example.com/x" }]),
  ],
  ["an insecure s3 endpoint", withResolvers([{ ...S3_RESOLVER, endpoint: "http://s3.test" }])],
  ["an empty s3 region", withResolvers([{ ...S3_RESOLVER, region: "" }])],
  ["an s3 region that is too long", withResolvers([{ ...S3_RESOLVER, region: "r".repeat(65) }])],
  [
    "an s3 region of 64 astral characters fits",
    withResolvers([{ ...S3_RESOLVER, region: "😀".repeat(64) }]),
  ],
  [
    "an s3 region of 65 astral characters is too long",
    withResolvers([{ ...S3_RESOLVER, region: "😀".repeat(65) }]),
  ],
  ["an s3 region that is not a string", withResolvers([{ ...S3_RESOLVER, region: 1 }])],
  ["an s3 bucket that is too short", withResolvers([{ ...S3_RESOLVER, bucket: "ab" }])],
  ["an s3 bucket with uppercase", withResolvers([{ ...S3_RESOLVER, bucket: "Media" }])],
  ["an s3 bucket with consecutive dots", withResolvers([{ ...S3_RESOLVER, bucket: "a..b" }])],
  ["an s3 bucket shaped like an address", withResolvers([{ ...S3_RESOLVER, bucket: "10.0.0.1" }])],
  ["an s3 bucket that is not a string", withResolvers([{ ...S3_RESOLVER, bucket: null }])],
  ["an s3 path style that is not a boolean", withResolvers([{ ...S3_RESOLVER, pathStyle: "y" }])],
  [
    "a dotted bucket without path style",
    withResolvers([{ ...S3_RESOLVER, bucket: "media.bucket", pathStyle: false }]),
  ],
  [
    "a dotted bucket with path style",
    withResolvers([{ ...S3_RESOLVER, bucket: "media.bucket", pathStyle: true }], {
      allowedSourceOrigins: [{ origin: "https://s3.example.com", pathPrefix: "/media.bucket" }],
    }),
  ],
  ["an empty key template", withResolvers([{ ...S3_RESOLVER, keyTemplate: "" }])],
  ["a key template with a leading slash", withResolvers([{ ...S3_RESOLVER, keyTemplate: "/{k}" }])],
  ["a key template without placeholders", withResolvers([{ ...S3_RESOLVER, keyTemplate: "a/b" }])],
  [
    "a key template with a repeated placeholder",
    withResolvers([{ ...S3_RESOLVER, keyTemplate: "{k}/{k}" }]),
  ],
  [
    "an s3 resolver outside the allowed origins",
    withResolvers([{ ...S3_RESOLVER, bucket: "other-bucket" }]),
  ],
  ["an uploadthing resolver without projects", withResolvers([{ id: "l", type: "uploadthing" }])],
  [
    "an uploadthing resolver with no projects",
    withResolvers([{ ...UPLOADTHING_RESOLVER, allowedProjectIds: [] }]),
  ],
  [
    "an uploadthing project that is not valid",
    withResolvers([{ ...UPLOADTHING_RESOLVER, allowedProjectIds: ["a.b"] }]),
  ],
  [
    "repeated uploadthing projects",
    withResolvers([{ ...UPLOADTHING_RESOLVER, allowedProjectIds: ["a", "a"] }]),
  ],
  [
    "an uploadthing resolver is not checked against the allowed origins",
    policy({ resolvers: [UPLOADTHING_RESOLVER] }),
  ],
  ["repeated resolver identifiers", withResolvers([TEMPLATE_RESOLVER, TEMPLATE_RESOLVER])],
  [
    "the first of several defects is the identifier",
    policy({ id: "Bad", qualities: [], routeClass: 1, extra: true }),
  ],
  ["a field defect comes before an unknown field", policy({ extra: true, defaultQuality: "75" })],
  [
    "a defect in an early rule comes before one in a later resolver",
    withResolvers([{ id: "Bad", type: "template" }], {
      allowedSourceOrigins: [{ origin: "https://uploads.example.com", pathPrefix: "x" }],
    }),
  ],
  [
    "an item defect comes before the list being empty elsewhere",
    policy({ qualities: [0], allowedSourceOrigins: [] }),
  ],
  [
    "a nested unknown field comes before a top-level one",
    policy({ extra: 1, allowedSourceOrigins: [{ origin: "https://a.test", more: 1 }] }),
  ],
  [
    "placeholder keys that look like array indexes are read first",
    withResolvers([
      {
        ...TEMPLATE_RESOLVER,
        placeholders: { folder: { allowed: "a" }, "1": { any: true } },
      },
    ]),
  ],
  [
    "a transform defect in a resolver comes after a later field's type defect",
    policy({
      allowedSourceOrigins: [{ origin: "https://uploads.example.com", pathPrefix: "files" }],
      resolvers: 1,
    }),
  ],
];

/** Policies TypeScript accepts whose origins the Go port cannot read. */
const STRICTER_POLICY_DOCUMENTS: readonly (readonly [string, string])[] = [
  [
    "an internationalized origin",
    policy({ allowedSourceOrigins: [{ origin: "https://bücher.example" }] }),
  ],
  ["an IPv6 origin", policy({ allowedSourceOrigins: [{ origin: "https://[2001:db8::1]" }] })],
  ["a shorthand IPv4 origin", policy({ allowedSourceOrigins: [{ origin: "https://127.1" }] })],
];

const ORIGIN_RULE_DOCUMENTS: readonly (readonly [string, string])[] = [
  ["one origin", '[{"origin":"https://uploads.example.com"}]'],
  [
    "origins with prefixes",
    '[{"origin":"https://a.example.com","pathPrefix":"/x/"},{"pathPrefix":"/y","origin":"https://a.example.com:8443"}]',
  ],
  ["an origin with a lone fragment and query mark", '[{"origin":"https://a.example.com/?#"}]'],
  ["an empty list", "[]"],
  ["not a list", '{"origin":"https://uploads.example.com"}'],
  ["null", "null"],
  ["a rule that is null", "[null]"],
  ["a rule with two unknown fields", '[{"origin":"https://a.test","b":1,"a":2}]'],
  ["a prefix with a query", '[{"origin":"https://a.test","pathPrefix":"/a?b"}]'],
  ["a null prefix", '[{"origin":"https://a.test","pathPrefix":null}]'],
  ["a second rule that is invalid", '[{"origin":"https://a.test"},{"origin":"ftp://a.test"}]'],
  ["duplicates", '[{"origin":"https://a.test"},{"origin":"https://A.test/"}]'],
];

const RESOLVER_DOCUMENTS: readonly (readonly [string, string])[] = [
  ["a template", JSON.stringify(TEMPLATE_RESOLVER)],
  ["a hostname template", JSON.stringify(HOST_TEMPLATE_RESOLVER)],
  ["an s3 resolver", JSON.stringify(S3_RESOLVER)],
  ["a virtual-hosted s3 resolver", JSON.stringify(VIRTUAL_S3_RESOLVER)],
  ["an uploadthing resolver", JSON.stringify(UPLOADTHING_RESOLVER)],
  [
    "an s3 endpoint is canonicalized",
    JSON.stringify({ ...S3_RESOLVER, endpoint: "HTTPS://S3.Example.com:443/" }),
  ],
  [
    "fields in another order",
    '{"placeholders":{"k":{}},"url":"https://a.test/{k}","type":"template","id":"t"}',
  ],
  ["not an object", '"template"'],
  ["null", "null"],
  ["a type that is not a string", '{"id":"t","type":1}'],
  ["an empty object", "{}"],
  ["a template with s3 fields", JSON.stringify({ ...TEMPLATE_RESOLVER, bucket: "media-bucket" })],
  ["an s3 resolver missing its key template", JSON.stringify(without(S3_RESOLVER, "keyTemplate"))],
  [
    "an s3 key template with a bad literal",
    JSON.stringify({ ...S3_RESOLVER, keyTemplate: "a b/{k}" }),
  ],
  [
    "a template with a placeholder repeated across host and path",
    '{"id":"t","type":"template","url":"https://{k}.a.test/{k}","placeholders":{"k":{"allowed":["a"]}}}',
  ],
];

const URL_TEMPLATES: readonly string[] = [
  "https://uploads.example.com/files/{folder}/{file}",
  "https://{project}.ufs.sh/f/{file}",
  "https://{project}.ufs.sh",
  "https://{project}.ufs.sh/",
  "https://a.test/{k}",
  "https://a.test/x~y/{k}/z.webp",
  "https://A.Test/{k}",
  "https://a_b.test/{k}",
  "http://a.test/{k}",
  "HTTPS://a.test/{k}",
  "https:///{k}",
  "https://a.test/{k}?x=1",
  "https://a.test/{k}#x",
  "https://user@a.test/{k}",
  "https://{a}.{b}.test/{k}",
  "https://x{a}.test/{k}",
  "https://a.test:8443/{k}",
  "https://a..test/{k}",
  "https://a.test/{k}/",
  "https://a.test//{k}",
  "https://a.test/{k}/{k}",
  "https://{k}.a.test/{k}",
  "https://a.test/x{k}",
  "https://a.test/{K}",
  "https://a.test/{1k}",
  "https://a.test/{k}/a b",
  "https://a.test/{k}/..",
  "https://a.test/{k}/.",
  "https://a.test/{k}/%41",
  "https://a.test/files",
  `https://a.test/{${"k".repeat(32)}}`,
  `https://a.test/{${"k".repeat(33)}}`,
  `https://${"a".repeat(63)}.test/{k}`,
  `https://${"a".repeat(64)}.test/{k}`,
  "",
];

const KEY_TEMPLATES: readonly string[] = [
  "{object}",
  "tenants/{tenant}/{object}",
  "a.b/c~d/{k}.x/{j}",
  "",
  "/{k}",
  "{k}/",
  "a/b",
  "{k}/{k}",
  "a//{k}",
  "x{k}",
  "{k}/a b",
  "{k}/..",
  "{K}",
];

const REFERENCES: readonly (readonly [JsonObject, readonly string[]])[] = [
  [TEMPLATE_RESOLVER, ["a", "file.mp4"]],
  [TEMPLATE_RESOLVER, ["b", "x_y-z.1"]],
  [TEMPLATE_RESOLVER, ["c", "file.mp4"]],
  [TEMPLATE_RESOLVER, ["a"]],
  [TEMPLATE_RESOLVER, ["a", "file.mp4", "extra"]],
  [TEMPLATE_RESOLVER, []],
  [TEMPLATE_RESOLVER, ["a", ".."]],
  [TEMPLATE_RESOLVER, ["a", "."]],
  [TEMPLATE_RESOLVER, ["a", "..."]],
  [TEMPLATE_RESOLVER, ["a", ""]],
  [TEMPLATE_RESOLVER, ["a", "a b"]],
  [TEMPLATE_RESOLVER, ["a", "a/b"]],
  [TEMPLATE_RESOLVER, ["a", "ü"]],
  [TEMPLATE_RESOLVER, ["a", "a".repeat(512)]],
  [TEMPLATE_RESOLVER, ["a", "a".repeat(513)]],
  [HOST_TEMPLATE_RESOLVER, ["abc123", "file"]],
  [HOST_TEMPLATE_RESOLVER, ["Def_456", "file"]],
  [HOST_TEMPLATE_RESOLVER, ["def_456", "file"]],
  [S3_RESOLVER, ["acme", "report.pdf"]],
  [S3_RESOLVER, ["acme"]],
  [VIRTUAL_S3_RESOLVER, ["report.pdf"]],
  [UPLOADTHING_RESOLVER, ["abc123", "file"]],
  [UPLOADTHING_RESOLVER, ["other", "file"]],
  [UPLOADTHING_RESOLVER, ["abc123"]],
];

const EXPANSIONS: readonly (readonly [JsonObject, readonly string[]])[] = [
  [TEMPLATE_RESOLVER, ["a", "file.mp4"]],
  [TEMPLATE_RESOLVER, ["a", "x~y_z-1.webp"]],
  [TEMPLATE_RESOLVER, ["a"]],
  [HOST_TEMPLATE_RESOLVER, ["abc123", "file"]],
  [
    {
      id: "root",
      type: "template",
      url: "https://{h}.a.test",
      placeholders: { h: { allowed: ["x", "y"] } },
    },
    ["x"],
  ],
  [
    {
      id: "deep",
      type: "template",
      url: "https://a.test/a/b/{k}/c/{j}",
      placeholders: { k: {}, j: {} },
    },
    ["1", "2"],
  ],
  [{ id: "first", type: "template", url: "https://a.test/{k}/c", placeholders: { k: {} } }, ["1"]],
  [S3_RESOLVER, ["acme", "report.pdf"]],
  [S3_RESOLVER, ["acme"]],
  [VIRTUAL_S3_RESOLVER, ["report.pdf"]],
  [{ ...S3_RESOLVER, keyTemplate: "{object}" }, ["report.pdf"]],
  [{ ...VIRTUAL_S3_RESOLVER, keyTemplate: "a/b/{object}" }, ["report.pdf"]],
  [{ ...S3_RESOLVER, bucket: "media.bucket" }, ["acme", "report.pdf"]],
  [UPLOADTHING_RESOLVER, ["abc123", "file"]],
  [UPLOADTHING_RESOLVER, ["abc123"]],
];

const URI_COMPONENTS: readonly string[] = [
  "",
  "plain",
  "a b",
  "a/b?c=d&e#f",
  "-_.!~*'()",
  ";,/?:@&=+$#",
  "ü",
  "😀",
  "100%",
  "\u0000\u007f",
];

function portPart(part: TemplatePart): PortTemplatePart {
  return part.kind === "placeholder"
    ? { placeholder: true, value: part.name }
    : { placeholder: false, value: part.value };
}

function urlTemplateVector(template: string): UrlTemplateVector {
  try {
    const parsed = parseUrlTemplate(template);

    return {
      template,
      parsed: {
        hostLabels: parsed.hostLabels.map(portPart),
        pathSegments: parsed.pathSegments.map(portPart),
        placeholders: parsed.placeholders,
        hostPlaceholder: parsed.hostPlaceholder ?? null,
      },
      error: null,
    };
  } catch (error) {
    if (!(error instanceof ResolverTemplateError)) throw error;

    return { template, parsed: null, error: error.message };
  }
}

function keyTemplateVector(template: string): KeyTemplateVector {
  try {
    const parsed = parseKeyTemplate(template);

    return {
      template,
      parsed: { segments: parsed.segments.map(portPart), placeholders: parsed.placeholders },
      error: null,
    };
  } catch (error) {
    if (!(error instanceof ResolverTemplateError)) throw error;

    return { template, parsed: null, error: error.message };
  }
}

/** The fixture resolvers are literals of this file; the schema turns one into a policy. */
function resolverPolicy(resolver: JsonObject): SourceResolverPolicy {
  return SOURCE_RESOLVER_SCHEMA.parse(resolver);
}

function referenceVector(resolver: JsonObject, segments: readonly string[]): ReferenceVector {
  const reference = parseSourceReference(resolverPolicy(resolver), segments);

  return {
    resolver: JSON.stringify(resolver),
    segments,
    reference:
      reference === undefined ? null : { sourceId: reference.sourceId, values: reference.values },
  };
}

function expansionVector(resolver: JsonObject, values: readonly string[]): ExpansionVector {
  const parsed = resolverPolicy(resolver);
  let publicLocation: string | null = null;
  let s3Location: ExpansionVector["s3Location"] = null;
  try {
    if (parsed.type === "s3") s3Location = expandS3Resolver(parsed, values);
    else publicLocation = expandPublicResolver(parsed, values);
  } catch (error) {
    // Values that do not fit the template leave both locations null.
    if (!(error instanceof ResolverTemplateError)) throw error;
  }

  return {
    resolver: JSON.stringify(resolver),
    values,
    publicLocation,
    s3Location,
    originPrefixes: resolverOriginPrefixes(parsed),
  };
}

// Keys and cache names

const KEY_HEX = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f";
const OTHER_KEY_HEX = "ff".repeat(32);

const CAPABILITY_KEY_VALUES: readonly string[] = [
  KEY_HEX,
  KEY_HEX.toUpperCase(),
  base64Url(unhex(KEY_HEX)),
  base64Url(unhex(OTHER_KEY_HEX)),
  "_".repeat(43),
  `${"A".repeat(42)}B`,
  `${base64Url(unhex(KEY_HEX))}=`,
  btoa(String.fromCharCode(...unhex(OTHER_KEY_HEX))),
  base64Url(unhex(KEY_HEX)).slice(0, 42),
  `${base64Url(unhex(KEY_HEX))}A`,
  KEY_HEX.slice(2),
  `${KEY_HEX}00`,
  "",
  "not a key",
  "A",
];

function capabilityKeyVector(value: string): CapabilityKeyVector {
  try {
    const key = decodeCapabilityKey(value);

    return { value, hex: hex(key), encoded: encodeCapabilityKey(key) };
  } catch {
    return { value, hex: null, encoded: null };
  }
}

const R2_KEY_INPUTS: readonly (readonly [RouteClass, OptimizationInput, number, number])[] = [
  ["public", { type: "source" }, 640, 75],
  ["private", { type: "master", kind: "video" }, 1920, 90],
  ["public", { type: "master", kind: "pdf" }, 24, 1],
];

async function cacheIdentityVector(
  spaceId: string,
  sourceId: string,
): Promise<CacheIdentityVector> {
  return {
    spaceId,
    sourceId,
    masterKeys: {
      video: await buildMasterPreviewKey(spaceId, sourceId, "video"),
      pdf: await buildMasterPreviewKey(spaceId, sourceId, "pdf"),
    },
    masterPurgePrefix: await buildMasterPurgePrefix(spaceId, sourceId),
    cachePurgePrefixes: {
      public: await buildR2CachePurgePrefix("public", spaceId, sourceId),
      private: await buildR2CachePurgePrefix("private", spaceId, sourceId),
    },
    cacheTag: await buildSourceCacheTag(spaceId, sourceId),
    r2Keys: await Promise.all(
      R2_KEY_INPUTS.map(async ([routeClass, input, width, quality]) => ({
        routeClass,
        master: input.type === "master" ? input.kind : null,
        width,
        quality,
        key: await buildR2CacheKey({ routeClass, spaceId, sourceId, input, width, quality }),
      })),
    ),
  };
}

// Source Capabilities

const KID = "fixture-key-2026-07";
const SPACE = "fixture-space";
const NOW = 1_800_000_060;
const IAT = 1_800_000_000;
const EXP = 1_800_003_600;
const LOCATOR = "https://sources.example.test/objects/document.pdf?signature=a&b=<c>";
const ORIGINS: readonly SourceOriginRule[] = [
  { origin: "https://sources.example.test", pathPrefix: "/objects" },
];

const JOB_CLAIMS: SourceCapabilityClaims = {
  space_id: SPACE,
  source_id: "pdf-source-01",
  purpose: "preview_job",
  kind: "pdf",
  iat: IAT,
  exp: EXP,
  locator: LOCATOR,
};

const IMAGE_CLAIMS: SourceCapabilityClaims = {
  space_id: SPACE,
  source_id: "image/source 01 ü",
  purpose: "image_source",
  iat: IAT,
  exp: EXP,
  locator: LOCATOR,
};

const DELIVERY_CLAIMS: SourceCapabilityClaims = {
  space_id: SPACE,
  source_id: "delivery-source-01",
  purpose: "source_delivery",
  iat: IAT,
  exp: EXP,
  locator: LOCATOR,
};

const MASTER_CLAIMS: SourceCapabilityClaims = {
  space_id: SPACE,
  source_id: "video-source-01",
  purpose: "master_preview",
  kind: "video",
  iat: IAT,
  exp: EXP,
};

function iv(seed: number): Uint8Array<ArrayBuffer> {
  return Uint8Array.from({ length: 12 }, (_, index) => (seed + index) % 256);
}

const ISSUES: readonly (readonly [string, SourceCapabilityClaims, string, string, Uint8Array])[] = [
  ["a preview job", JOB_CLAIMS, KID, KEY_HEX, iv(0)],
  ["an image source", IMAGE_CLAIMS, KID, KEY_HEX, iv(12)],
  ["a source delivery", DELIVERY_CLAIMS, KID, KEY_HEX, iv(24)],
  ["a master preview", MASTER_CLAIMS, "k", OTHER_KEY_HEX, iv(36)],
  ["the longest lifetime", { ...JOB_CLAIMS, exp: IAT + 86_400 }, KID, KEY_HEX, iv(48)],
  ["a lifetime that is too long", { ...JOB_CLAIMS, exp: IAT + 86_401 }, KID, KEY_HEX, iv(0)],
  ["an expiry at issuance", { ...JOB_CLAIMS, exp: IAT }, KID, KEY_HEX, iv(0)],
  ["an expiry before issuance", { ...JOB_CLAIMS, exp: IAT - 1 }, KID, KEY_HEX, iv(0)],
  ["an empty source ID", { ...JOB_CLAIMS, source_id: "" }, KID, KEY_HEX, iv(0)],
  ["a source ID of 512 bytes", { ...JOB_CLAIMS, source_id: "é".repeat(256) }, KID, KEY_HEX, iv(60)],
  [
    "a source ID of 513 bytes",
    { ...JOB_CLAIMS, source_id: `${"é".repeat(256)}a` },
    KID,
    KEY_HEX,
    iv(0),
  ],
  [
    "an insecure locator",
    { ...JOB_CLAIMS, locator: "http://sources.example.test/a" },
    KID,
    KEY_HEX,
    iv(0),
  ],
  ["a locator that is not a URL", { ...JOB_CLAIMS, locator: "objects/a" }, KID, KEY_HEX, iv(0)],
  [
    "a locator with credentials",
    { ...JOB_CLAIMS, locator: "https://user:pw@sources.example.test/a" },
    KID,
    KEY_HEX,
    iv(0),
  ],
  [
    "a locator with a fragment",
    { ...JOB_CLAIMS, locator: "https://sources.example.test/a#b" },
    KID,
    KEY_HEX,
    iv(0),
  ],
  [
    "a locator that is too large",
    { ...JOB_CLAIMS, locator: `https://sources.example.test/${"a".repeat(4096)}` },
    KID,
    KEY_HEX,
    iv(0),
  ],
  ["a key ID with a dot", JOB_CLAIMS, "bad.kid", KEY_HEX, iv(0)],
  ["an empty key ID", JOB_CLAIMS, "", KEY_HEX, iv(0)],
  ["a short IV", JOB_CLAIMS, KID, KEY_HEX, iv(0).slice(0, 11)],
  ["a short key", JOB_CLAIMS, KID, KEY_HEX.slice(2), iv(0)],
];

async function issueVector(
  name: string,
  claims: SourceCapabilityClaims,
  kid: string,
  keyHex: string,
  ivBytes: Uint8Array,
): Promise<CapabilityIssueVector> {
  const base = { name, claims, kid, keyHex, ivHex: hex(ivBytes) };
  try {
    const token = await issueSourceCapabilityWithIv(claims, { kid, key: unhex(keyHex) }, ivBytes);

    return { ...base, token, errorCode: null };
  } catch (error) {
    if (!(error instanceof ProtocolError)) throw error;

    return { ...base, token: null, errorCode: error.code };
  }
}

function frame(values: readonly string[]): Uint8Array<ArrayBuffer> {
  const encoder = new TextEncoder();
  const encoded = values.map((value) => encoder.encode(value));
  const output = new Uint8Array(encoded.reduce((total, value) => total + 4 + value.byteLength, 0));
  const view = new DataView(output.buffer);
  let offset = 0;
  for (const value of encoded) {
    view.setUint32(offset, value.byteLength, false);
    output.set(value, offset + 4);
    offset += 4 + value.byteLength;
  }

  return output;
}

/** Seals arbitrary plaintext as a v1 envelope, for claim sets no issuer would write. */
async function seal(
  plaintext: Uint8Array<ArrayBuffer>,
  purpose: string,
  options: { spaceId?: string; kid?: string; keyHex?: string; seed?: number } = {},
): Promise<string> {
  const kid = options.kid ?? KID;
  const nonce = iv(options.seed ?? 100);
  const key = await crypto.subtle.importKey(
    "raw",
    unhex(options.keyHex ?? KEY_HEX),
    { name: "AES-GCM" },
    false,
    ["encrypt"],
  );
  const ciphertext = await crypto.subtle.encrypt(
    {
      name: "AES-GCM",
      iv: nonce,
      additionalData: frame(["v1", options.spaceId ?? SPACE, kid, purpose]),
      tagLength: 128,
    },
    key,
    plaintext,
  );

  return `v1.${kid}.${base64Url(nonce)}.${base64Url(new Uint8Array(ciphertext))}`;
}

function sealText(text: string, purpose = "preview_job"): Promise<string> {
  return seal(new TextEncoder().encode(text), purpose);
}

function sealClaims(changes: JsonObject, omitted: readonly string[] = []): Promise<string> {
  const entries = Object.entries({ ...JOB_CLAIMS, ...changes }).filter(
    ([field]) => !omitted.includes(field),
  );

  return sealText(JSON.stringify(Object.fromEntries(entries)));
}

interface Verification {
  name: string;
  token: string;
  spaceId?: string;
  expectedPurpose?: SourceCapabilityClaims["purpose"];
  keys?: Readonly<Record<string, string>>;
  now?: number;
  allowedSourceOrigins?: readonly SourceOriginRule[];
  expectedSourceId?: string;
  expectedKind?: PreviewKind;
  port?: Port;
}

async function verificationVector(input: Verification): Promise<CapabilityVerificationVector> {
  const vector = {
    name: input.name,
    token: input.token,
    spaceId: input.spaceId ?? SPACE,
    expectedPurpose: input.expectedPurpose ?? "preview_job",
    keys: input.keys ?? { [KID]: KEY_HEX },
    now: input.now ?? NOW,
    allowedSourceOrigins: input.allowedSourceOrigins ?? ORIGINS,
    expectedSourceId: input.expectedSourceId ?? null,
    expectedKind: input.expectedKind ?? null,
    port: input.port ?? "same",
  };
  const keys = new Map(Object.entries(vector.keys).map(([kid, key]) => [kid, unhex(key)]));
  const options = {
    spaceId: vector.spaceId,
    expectedPurpose: vector.expectedPurpose,
    keys,
    now: vector.now,
    allowedSourceOrigins: vector.allowedSourceOrigins,
  };
  if (input.expectedSourceId !== undefined) {
    Object.assign(options, { expectedSourceId: input.expectedSourceId });
  }
  if (input.expectedKind !== undefined)
    Object.assign(options, { expectedKind: input.expectedKind });
  try {
    const claims = await verifySourceCapability(vector.token, options);

    return { ...vector, claims, errorCode: null };
  } catch (error) {
    if (!(error instanceof ProtocolError)) throw error;

    return { ...vector, claims: null, errorCode: error.code };
  }
}

function replaceSegment(token: string, index: number, value: string): string {
  const parts = token.split(".");
  parts[index] = value;

  return parts.join(".");
}

async function buildVerifications(): Promise<CapabilityVerificationVector[]> {
  const issue = (claims: SourceCapabilityClaims, seed: number, kid = KID, keyHex = KEY_HEX) =>
    issueSourceCapabilityWithIv(claims, { kid, key: unhex(keyHex) }, iv(seed));
  const job = await issue(JOB_CLAIMS, 0);
  const image = await issue(IMAGE_CLAIMS, 12);
  const delivery = await issue(DELIVERY_CLAIMS, 24);
  const master = await issue(MASTER_CLAIMS, 36);
  const ciphertext = job.split(".")[3] ?? "";
  const flipped = `${ciphertext.startsWith("A") ? "B" : "A"}${ciphertext.slice(1)}`;
  const inputs: Verification[] = [
    { name: "a preview job", token: job },
    {
      name: "a preview job the route names exactly",
      token: job,
      expectedSourceId: "pdf-source-01",
      expectedKind: "pdf",
    },
    { name: "an image source", token: image, expectedPurpose: "image_source" },
    { name: "a source delivery", token: delivery, expectedPurpose: "source_delivery" },
    { name: "a master preview", token: master, expectedPurpose: "master_preview" },
    {
      name: "a master preview needs no allowed origins",
      token: master,
      expectedPurpose: "master_preview",
      allowedSourceOrigins: [],
      expectedKind: "video",
    },
    {
      name: "a second accepted key",
      token: await issue(JOB_CLAIMS, 1, "second", OTHER_KEY_HEX),
      keys: { [KID]: KEY_HEX, second: OTHER_KEY_HEX },
    },
    { name: "valid at the issuance second", token: job, now: IAT },
    { name: "valid one second before expiry", token: job, now: EXP - 1 },
    { name: "expired at the expiry second", token: job, now: EXP },
    { name: "not yet valid", token: job, now: IAT - 1 },
    { name: "another Space", token: job, spaceId: "other-space" },
    { name: "another purpose", token: job, expectedPurpose: "image_source" },
    { name: "another source", token: job, expectedSourceId: "other-source" },
    { name: "another kind", token: job, expectedKind: "video" },
    { name: "an unknown key", token: job, keys: { other: KEY_HEX } },
    { name: "no keys", token: job, keys: {} },
    { name: "the wrong key under the right ID", token: job, keys: { [KID]: OTHER_KEY_HEX } },
    { name: "a key that is too short", token: job, keys: { [KID]: KEY_HEX.slice(2) } },
    { name: "a locator outside the allowed origins", token: job, allowedSourceOrigins: [] },
    {
      name: "a locator outside the allowed prefix",
      token: job,
      allowedSourceOrigins: [{ origin: "https://sources.example.test", pathPrefix: "/other" }],
    },
    { name: "three segments", token: job.split(".").slice(0, 3).join(".") },
    { name: "five segments", token: `${job}.extra` },
    { name: "an empty token", token: "" },
    { name: "an unknown version", token: replaceSegment(job, 0, "v2") },
    { name: "a key ID with a space", token: replaceSegment(job, 1, "bad kid") },
    { name: "an empty key ID", token: replaceSegment(job, 1, "") },
    { name: "an IV with padding", token: replaceSegment(job, 2, "AAECAwQFBgcICQoL=") },
    { name: "an IV that is too short", token: replaceSegment(job, 2, "AAECAwQFBgcICQo") },
    { name: "an IV with stray bits", token: replaceSegment(job, 2, "AAECAwQFBgcICQoLAB") },
    { name: "an empty IV", token: replaceSegment(job, 2, "") },
    { name: "an empty ciphertext", token: replaceSegment(job, 3, "") },
    { name: "a ciphertext shorter than its tag", token: replaceSegment(job, 3, "AAAA") },
    { name: "a ciphertext outside the alphabet", token: replaceSegment(job, 3, "a+b/") },
    { name: "a tampered ciphertext", token: replaceSegment(job, 3, flipped) },
    { name: "a tampered IV", token: replaceSegment(job, 2, "AQECAwQFBgcICQoL") },
    { name: "a token that is too large", token: `${job}${"A".repeat(8192)}` },
    { name: "plaintext that is not JSON", token: await sealText("not json") },
    {
      name: "plaintext that is not UTF-8",
      token: await seal(Uint8Array.from([0x7b, 0xff, 0x7d]), "preview_job"),
    },
    {
      name: "plaintext behind a byte order mark",
      token: await sealText(`\uFEFF${JSON.stringify(JOB_CLAIMS)}`),
    },
    { name: "claims that are a list", token: await sealText("[]") },
    { name: "claims that are null", token: await sealText("null") },
    { name: "claims in another key order", token: await sealClaims({}) },
    { name: "an unknown claim", token: await sealClaims({ extra: true }) },
    { name: "a missing Space claim", token: await sealClaims({}, ["space_id"]) },
    { name: "a Space claim that is not a string", token: await sealClaims({ space_id: 1 }) },
    { name: "a source claim that is not a string", token: await sealClaims({ source_id: null }) },
    { name: "an empty source claim", token: await sealClaims({ source_id: "" }) },
    {
      name: "a source claim of 513 bytes",
      token: await sealClaims({ source_id: "a".repeat(513) }),
    },
    { name: "a purpose claim that is not a string", token: await sealClaims({ purpose: 1 }) },
    { name: "a fractional issuance time", token: await sealClaims({ iat: IAT + 0.5 }) },
    { name: "an expiry time as a string", token: await sealClaims({ exp: String(EXP) }) },
    { name: "a lifetime that is too long", token: await sealClaims({ exp: IAT + 86_401 }) },
    { name: "an expiry before issuance", token: await sealClaims({ iat: NOW, exp: NOW }) },
    { name: "a locator claim that is not a string", token: await sealClaims({ locator: 1 }) },
    { name: "a kind claim that is not a string", token: await sealClaims({ kind: 1 }) },
    { name: "an unknown kind claim", token: await sealClaims({ kind: "image" }) },
    { name: "a missing kind claim", token: await sealClaims({}, ["kind"]) },
    { name: "a missing locator claim", token: await sealClaims({}, ["locator"]) },
    {
      name: "a kind claim on an image source",
      token: await seal(
        new TextEncoder().encode(JSON.stringify({ ...IMAGE_CLAIMS, kind: "pdf" })),
        "image_source",
      ),
      expectedPurpose: "image_source",
    },
    {
      name: "a purpose claim that differs from the sealed purpose",
      token: await sealClaims({ purpose: "image_source" }),
    },
    {
      name: "a Space claim that differs from the sealed Space",
      token: await sealClaims({ space_id: "other-space" }),
    },
    {
      name: "a locator claim that is too large",
      token: await sealClaims({
        locator: `https://sources.example.test/objects/${"a".repeat(4096)}`,
      }),
    },
    { name: "an insecure locator claim", token: await sealClaims({ locator: "http://a.test/b" }) },
    {
      name: "a locator claim with dot segments leaving the prefix",
      token: await sealClaims({ locator: "https://sources.example.test/objects/../secret" }),
    },
    {
      name: "a locator claim Go cannot read",
      token: await sealClaims({ locator: "https://sources.example.test/objects/a|b" }),
      port: "stricter",
    },
  ];

  return Promise.all(inputs.map(verificationVector));
}

// Edge configuration

const REFRESH_REPORTS: readonly string[] = [
  '{"generation":0}',
  '{"generation":42}',
  '{"generation":9007199254740991}',
  '{"generation":4.0}',
  '{"generation":-1}',
  '{"generation":1.5}',
  '{"generation":"1"}',
  '{"generation":9007199254740992}',
  '{"generation":null}',
  "{}",
  '{"generation":1,"extra":true}',
  '{"extra":true}',
  "[]",
  "null",
  "1",
];

const SERVING_GENERATIONS: readonly string[] = [
  "0",
  "42",
  "9007199254740991",
  "9007199254740992",
  "9999999999999999",
  "10000000000000000",
  "",
  "-1",
  "01",
  "1.5",
  " 1",
  "1 ",
  "1e3",
  "+1",
  "٣",
];

function refreshReportVector(input: string): RefreshReportVector {
  try {
    return {
      input,
      generation: parseEdgeConfigRefreshReport(decode(input)).generation,
      error: null,
    };
  } catch (error) {
    if (!(error instanceof EdgeConfigValidationError)) throw error;

    return { input, generation: null, error: error.message };
  }
}

interface SnapshotInput {
  name: string;
  generation: number;
  generatedAt: string;
  spaces: readonly string[];
  capabilityKeys: readonly (readonly [string, readonly (readonly [string, string])[]])[];
}

const SNAPSHOTS: readonly SnapshotInput[] = [
  {
    name: "an empty registry",
    generation: 0,
    generatedAt: "2026-07-01T00:00:00.000Z",
    spaces: [],
    capabilityKeys: [],
  },
  {
    name: "Spaces with keys",
    generation: 7,
    generatedAt: "2026-12-08T09:10:11.012Z",
    spaces: [
      policy({ id: "example-private", routeClass: "private" }),
      withResolvers(
        [TEMPLATE_RESOLVER, HOST_TEMPLATE_RESOLVER, S3_RESOLVER, UPLOADTHING_RESOLVER],
        {},
      ),
      policy({ id: "no-keys" }),
    ],
    capabilityKeys: [
      ["example-private", [["key-2026-07", KEY_HEX]]],
      [
        "example-public",
        [
          ["first", KEY_HEX],
          ["second", OTHER_KEY_HEX],
        ],
      ],
    ],
  },
  {
    name: "identifiers that look like array indexes are written first",
    generation: 9_007_199_254_740_991,
    generatedAt: "2027-01-02T03:04:05.600Z",
    spaces: [
      policy({ id: "zeta" }),
      policy({ id: "10" }),
      policy({ id: "9" }),
      policy({ id: "007" }),
      policy({ id: "alpha" }),
    ],
    capabilityKeys: [
      [
        "zeta",
        [
          ["b", KEY_HEX],
          ["2", OTHER_KEY_HEX],
          ["a", KEY_HEX],
          ["10", OTHER_KEY_HEX],
          ["01", KEY_HEX],
          ["4294967294", OTHER_KEY_HEX],
          ["4294967295", KEY_HEX],
          ["-1", OTHER_KEY_HEX],
        ],
      ],
      ["9", [["0", KEY_HEX]]],
      ["unknown-space", [["ignored", KEY_HEX]]],
    ],
  },
  {
    name: "strings JSON.stringify leaves alone",
    generation: 1,
    generatedAt: "2026-07-01T00:00:00.001Z",
    spaces: [
      policy({
        allowedSourceOrigins: [
          { origin: "https://amp.example.com", pathPrefix: '/a&b/<c>/\u2028/é/😀/"q"\\/\u0007' },
        ],
      }),
    ],
    capabilityKeys: [],
  },
];

function snapshotPolicy(text: string): SpacePolicy {
  return SPACE_POLICY_SCHEMA.parse(decode(text));
}

function snapshotVector(input: SnapshotInput): EdgeSnapshotVector {
  const capabilityKeys = new Map(
    input.capabilityKeys.map(([spaceId, keys]) => [
      spaceId,
      new Map(keys.map(([keyId, key]) => [keyId, unhex(key)])),
    ]),
  );
  const wire = serializeEdgeConfigSnapshot(
    { generation: input.generation, spaces: input.spaces.map(snapshotPolicy), capabilityKeys },
    new Date(input.generatedAt),
  );

  return { ...input, body: JSON.stringify(wire) };
}

// Job and internal wire

const SUBMISSIONS: readonly (readonly [string, string])[] = [
  ["a submission", '{"sourceCapability":"v1.kid.iv.ciphertext"}'],
  ["an empty capability", '{"sourceCapability":""}'],
  ["a capability that is not a string", '{"sourceCapability":1}'],
  ["a missing capability", "{}"],
  ["an unknown field", '{"sourceCapability":"a","extra":1}'],
  ["two unknown fields", '{"b":1,"sourceCapability":"a","a":2}'],
  ["unknown fields that look like array indexes", '{"b":1,"2":1,"sourceCapability":"a","1":2}'],
  ["a missing capability beside an unknown field", '{"extra":1}'],
  ["an unknown field named with a quote", '{"sourceCapability":"a","q\\"\\\\":1}'],
  ["a list", "[]"],
  ["null", "null"],
  ["a string", '"v1.kid.iv.ciphertext"'],
  ["a number", "1"],
  ["a repeated key keeps its last value", '{"sourceCapability":1,"sourceCapability":"a"}'],
];

const SUBMISSIONS_V2: readonly (readonly [string, string])[] = [
  ["an empty object", "{}"],
  ["a field", '{"sourceCapability":"a"}'],
  ["a list", "[]"],
  ["null", "null"],
];

const HEARTBEATS: readonly (readonly [string, string])[] = [
  ["a heartbeat", '{"processingToken":"token"}'],
  ["an empty token", '{"processingToken":""}'],
  ["a missing token", "{}"],
  ["an unknown field", '{"processingToken":"token","kind":"video"}'],
  ["a boolean", "true"],
];

const COMPLETION: JsonObject = {
  processingToken: "token",
  masterKey: "masters/v1/example/fingerprint/video.webp",
  width: 1920,
  height: 1080,
  format: "webp",
  objectEtag: '"etag"',
};

function completion(changes: JsonObject, omitted: readonly string[] = []): string {
  const entries = Object.entries({ ...COMPLETION, ...changes }).filter(
    ([field]) => !omitted.includes(field),
  );

  return JSON.stringify(Object.fromEntries(entries));
}

const COMPLETIONS: readonly (readonly [string, string])[] = [
  ["a completion", completion({})],
  ["an empty etag", completion({ objectEtag: "" })],
  ["negative dimensions", completion({ width: -1, height: 0 })],
  ["an empty master key", completion({ masterKey: "" })],
  ["a fractional width", completion({ width: 1.5 })],
  ["a height as a string", completion({ height: "1080" })],
  ["another format", completion({ format: "png" })],
  ["a format that is not a string", completion({ format: 1 })],
  ["a missing format", completion({}, ["format"])],
  ["a missing etag", completion({}, ["objectEtag"])],
  ["an etag that is null", completion({ objectEtag: null })],
  ["an unknown field", completion({ extra: 1 })],
  ["a missing token and a bad format", completion({ format: "png" }, ["processingToken"])],
];

const FAILURES: readonly (readonly [string, string])[] = [
  ["a retryable failure", '{"processingToken":"token","retryable":true}'],
  [
    "a terminal failure with a code",
    '{"processingToken":"token","retryable":false,"code":"source_corrupt"}',
  ],
  ...Object.keys(FAILURE_ACTIONS).map(
    (code) =>
      [
        `the ${code} code`,
        JSON.stringify({ processingToken: "t", retryable: false, code }),
      ] as const,
  ),
  ["an unknown code", '{"processingToken":"token","retryable":false,"code":"exploded"}'],
  [
    "an inherited property name as a code",
    '{"processingToken":"token","retryable":false,"code":"toString"}',
  ],
  ["a code that is not a string", '{"processingToken":"token","retryable":false,"code":1}'],
  ["a code that is null", '{"processingToken":"token","retryable":false,"code":null}'],
  ["a retryable flag that is not a boolean", '{"processingToken":"token","retryable":"yes"}'],
  ["a missing retryable flag", '{"processingToken":"token"}'],
  ["an unknown field", '{"processingToken":"token","retryable":true,"message":"x"}'],
];

const WAKE_REPLIES: readonly (readonly [string, string])[] = [
  ["processed", '{"result":"processed"}'],
  ["idle", '{"result":"idle"}'],
  ["an extra field is ignored", '{"result":"idle","durationMs":12}'],
  ["an unknown result", '{"result":"busy"}'],
  ["a missing result", "{}"],
  ["a result that is not a string", '{"result":1}'],
  ["a string", '"processed"'],
];

const OPTIMIZE: JsonObject = {
  spaceId: "example-public",
  input: { type: "located", sourceUrl: "https://uploads.example.com/a.jpg" },
  width: 640,
  quality: 75,
};

function optimize(changes: JsonObject, omitted: readonly string[] = []): string {
  const entries = Object.entries({ ...OPTIMIZE, ...changes }).filter(
    ([field]) => !omitted.includes(field),
  );

  return JSON.stringify(Object.fromEntries(entries));
}

const OPTIMIZE_REQUESTS: readonly (readonly [string, string])[] = [
  ["a located source", optimize({})],
  [
    "a resolved source",
    optimize({ input: { type: "resolved", resolverId: "uploads", reference: ["a", "b.jpg"] } }),
  ],
  ["a master preview", optimize({ input: { type: "master", sourceId: "s/1", kind: "pdf" } })],
  ["the widest quality range", optimize({ width: 1, quality: 100 })],
  ["a width too large for a number", optimize({}).replace('"width":640', '"width":1e400')],
  ["a quality too small for a number", optimize({}).replace('"quality":75', '"quality":-1e400')],
  ["an empty Space", optimize({ spaceId: "" })],
  ["a missing Space", optimize({}, ["spaceId"])],
  ["an input that is not an object", optimize({ input: "located" })],
  ["a missing input", optimize({}, ["input"])],
  ["an input without a type", optimize({ input: { sourceUrl: "https://a.test/b" } })],
  ["an input of an unknown type", optimize({ input: { type: "remote" } })],
  ["an input type that is not a string", optimize({ input: { type: 1 } })],
  ["a located input with an empty url", optimize({ input: { type: "located", sourceUrl: "" } })],
  [
    "a located input with an unknown field",
    optimize({ input: { type: "located", sourceUrl: "https://a.test/b", kind: "pdf" } }),
  ],
  [
    "a resolved input with an empty reference",
    optimize({ input: { type: "resolved", resolverId: "uploads", reference: [] } }),
  ],
  [
    "a resolved input with an empty segment",
    optimize({ input: { type: "resolved", resolverId: "uploads", reference: ["a", ""] } }),
  ],
  [
    "a resolved input whose reference is a string",
    optimize({ input: { type: "resolved", resolverId: "uploads", reference: "a/b" } }),
  ],
  [
    "a resolved input without a resolver",
    optimize({ input: { type: "resolved", reference: ["a"] } }),
  ],
  [
    "a master input of an unknown kind",
    optimize({ input: { type: "master", sourceId: "s", kind: "image" } }),
  ],
  ["a master input without a source", optimize({ input: { type: "master", kind: "video" } })],
  ["a width of zero", optimize({ width: 0 })],
  ["a negative width", optimize({ width: -640 })],
  ["a fractional width", optimize({ width: 640.5 })],
  ["a width as a string", optimize({ width: "640" })],
  ["a quality of zero", optimize({ quality: 0 })],
  ["a quality above one hundred", optimize({ quality: 101 })],
  ["a missing quality", optimize({}, ["quality"])],
  ["an unknown field", optimize({ format: "webp" })],
  ["a bad width beside a bad input", optimize({ width: 0, input: { type: "remote" } })],
  ["a list", "[]"],
];

const RESOLVE_REQUESTS: readonly (readonly [string, string])[] = [
  ["a reference", '{"spaceId":"example-public","resolverId":"uploads","reference":["a","b.mp4"]}'],
  ["an empty reference", '{"spaceId":"example-public","resolverId":"uploads","reference":[]}'],
  ["an empty segment", '{"spaceId":"example-public","resolverId":"uploads","reference":[""]}'],
  [
    "a segment that is not a string",
    '{"spaceId":"example-public","resolverId":"uploads","reference":[1]}',
  ],
  ["an empty resolver", '{"spaceId":"example-public","resolverId":"","reference":["a"]}'],
  ["a missing Space", '{"resolverId":"uploads","reference":["a"]}'],
  ["an unknown field", '{"spaceId":"s","resolverId":"uploads","reference":["a"],"kind":"pdf"}'],
  ["null", "null"],
];

function jobRepresentationVector(
  representation: PreviewJobRepresentation,
): JobRepresentationVector {
  return {
    status: representation.status,
    failureCode: representation.status === "failed" ? representation.failure.code : null,
    master:
      representation.status === "ready"
        ? {
            sourceId: representation.master.sourceId,
            kind: representation.master.kind,
            width: representation.master.width,
            height: representation.master.height,
          }
        : null,
    body: JSON.stringify(representation),
  };
}

const JOB_REPRESENTATIONS: readonly PreviewJobRepresentation[] = [
  { status: "pending" },
  { status: "processing" },
  {
    status: "ready",
    master: {
      sourceId: "uploads/a&b/<c>.mp4",
      kind: "video",
      width: 1920,
      height: 1080,
      format: "webp",
    },
  },
  {
    status: "ready",
    master: { sourceId: "sha256:é", kind: "pdf", width: 1, height: 1, format: "webp" },
  },
];

function resolveResponseVector(locator: string, expiresAt: string): ResolveResponseVector {
  const body = JSON.stringify({ locator, expiresAt: new Date(expiresAt).toISOString() });
  // The Edge reads this body with the strict schema; a body it refuses is a broken fixture.
  parseResolveResponse(decode(body));

  return { locator, expiresAt, body };
}

function executorClaimVector(claim: Omit<ExecutorClaimVector, "body">): ExecutorClaimVector {
  // The order Control's claim route writes the fields in.
  const body = JSON.stringify({
    spaceId: claim.spaceId,
    sourceId: claim.sourceId,
    kind: claim.kind,
    locator: claim.locator,
    outputKey: claim.outputKey,
    processingToken: claim.processingToken,
    executionCycle: claim.executionCycle,
    attemptNumber: claim.attemptNumber,
    allowedSourceOrigins: claim.allowedSourceOrigins,
  });
  // An Executor reads this body with the strict schema; a body it refuses is a broken fixture.
  parseExecutorClaim(decode(body));

  return { ...claim, body };
}

function named<Vector>(
  entries: readonly (readonly [string, string])[],
  build: (name: string, input: string) => Vector,
): Vector[] {
  return entries.map(([name, input]) => build(name, input));
}

export async function buildControlPortFixtures(): Promise<ControlPortFixtures> {
  const failureCodes = Object.keys(FAILURE_ACTIONS).filter(
    (code): code is JobFailureCode => code in FAILURE_ACTIONS,
  );

  return {
    policies: [
      ...named(POLICY_DOCUMENTS, (name, input) => schemaVector(SPACE_POLICY_SCHEMA, name, input)),
      ...named(STRICTER_POLICY_DOCUMENTS, (name, input) =>
        schemaVector(SPACE_POLICY_SCHEMA, name, input, "stricter"),
      ),
    ],
    originRules: named(ORIGIN_RULE_DOCUMENTS, (name, input) =>
      schemaVector(SOURCE_ORIGIN_RULES_SCHEMA, name, input),
    ),
    resolvers: named(RESOLVER_DOCUMENTS, (name, input) =>
      schemaVector(SOURCE_RESOLVER_SCHEMA, name, input),
    ),
    urlTemplates: URL_TEMPLATES.map(urlTemplateVector),
    keyTemplates: KEY_TEMPLATES.map(keyTemplateVector),
    references: REFERENCES.map(([resolver, segments]) => referenceVector(resolver, segments)),
    expansions: EXPANSIONS.map(([resolver, values]) => expansionVector(resolver, values)),
    uriComponents: URI_COMPONENTS.map((value) => [value, encodeURIComponent(value)] as const),
    capabilityKeys: CAPABILITY_KEY_VALUES.map(capabilityKeyVector),
    cacheIdentities: await Promise.all([
      cacheIdentityVector("example-public", "source/one"),
      cacheIdentityVector("example-private", "sha256:fixture-source"),
      cacheIdentityVector("a", "uploads/ü/😀 x"),
    ]),
    capabilityIssues: await Promise.all(ISSUES.map((issue) => issueVector(...issue))),
    capabilityVerifications: await buildVerifications(),
    edge: {
      servingGenerationHeader: EDGE_SERVING_GENERATION_HEADER,
      reportHeader: EDGE_REFRESH_REPORT_HEADER,
      servingGenerations: SERVING_GENERATIONS.map(
        (value) => [value, parseEdgeServingGeneration(value) ?? null] as const,
      ),
      refreshReports: REFRESH_REPORTS.map(refreshReportVector),
      snapshots: SNAPSHOTS.map(snapshotVector),
    },
    wire: {
      submissions: named(SUBMISSIONS, (name, input) =>
        wireVector(parsePreviewJobSubmission, name, input),
      ),
      submissionsV2: named(SUBMISSIONS_V2, (name, input) =>
        wireVector(parsePreviewJobSubmissionV2, name, input),
      ),
      heartbeats: named(HEARTBEATS, (name, input) =>
        wireVector(parseExecutorHeartbeatRequest, name, input),
      ),
      completions: named(COMPLETIONS, (name, input) =>
        wireVector(parseExecutorCompleteRequest, name, input),
      ),
      failures: named(FAILURES, (name, input) => wireVector(parseExecutorFailRequest, name, input)),
      wakeReplies: named(WAKE_REPLIES, (name, input) =>
        wireVector(parseExecutorWakeReply, name, input),
      ),
      optimizeRequests: named(OPTIMIZE_REQUESTS, (name, input) =>
        wireVector(parseOptimizeRequest, name, input),
      ),
      resolveRequests: named(RESOLVE_REQUESTS, (name, input) =>
        wireVector(parseResolveRequest, name, input),
      ),
    },
    jobRepresentations: [
      ...JOB_REPRESENTATIONS,
      ...failureCodes.map(createFailedJobRepresentation),
    ].map(jobRepresentationVector),
    failureActions: FAILURE_ACTIONS,
    resolveResponses: [
      resolveResponseVector(
        "https://s3.example.com/media-bucket/a?X-Amz-Signature=abc&X-Amz-Expires=600",
        "2026-12-08T09:20:11.012Z",
      ),
      resolveResponseVector("https://abc123.ufs.sh/f/<file>", "2026-12-08T09:20:11.000Z"),
    ],
    executorClaims: [
      executorClaimVector({
        spaceId: "example-private",
        sourceId: "uploads/a&b",
        kind: "video",
        locator: "https://uploads.example.com/a.mp4?sig=1&x=<y>",
        outputKey: "masters/v1/example-private/fingerprint/video.webp",
        processingToken: "processing-token",
        executionCycle: 0,
        attemptNumber: 1,
        allowedSourceOrigins: [
          { origin: "https://uploads.example.com" },
          { origin: "https://media.example.com", pathPrefix: "/allowed" },
        ],
      }),
    ],
  };
}
