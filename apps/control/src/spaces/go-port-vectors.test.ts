import { createCipheriv } from "node:crypto";
import { readFile, writeFile } from "node:fs/promises";
import { fileURLToPath } from "node:url";
import type { JsonValue, SpacePolicy } from "@shutter/protocol";
import { afterAll, beforeAll, expect, it, vi } from "vitest";
import { z } from "zod";
import { createPostgresTestLifecycle, type PostgresTestLifecycle } from "../postgres-test.js";
import {
  apiTokenDisplayPrefix,
  apiTokenHash,
  isWellFormedApiToken,
  validateCapabilityKeyId,
} from "./credentials.js";
import { CapabilityKeyEncryption } from "./encryption.js";
import { PostgresSpaceRegistry } from "./postgres-registry.js";
import { planResolverCredentials } from "./registry.js";
import { parseRegistryImport } from "./registry-import.js";

const FIXTURES = fileURLToPath(
  new URL("../../../go/internal/registry/testdata/node-vectors.json", import.meta.url),
);

/*
 * The vectors that pin the Go Space Registry (apps/go/internal/registry) to
 * this one. Both run against the same database, so a secret one seals the
 * other must open, a token one hashes the other must find, and the rows one
 * writes the other must read. Every expected value is computed here by the
 * TypeScript implementation and written to a JSON file the Go tests read.
 */

const MASTER_KEY = Buffer.from(Array.from({ length: 32 }, (_, index) => index));

interface EnvelopeVector {
  name: string;
  spaceId: string;
  scope: string;
  /** Whether the secret is a Capability Key, which `seal` and `open` also accept. */
  capabilityKey: boolean;
  plaintext: string;
  sealed: { nonce: string; ciphertext: string };
}

/**
 * Seals with a chosen nonce, which `CapabilityKeyEncryption` does not allow, so
 * the envelope is the same on every run. The test below opens each one with
 * `CapabilityKeyEncryption`, which proves this is the envelope it writes.
 */
function sealWithNonce(input: {
  spaceId: string;
  scope: string;
  plaintext: Buffer;
  nonce: Buffer;
}) {
  const framed: Buffer[] = [];
  for (const part of ["v1", input.spaceId, input.scope]) {
    const bytes = Buffer.from(part, "utf8");
    const length = Buffer.alloc(4);
    length.writeUInt32BE(bytes.byteLength);
    framed.push(length, bytes);
  }
  const cipher = createCipheriv("aes-256-gcm", MASTER_KEY, input.nonce);
  cipher.setAAD(Buffer.concat(framed));
  const ciphertext = Buffer.concat([
    cipher.update(input.plaintext),
    cipher.final(),
    cipher.getAuthTag(),
  ]);

  return { nonce: input.nonce.toString("base64url"), ciphertext: ciphertext.toString("base64url") };
}

function envelopeVectors(): EnvelopeVector[] {
  const inputs = [
    {
      name: "a Capability Key",
      spaceId: "example-private",
      scope: "key-1",
      capabilityKey: true,
      plaintext: Buffer.from(Array.from({ length: 32 }, (_, index) => 255 - index)),
    },
    {
      name: "a resolver credential",
      spaceId: "example-public",
      scope: "resolver:media:AKIA1",
      capabilityKey: false,
      plaintext: Buffer.from("s3cr3t/+=", "utf8"),
    },
    {
      name: "a secret with characters outside ASCII",
      spaceId: "example-public",
      scope: "resolver:media:AKIA+/=._-",
      capabilityKey: false,
      plaintext: Buffer.from("clé secrète 🔑", "utf8"),
    },
    {
      name: "a one-byte secret",
      spaceId: "s",
      scope: "resolver:r:A",
      capabilityKey: false,
      plaintext: Buffer.from("x", "utf8"),
    },
  ];

  return inputs.map((input, index) => ({
    name: input.name,
    spaceId: input.spaceId,
    scope: input.scope,
    capabilityKey: input.capabilityKey,
    plaintext: input.plaintext.toString("base64url"),
    sealed: sealWithNonce({ ...input, nonce: Buffer.alloc(12, index + 1) }),
  }));
}

/** Whether a spelling of the master key is accepted and opens what the canonical key sealed. */
function masterKeyVector(value: string, envelope: EnvelopeVector) {
  try {
    const encryption = new CapabilityKeyEncryption(value);
    try {
      encryption.openSecret(envelope.spaceId, envelope.scope, envelope.sealed);

      return { value, accepted: true, opens: true };
    } catch {
      return { value, accepted: true, opens: false };
    }
  } catch {
    return { value, accepted: false, opens: false };
  }
}

const TOKENS = [
  "shutter_api_AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8",
  "test_api_token_abcdefghijklmnopqrstuvwxyz0123456789",
  "short",
  "x".repeat(31),
  "x".repeat(32),
  "x".repeat(256),
  "x".repeat(257),
  // A header byte above 0x7f reaches Node as the code point of the same number.
  `latin1-${"é".repeat(30)}`,
  // Sixteen characters outside the BMP are 32 UTF-16 code units.
  "😀".repeat(16),
  "😀".repeat(15),
  // The display prefix cuts through a surrogate pair.
  `shutter_api_abc😀${"y".repeat(30)}`,
  "shutter_api_ab",
  `SHUTTER_API_${"z".repeat(30)}`,
];

const LABELS = [
  "application",
  "  application \t\n",
  "\u00A0\uFEFFcutover\u2003\u3000",
  "\u200Bzero-width-space-stays\u200B",
  "\u0085next-line-stays\u0085",
  "\u180Emongolian-vowel-separator-stays",
  "\u2028\u2029\u202F\u205F\u1680line-and-space-separators\u2000\u200A",
  "",
  " \t\u00A0 ",
  "l".repeat(128),
  "l".repeat(129),
  ` ${"l".repeat(127)}`,
  ` ${"l".repeat(128)}`,
  "😀".repeat(64),
  "😀".repeat(65),
];

const KEY_IDS = ["key-1", "K_2", "a".repeat(64), "a".repeat(65), "", "not valid!", "clé", "a.b"];

const BUCKET_POLICY = {
  id: "example-public",
  routeClass: "public",
  qualities: [75],
  defaultQuality: 75,
  allowedSourceOrigins: [
    { origin: "https://sources.example.com" },
    { origin: "https://objects.example.test", pathPrefix: "/example-bucket" },
  ],
  resolvers: [
    {
      id: "files",
      type: "template",
      url: "https://sources.example.com/{file}",
      placeholders: { file: {} },
    },
    {
      id: "media",
      type: "s3",
      endpoint: "https://objects.example.test",
      region: "auto",
      bucket: "example-bucket",
      pathStyle: true,
      keyTemplate: "originals/{key}",
    },
    {
      id: "archive",
      type: "s3",
      endpoint: "https://objects.example.test",
      region: "auto",
      bucket: "example-bucket",
      pathStyle: true,
      keyTemplate: "archive/{key}",
    },
  ],
} satisfies SpacePolicy;

const CREDENTIAL_INPUTS = [
  [{ resolverId: "media", accessKeyId: "AKIA1", secretAccessKey: "secret" }],
  [
    { resolverId: "media", accessKeyId: "AKIA1", secretAccessKey: "secret" },
    { resolverId: "archive", accessKeyId: "AKIA_-/+=.2", secretAccessKey: "s".repeat(256) },
  ],
  [
    { resolverId: "archive", accessKeyId: "AKIA2", secretAccessKey: "🔑".repeat(128) },
    { resolverId: "media", accessKeyId: "A".repeat(128), secretAccessKey: "x" },
  ],
  [],
  [{ resolverId: "files", accessKeyId: "AKIA1", secretAccessKey: "secret" }],
  [{ resolverId: "unknown", accessKeyId: "AKIA1", secretAccessKey: "secret" }],
  [{ resolverId: "media", accessKeyId: "", secretAccessKey: "secret" }],
  [{ resolverId: "media", accessKeyId: "A".repeat(129), secretAccessKey: "secret" }],
  [{ resolverId: "media", accessKeyId: "AKIA 1", secretAccessKey: "secret" }],
  [{ resolverId: "media", accessKeyId: "AKIA1", secretAccessKey: "" }],
  [{ resolverId: "media", accessKeyId: "AKIA1", secretAccessKey: "s".repeat(257) }],
  [{ resolverId: "media", accessKeyId: "AKIA1", secretAccessKey: "🔑".repeat(129) }],
  [
    { resolverId: "media", accessKeyId: "AKIA1", secretAccessKey: "first" },
    { resolverId: "media", accessKeyId: "AKIA2", secretAccessKey: "second" },
    { resolverId: "archive", accessKeyId: "AKIA3", secretAccessKey: "third" },
  ],
];

function credentialPlanVector(supplied: (typeof CREDENTIAL_INPUTS)[number]) {
  try {
    const plan = planResolverCredentials(BUCKET_POLICY, supplied, new Set(["archive"]));

    return {
      supplied,
      error: null,
      // The order credentials are sealed in, and the access key each resolver ends up with.
      sealed: Array.from(plan.supplied, ([resolverId, input]) => ({
        resolverId,
        accessKeyId: input.accessKeyId,
      })),
      kept: [...plan.kept],
    };
  } catch (error) {
    return {
      supplied,
      error: error instanceof Error ? error.message : String(error),
      sealed: [],
      kept: [],
    };
  }
}

const IMPORT_KEY = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8";

const IMPORT_POLICY = {
  id: "one",
  routeClass: "private",
  qualities: [75],
  defaultQuality: 75,
  allowedSourceOrigins: [{ origin: "https://sources.example.com" }],
  resolvers: [],
};

function importSpace(overrides: { [field: string]: JsonValue } = {}): JsonValue {
  return { policy: IMPORT_POLICY, apiTokens: [], capabilityKeys: [], ...overrides };
}

function importOf(...spaces: JsonValue[]): JsonValue {
  return { schemaVersion: "v1", spaces };
}

/** Import documents and the message `parseRegistryImport` refuses each with; `null` when it parses. */
const IMPORT_DOCUMENTS: { name: string; document: JsonValue }[] = [
  {
    name: "a complete import",
    document: importOf(
      importSpace({
        apiTokens: [
          { label: "cutover", token: "sht_v1_0123456789abcdefghijklmnopqrstuvwxyzABCDE" },
        ],
        capabilityKeys: [{ keyId: "cutover-key", key: IMPORT_KEY }],
      }),
    ),
  },
  {
    name: "a hex Capability Key",
    document: importOf(importSpace({ capabilityKeys: [{ keyId: "k", key: "ab".repeat(32) }] })),
  },
  {
    name: "an unknown top-level field",
    document: { schemaVersion: "v1", spaces: [], secret: "not allowed" },
  },
  { name: "no Spaces", document: importOf() },
  { name: "another version", document: { schemaVersion: "v2", spaces: [importSpace()] } },
  { name: "no version", document: { spaces: [importSpace()] } },
  { name: "an array", document: [] },
  { name: "null", document: null },
  { name: "Spaces that are not a list", document: { schemaVersion: "v1", spaces: {} } },
  { name: "no Spaces field", document: { schemaVersion: "v1" } },
  { name: "a Space that is not an object", document: importOf("one") },
  { name: "an unknown Space field", document: importOf(importSpace({ token: "x" })) },
  {
    name: "a Space without tokens",
    document: importOf({ policy: IMPORT_POLICY, capabilityKeys: [] }),
  },
  {
    name: "an unknown policy field",
    document: importOf(importSpace({ policy: { ...IMPORT_POLICY, secret: "x" } })),
  },
  {
    name: "an unknown origin rule field",
    document: importOf(
      importSpace({
        policy: {
          ...IMPORT_POLICY,
          allowedSourceOrigins: [{ origin: "https://sources.example.com", token: "x" }],
        },
      }),
    ),
  },
  {
    name: "an unknown resolver field",
    document: importOf(
      importSpace({
        policy: {
          ...IMPORT_POLICY,
          resolvers: [
            {
              id: "files",
              type: "template",
              url: "https://sources.example.com/{file}",
              placeholders: { file: {} },
              secretAccessKey: "x",
            },
          ],
        },
      }),
    ),
  },
  {
    name: "an unknown placeholder field ahead of its resolver's",
    document: importOf(
      importSpace({
        policy: {
          ...IMPORT_POLICY,
          resolvers: [
            {
              id: "files",
              type: "template",
              url: "https://sources.example.com/{file}",
              placeholders: { file: { secret: "x" } },
              secretAccessKey: "x",
            },
          ],
        },
      }),
    ),
  },
  {
    name: "an s3 resolver carrying a credential",
    document: importOf(
      importSpace({
        policy: {
          ...IMPORT_POLICY,
          allowedSourceOrigins: [{ origin: "https://objects.example.test" }],
          resolvers: [
            {
              id: "media",
              type: "s3",
              endpoint: "https://objects.example.test",
              region: "auto",
              bucket: "example-bucket",
              pathStyle: true,
              keyTemplate: "{key}",
              accessKeyId: "AKIA",
            },
          ],
        },
      }),
    ),
  },
  {
    name: "an unknown field on a resolver of no known kind",
    document: importOf(
      importSpace({
        policy: { ...IMPORT_POLICY, resolvers: [{ id: "x", type: "ftp", secret: "x" }] },
      }),
    ),
  },
  {
    name: "an unknown token field",
    document: importOf(importSpace({ apiTokens: [{ label: "a", token: "b", hash: "c" }] })),
  },
  {
    name: "two unknown token fields",
    document: importOf(importSpace({ apiTokens: [{ label: "a", token: "b", hash: "c", 1: "d" }] })),
  },
  {
    name: "an unknown key field",
    document: importOf(importSpace({ capabilityKeys: [{ keyId: "k", key: IMPORT_KEY, note: 1 }] })),
  },
  {
    name: "an unknown field after earlier defects",
    document: {
      schemaVersion: "v2",
      spaces: [
        importSpace({
          policy: { ...IMPORT_POLICY, id: "One" },
          apiTokens: [{ label: 1, token: "b" }],
          capabilityKeys: [{ keyId: "k", key: "AAEC", note: 1 }],
        }),
      ],
    },
  },
  {
    name: "unknown fields in two Spaces",
    document: importOf(
      importSpace({ capabilityKeys: [{ keyId: "k", key: IMPORT_KEY, note: 1 }] }),
      importSpace({ token: "x" }),
    ),
  },
  {
    name: "a key that is not 32 bytes",
    document: importOf(importSpace({ capabilityKeys: [{ keyId: "k", key: "AAEC" }] })),
  },
  {
    name: "a key that is not base64url",
    document: importOf(importSpace({ capabilityKeys: [{ keyId: "k", key: "not a key!" }] })),
  },
  {
    name: "a key identifier that is not text",
    document: importOf(importSpace({ capabilityKeys: [{ keyId: 1, key: "AAEC" }] })),
  },
  {
    name: "a token label that is not text",
    document: importOf(importSpace({ apiTokens: [{ label: 1, token: "b" }] })),
  },
  {
    name: "a token without its token",
    document: importOf(importSpace({ apiTokens: [{ label: "a" }] })),
  },
  { name: "tokens that are not a list", document: importOf(importSpace({ apiTokens: "x" })) },
  { name: "an invalid policy", document: importOf(importSpace({ policy: { id: "One" } })) },
  { name: "a policy that is not an object", document: importOf(importSpace({ policy: "one" })) },
  { name: "repeated Space IDs", document: importOf(importSpace(), importSpace()) },
];

function importVector(input: (typeof IMPORT_DOCUMENTS)[number]) {
  try {
    parseRegistryImport(input.document);

    return { ...input, error: null };
  } catch (error) {
    return { ...input, error: error instanceof Error ? error.message : String(error) };
  }
}

/*
 * The ledger: the same registry calls, made by each implementation against an
 * empty database with the same clock, must leave the same rows. The Go test
 * mirrors `writeLedger` call for call and compares what `LEDGER_DUMP` returns.
 * Sealed columns hold a random nonce, so the dump carries their lengths; the
 * envelope vectors above pin their contents.
 */
const LEDGER_TIMES = {
  created: "2026-08-11T12:00:00.000Z",
  edited: "2026-08-11T12:05:00.123Z",
  retired: "2026-08-11T12:10:00.456Z",
};

const LEDGER_TOKEN = "test_api_token_abcdefghijklmnopqrstuvwxyz0123456789";

const LEDGER_POLICY = {
  id: "ledger-public",
  routeClass: "public",
  qualities: [30, 50, 75],
  defaultQuality: 75,
  allowedSourceOrigins: [
    { origin: "https://sources.example.com", pathPrefix: "/media" },
    { origin: "https://eu.cdn.example.com" },
    { origin: "https://us.cdn.example.com" },
    { origin: "https://objects.example.test", pathPrefix: "/example-bucket" },
  ],
  resolvers: [
    {
      id: "cdn",
      type: "template",
      url: "https://{region}.cdn.example.com/files/{file}",
      placeholders: { region: { allowed: ["eu", "us"] }, file: {} },
    },
    {
      id: "media",
      type: "s3",
      endpoint: "https://objects.example.test",
      region: "auto",
      bucket: "example-bucket",
      pathStyle: true,
      keyTemplate: "originals/{key}",
    },
  ],
} satisfies SpacePolicy;

const LEDGER_DUMP = `select json_build_object(
  'metadata', (select json_agg(json_build_object('id', m.id, 'generation', m.generation,
      'updated_at', (extract(epoch from m.updated_at) * 1000)::bigint) order by m.id)
    from space_registry_metadata m),
  'spaces', (select json_agg(json_build_object('id', s.id, 'space_id', s.space_id,
      'route_class', s.route_class, 'status', s.status, 'qualities', s.qualities,
      'default_quality', s.default_quality,
      'created_at', (extract(epoch from s.created_at) * 1000)::bigint,
      'updated_at', (extract(epoch from s.updated_at) * 1000)::bigint,
      'decommissioned_at', (extract(epoch from s.decommissioned_at) * 1000)::bigint) order by s.id)
    from spaces s),
  'origins', (select json_agg(json_build_object('id', o.id, 'space', o.space_id,
      'origin', o.origin, 'path_prefix', o.path_prefix) order by o.id)
    from space_source_origins o),
  'resolvers', (select json_agg(json_build_object('id', r.id, 'space', r.space_id,
      'resolver_id', r.resolver_id, 'resolver_type', r.resolver_type, 'config', r.config,
      'credential_access_key_id', r.credential_access_key_id,
      'nonce_length', length(r.sealed_credential_nonce),
      'credential_length', length(r.sealed_credential),
      'credential_updated_at', (extract(epoch from r.credential_updated_at) * 1000)::bigint)
      order by r.id)
    from space_resolvers r),
  'tokens', (select json_agg(json_build_object('id', t.id, 'space', t.space_id,
      'label', t.label, 'token_hash', t.token_hash, 'display_prefix', t.display_prefix,
      'created_at', (extract(epoch from t.created_at) * 1000)::bigint,
      'last_used_at', (extract(epoch from t.last_used_at) * 1000)::bigint,
      'revoked_at', (extract(epoch from t.revoked_at) * 1000)::bigint) order by t.id)
    from space_api_tokens t),
  'keys', (select json_agg(json_build_object('id', k.id, 'space', k.space_id,
      'key_id', k.key_id, 'nonce_length', length(k.sealed_nonce),
      'key_length', length(k.sealed_key),
      'accepted_at', (extract(epoch from k.accepted_at) * 1000)::bigint,
      'disabled_at', (extract(epoch from k.disabled_at) * 1000)::bigint) order by k.id)
    from space_capability_keys k)
)::text as dump`;

const dumpRowSchema = z.object({ dump: z.string() });

async function writeLedger(test: PostgresTestLifecycle): Promise<JsonValue> {
  let clock = new Date(LEDGER_TIMES.created);
  const registry = new PostgresSpaceRegistry(test.pool, {
    encryption: new CapabilityKeyEncryption(MASTER_KEY.toString("hex")),
    now: () => clock,
  });

  await registry.createSpace(LEDGER_POLICY, [
    { resolverId: "media", accessKeyId: "AKIA1", secretAccessKey: "s3cr3t" },
  ]);
  const token = await registry.issueApiToken(
    LEDGER_POLICY.id,
    "  application \u00A0",
    LEDGER_TOKEN,
  );
  await registry.issueApiToken(LEDGER_POLICY.id, "generated");
  await registry.addCapabilityKey(
    LEDGER_POLICY.id,
    "key-1",
    Uint8Array.from({ length: 32 }, (_, index) => index),
  );
  await registry.addCapabilityKey(LEDGER_POLICY.id, "key-2");

  clock = new Date(LEDGER_TIMES.edited);
  // The spellings are canonicalized, the resolvers and their credential are kept.
  await registry.editSpace(LEDGER_POLICY.id, {
    qualities: [50, 75],
    defaultQuality: 50,
    allowedSourceOrigins: [
      { origin: "https://sources.example.com", pathPrefix: "/media/" },
      { origin: "https://EU.cdn.example.com:443", pathPrefix: "/" },
      { origin: "https://us.cdn.example.com" },
      { origin: "https://objects.example.test", pathPrefix: "/example-bucket///" },
    ],
  });
  await registry.editResolver(LEDGER_POLICY.id, {
    resolverId: "cdn",
    resolver: {
      id: "cdn",
      type: "template",
      url: "https://{region}.cdn.example.com/{file}",
      placeholders: { file: {}, region: { allowed: ["us", "eu"] } },
    },
  });
  await registry.editResolver(LEDGER_POLICY.id, {
    resolverId: "archive",
    resolver: {
      id: "archive",
      type: "s3",
      endpoint: "https://objects.example.test",
      region: "eu-central-1",
      bucket: "example-bucket",
      pathStyle: true,
      keyTemplate: "archive/{year}/{key}",
    },
    credential: { resolverId: "archive", accessKeyId: "AKIA2", secretAccessKey: "clé 🔑" },
    create: true,
  });
  await registry.authorizeSpaceRequest({ spaceId: LEDGER_POLICY.id, token: LEDGER_TOKEN });
  await vi.waitFor(async () =>
    expect((await registry.listApiTokens(LEDGER_POLICY.id))[0]?.lastUsedAt).toEqual(clock),
  );

  clock = new Date(LEDGER_TIMES.retired);
  await registry.revokeApiToken(LEDGER_POLICY.id, token.value.id);
  await registry.disableCapabilityKey(LEDGER_POLICY.id, "key-1");
  await registry.createSpace({
    id: "ledger-private",
    routeClass: "private",
    qualities: [80],
    defaultQuality: 80,
    allowedSourceOrigins: [{ origin: "https://private.example.com" }],
    resolvers: [],
  });
  await registry.decommissionSpace("ledger-private");

  const result = await test.pool.query(LEDGER_DUMP);
  const dump = z.json().parse(JSON.parse(dumpRowSchema.parse(result.rows[0]).dump));
  // The generated token is random; the Go test checks its shape instead.
  const tokens = z
    .object({ tokens: z.array(z.record(z.string(), z.json())) })
    .loose()
    .parse(dump);
  const generated = tokens.tokens[1];
  if (generated !== undefined) {
    generated.token_hash = "<random>";
    generated.display_prefix = "<random>";
  }

  return z.json().parse(tokens);
}

let test: PostgresTestLifecycle;

beforeAll(async () => {
  test = await createPostgresTestLifecycle();
});

afterAll(async () => test.close());

/**
 * Regenerate the file with:
 *
 *   UPDATE_EXECUTOR_PORT_FIXTURES=1 pnpm test:node
 */
it("keeps the Go Space Registry's vectors current", async () => {
  const envelopes = envelopeVectors();
  const encryption = new CapabilityKeyEncryption(MASTER_KEY.toString("hex"));
  for (const envelope of envelopes) {
    const opened = envelope.capabilityKey
      ? encryption.open(envelope.spaceId, envelope.scope, envelope.sealed)
      : encryption.openSecret(envelope.spaceId, envelope.scope, envelope.sealed);
    expect(Buffer.from(opened).toString("base64url"), envelope.name).toBe(envelope.plaintext);
  }
  const [firstEnvelope] = envelopes;
  if (firstEnvelope === undefined) throw new Error("there is no envelope vector");

  const vectors = {
    encryption: {
      masterKey: MASTER_KEY.toString("hex"),
      masterKeySpellings: [
        MASTER_KEY.toString("hex"),
        MASTER_KEY.toString("hex").toUpperCase(),
        MASTER_KEY.toString("base64url"),
        // The same 43 characters with stray bits in the last one.
        `${MASTER_KEY.toString("base64url").slice(0, 42)}9`,
        MASTER_KEY.toString("base64"),
        `${MASTER_KEY.toString("base64url")}=`,
        MASTER_KEY.toString("hex").slice(2),
        `${MASTER_KEY.toString("hex")}00`,
        "too-short",
        "",
      ].map((value) => masterKeyVector(value, firstEnvelope)),
      envelopes,
    },
    apiTokens: TOKENS.map((token) => ({
      token,
      wellFormed: isWellFormedApiToken(token),
      hash: apiTokenHash(token),
      displayPrefix: apiTokenDisplayPrefix(token),
    })),
    labels: LABELS.map((label) => ({
      label,
      trimmed: label.trim(),
      // The rule `issueApiToken` applies before it stores `trimmed`.
      accepted: label.trim().length > 0 && label.length <= 128,
    })),
    keyIds: KEY_IDS.map((keyId) => {
      try {
        validateCapabilityKeyId(keyId);

        return { keyId, valid: true };
      } catch {
        return { keyId, valid: false };
      }
    }),
    credentialPlans: CREDENTIAL_INPUTS.map(credentialPlanVector),
    importDocuments: IMPORT_DOCUMENTS.map(importVector),
    ledger: {
      times: LEDGER_TIMES,
      token: LEDGER_TOKEN,
      dumpSql: LEDGER_DUMP,
      dump: await writeLedger(test),
    },
  };

  const expected = `${JSON.stringify(vectors, null, 2)}\n`;
  if (process.env.UPDATE_EXECUTOR_PORT_FIXTURES === "1") await writeFile(FIXTURES, expected);

  expect(await readFile(FIXTURES, "utf8")).toBe(expected);
});
