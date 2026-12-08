import { connect } from "node:net";
import {
  decodeCapabilityKey,
  issueSourceCapability,
  type SourceCapabilityClaims,
} from "@shutter/protocol";
import { z } from "zod";

/*
 * The recorder behind the Go parity scenario (apps/go/internal/parity). It
 * sends each step to a running Control over a raw TCP connection, so the bytes
 * on the wire are the bytes the Go replay sends, and writes down what came
 * back with every volatile value replaced by a named placeholder.
 *
 * The fixture format is documented once, in the Go package's doc comment.
 */

/** A header a response carries that no step compares: transport framing and the wall clock. */
export const IGNORED_RESPONSE_HEADERS = [
  "connection",
  "content-length",
  "date",
  "keep-alive",
  "transfer-encoding",
] as const;

/** The `Host` every step sends. Nothing Control answers depends on it. */
export const SCENARIO_HOST = "control.parity.test";

const REQUEST_ID_VARIABLE = "requestId";

/** A bound string shorter than this is never matched by value; it has to be captured by pointer. */
const SHORTEST_VALUE_MATCH = 12;

export type CaptureSpec =
  | { from: "header"; name: string; variable: string; pattern?: string; local?: true }
  | { from: "body"; pointer: string; variable: string; pattern?: string; local?: true };

/**
 * The captures every step applies before its own. Control stamps each response
 * with a fresh request ID, so the header is checked for presence and shape on
 * every step, and a body that repeats it must repeat the same one.
 */
export const EVERY_STEP_CAPTURES: readonly CaptureSpec[] = [
  {
    from: "header",
    name: "x-request-id",
    variable: REQUEST_ID_VARIABLE,
    pattern: "^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$",
    local: true,
  },
];

/** A capture a step declares: where a new volatile value first appears in the body. */
export interface BodyCapture {
  pointer: string;
  variable: string;
  pattern: string;
}

const mintClaimsSchema = z.discriminatedUnion("purpose", [
  z.strictObject({
    space_id: z.string(),
    source_id: z.string(),
    purpose: z.literal("preview_job"),
    iat: z.int(),
    exp: z.int(),
    kind: z.enum(["video", "pdf"]),
    locator: z.string(),
  }),
  z.strictObject({
    space_id: z.string(),
    source_id: z.string(),
    purpose: z.literal("image_source"),
    iat: z.int(),
    exp: z.int(),
    locator: z.string(),
  }),
  z.strictObject({
    space_id: z.string(),
    source_id: z.string(),
    purpose: z.literal("master_preview"),
    iat: z.int(),
    exp: z.int(),
    kind: z.enum(["video", "pdf"]),
  }),
]);

/** The claims of a capability a step issues, in the capability's own field names. */
export type MintClaims = z.input<typeof mintClaimsSchema>;

/**
 * A Source Capability issued before the step is sent and bound to `variable`.
 * `key` is a template for the base64url key material, usually `{{name}}` of a
 * key an earlier step captured. `tamper` replaces the first character of the
 * ciphertext segment after issuing, so the envelope stays well-formed and
 * fails authentication.
 */
export interface MintSpec {
  variable: string;
  keyId: string;
  key: string;
  claims: MintClaims;
  tamper?: true;
}

export interface StepRequest {
  method: string;
  /** The request-target, exactly as written on the request line. */
  target: string;
  headers: readonly (readonly [string, string])[];
  body: string | null;
  /** That many spaces are sent after the body: a large request without a large fixture. */
  bodyPadding?: number;
}

export type RecordedBody =
  | { encoding: "json"; text: string }
  | { encoding: "text"; text: string }
  | { encoding: "base64"; text: string };

export interface RecordedStep {
  name: string;
  app: string;
  at: string;
  /** Left out of the file when the step issues nothing. */
  mint: readonly MintSpec[] | undefined;
  request: StepRequest;
  response: {
    status: number;
    headers: Readonly<Record<string, string>>;
    body: RecordedBody | null;
  };
  captures: readonly CaptureSpec[];
}

export interface StepInput {
  name: string;
  app: string;
  request: StepRequest;
  mint?: readonly MintSpec[];
  captures?: readonly BodyCapture[];
}

/** What came back for a step, for the scenario script's own sanity checks. */
export interface StepOutcome {
  status: number;
}

// The raw exchange

interface RawResponse {
  status: number;
  headers: Map<string, string>;
  body: Buffer;
}

function dechunk(encoded: Buffer): Buffer {
  const chunks: Buffer[] = [];
  let offset = 0;
  for (;;) {
    const lineEnd = encoded.indexOf("\r\n", offset);
    if (lineEnd < 0) throw new Error("a chunked body ended inside a chunk size");

    const size = Number.parseInt(encoded.subarray(offset, lineEnd).toString("latin1"), 16);
    if (!Number.isInteger(size)) throw new Error("a chunk size is not hexadecimal");
    if (size === 0) return Buffer.concat(chunks);

    const start = lineEnd + 2;
    chunks.push(encoded.subarray(start, start + size));
    offset = start + size + 2;
  }
}

function parseResponse(wire: Buffer): RawResponse {
  const headEnd = wire.indexOf("\r\n\r\n");
  if (headEnd < 0) throw new Error("the response has no header block");

  const [statusLine = "", ...headerLines] = wire
    .subarray(0, headEnd)
    .toString("latin1")
    .split("\r\n");
  const status = /^HTTP\/1\.[01] (\d{3})(?: |$)/u.exec(statusLine)?.[1];
  if (status === undefined) throw new Error("the response has no status line");

  const headers = new Map<string, string>();
  for (const line of headerLines) {
    const colon = line.indexOf(":");
    if (colon < 0) throw new Error("a response header has no colon");

    const name = line.slice(0, colon).toLowerCase();
    const value = line.slice(colon + 1).trim();
    const earlier = headers.get(name);
    headers.set(name, earlier === undefined ? value : `${earlier}, ${value}`);
  }

  const rest = wire.subarray(headEnd + 4);
  const length = headers.get("content-length");
  let body = rest;
  if (headers.get("transfer-encoding")?.toLowerCase() === "chunked") {
    body = dechunk(rest);
  } else if (length !== undefined) {
    if (rest.byteLength < Number(length)) throw new Error("the response body was cut short");

    body = rest.subarray(0, Number(length));
  }

  return { status: Number(status), headers, body };
}

/**
 * One request on its own connection; the server closes it after the response.
 *
 * A server that answers without reading the request body (a refused credential,
 * a body over the limit) closes a socket that still holds unread bytes, and the
 * client sees a reset instead of a clean end. The response was written first,
 * so whatever arrived is parsed either way and only an incomplete response fails.
 */
function exchange(port: number, wire: Buffer): Promise<RawResponse> {
  return new Promise((resolve, reject) => {
    const received: Buffer[] = [];
    const socket = connect({ host: "127.0.0.1", port }, () => {
      socket.write(wire);
    });
    socket.on("data", (chunk: Buffer) => {
      received.push(chunk);
    });
    socket.on("error", () => {
      // "close" follows and settles the exchange from what was received.
    });
    socket.on("close", () => {
      try {
        resolve(parseResponse(Buffer.concat(received)));
      } catch (error) {
        reject(error);
      }
    });
  });
}

function requestBytes(request: StepRequest): Buffer {
  const body =
    request.body === null
      ? null
      : Buffer.concat([
          Buffer.from(request.body, "utf8"),
          Buffer.alloc(request.bodyPadding ?? 0, " "),
        ]);
  const lines = [
    `${request.method} ${request.target} HTTP/1.1`,
    `host: ${SCENARIO_HOST}`,
    "connection: close",
    ...request.headers.map(([name, value]) => `${name}: ${value}`),
  ];
  if (body !== null) lines.push(`content-length: ${body.byteLength}`);

  // Header values are sent as the bytes of their UTF-8 text, which is what a
  // client that was handed a non-ASCII token would put on the wire.
  const head = Buffer.from(`${lines.join("\r\n")}\r\n\r\n`, "utf8");

  return body === null ? head : Buffer.concat([head, body]);
}

// JSON scalars by pointer

interface Scalar {
  pointer: string;
  start: number;
  end: number;
  quoted: boolean;
}

function pointerSegment(key: string): string {
  return key.replaceAll("~", "~0").replaceAll("/", "~1");
}

/**
 * Lists every string and number of a JSON text with its JSON pointer and its
 * span in the text. The text has already been through `JSON.parse`, so the
 * walk assumes it is well formed.
 */
function scalarsOf(text: string): Scalar[] {
  const scalars: Scalar[] = [];
  let index = 0;

  const skipSpace = () => {
    while (/\s/u.test(text.charAt(index))) index += 1;
  };

  const stringEnd = (): number => {
    index += 1;
    while (text.charAt(index) !== '"') index += text.charAt(index) === "\\" ? 2 : 1;
    index += 1;

    return index;
  };

  const walk = (pointer: string): void => {
    skipSpace();
    const first = text.charAt(index);
    if (first === "{") {
      index += 1;
      skipSpace();
      while (text.charAt(index) !== "}") {
        const keyStart = index;
        const key = z.string().parse(JSON.parse(text.slice(keyStart, stringEnd())));
        skipSpace();
        index += 1;
        walk(`${pointer}/${pointerSegment(key)}`);
        skipSpace();
        if (text.charAt(index) === ",") index += 1;
        skipSpace();
      }
      index += 1;

      return;
    }
    if (first === "[") {
      index += 1;
      skipSpace();
      for (let item = 0; text.charAt(index) !== "]"; item += 1) {
        walk(`${pointer}/${item}`);
        skipSpace();
        if (text.charAt(index) === ",") index += 1;
        skipSpace();
      }
      index += 1;

      return;
    }
    if (first === '"') {
      const start = index;
      scalars.push({ pointer, start, end: stringEnd(), quoted: true });

      return;
    }

    const start = index;
    while (index < text.length && !/[\s,\]}]/u.test(text.charAt(index))) index += 1;
    if (/^-?\d/u.test(text.slice(start, index))) {
      scalars.push({ pointer, start, end: index, quoted: false });
    }
  };

  walk("");

  return scalars;
}

function isJson(text: string): boolean {
  try {
    JSON.parse(text);

    return true;
  } catch {
    return false;
  }
}

function decodeUtf8(bytes: Buffer): string | undefined {
  try {
    return new TextDecoder("utf-8", { fatal: true, ignoreBOM: true }).decode(bytes);
  } catch {
    return undefined;
  }
}

// Capabilities

function tampered(capability: string): string {
  const segments = capability.split(".");
  const ciphertext = segments[3];
  if (segments.length !== 4 || ciphertext === undefined) {
    throw new Error("an issued capability does not have four segments");
  }

  const replacement = ciphertext.startsWith("A") ? "B" : "A";

  return [...segments.slice(0, 3), `${replacement}${ciphertext.slice(1)}`].join(".");
}

export interface RecorderOptions {
  /** The port each named app listens on, on 127.0.0.1. */
  ports: ReadonlyMap<string, number>;
  startsAt: Date;
  /** Moves the clock every app reads. */
  setTime(at: Date): void;
  /** Resolves once the writes a request left running in the background have landed. */
  settle(): Promise<void>;
}

/**
 * Records steps in order. Time moves forward one second before every step, so
 * no two writes share an instant and "oldest first" is never a tie; a script
 * that needs a retry delay or an expiry to pass calls `advance` on top.
 */
export class ScenarioRecorder {
  readonly #options: RecorderOptions;
  readonly #variables = new Map<string, string>();
  readonly #steps: RecordedStep[] = [];
  readonly #names = new Set<string>();
  #now: number;

  constructor(options: RecorderOptions) {
    this.#options = options;
    this.#now = options.startsAt.getTime();
  }

  get steps(): readonly RecordedStep[] {
    return this.#steps;
  }

  /** The scenario clock, in Unix seconds, as the next step will see it. */
  get nextSeconds(): number {
    return Math.floor((this.#now + 1_000) / 1_000);
  }

  advance(seconds: number): void {
    this.#now += seconds * 1_000;
  }

  /**
   * The variables whose value appears in `text`. A recorded scenario must
   * carry none: a volatile value written out literally would hold the replay
   * to one run's secrets. A value too short to be matched by value (a small
   * number, say) is too short to be told apart from ordinary text here too.
   */
  leakedInto(text: string): readonly string[] {
    return [...this.#variables]
      .filter(([, value]) => value.length >= SHORTEST_VALUE_MATCH && text.includes(value))
      .map(([name]) => name);
  }

  #substitute(template: string): string {
    return template.replaceAll(/\{\{([A-Za-z][A-Za-z0-9]*)\}\}/gu, (_match, name: string) => {
      const value = this.#variables.get(name);
      if (value === undefined) throw new Error(`step uses {{${name}}} before it is bound`);

      return value;
    });
  }

  async #mint(spec: MintSpec): Promise<void> {
    const claims: SourceCapabilityClaims = mintClaimsSchema.parse(spec.claims);
    const issued = await issueSourceCapability(claims, {
      kid: spec.keyId,
      key: decodeCapabilityKey(this.#substitute(spec.key)),
    });
    this.#variables.set(spec.variable, spec.tamper === true ? tampered(issued) : issued);
  }

  #bind(capture: CaptureSpec, value: string, step: string): void {
    const bound = this.#variables.get(capture.variable);
    if (bound !== undefined && capture.local !== true) {
      if (bound !== value) {
        throw new Error(`${step}: ${capture.variable} is bound to another value`);
      }

      return;
    }
    if (capture.pattern !== undefined && !new RegExp(capture.pattern, "u").test(value)) {
      throw new Error(`${step}: ${capture.variable} does not match ${capture.pattern}`);
    }
    this.#variables.set(capture.variable, value);
  }

  /** The body with every captured span replaced, and the captures that did it. */
  #recordJson(text: string, input: StepInput, requestId: string | undefined) {
    const scalars = scalarsOf(text);
    const declared = new Map((input.captures ?? []).map((capture) => [capture.pointer, capture]));
    const captures: CaptureSpec[] = [];
    const replaced: { scalar: Scalar; variable: string }[] = [];

    for (const scalar of scalars) {
      const raw = text.slice(scalar.start, scalar.end);
      const value = scalar.quoted ? z.string().parse(JSON.parse(raw)) : raw;
      const explicit = declared.get(scalar.pointer);
      let capture: CaptureSpec | undefined;
      if (explicit !== undefined) {
        declared.delete(scalar.pointer);
        capture = { from: "body", ...explicit };
      } else if (scalar.quoted && value === requestId) {
        capture = {
          from: "body",
          pointer: scalar.pointer,
          variable: REQUEST_ID_VARIABLE,
          local: true,
        };
      } else if (scalar.quoted && value.length >= SHORTEST_VALUE_MATCH) {
        for (const [variable, bound] of this.#variables) {
          if (bound === value && variable !== REQUEST_ID_VARIABLE) {
            capture = { from: "body", pointer: scalar.pointer, variable };
          }
        }
      }
      if (capture === undefined) continue;

      if (capture.local !== true) this.#bind(capture, value, input.name);
      captures.push(capture);
      replaced.push({ scalar, variable: capture.variable });
    }
    if (declared.size > 0) {
      throw new Error(`${input.name}: no scalar at ${[...declared.keys()].join(", ")}`);
    }

    let recorded = text;
    for (const { scalar, variable } of [...replaced].reverse()) {
      const placeholder = scalar.quoted ? `"{{${variable}}}"` : `{{${variable}}}`;
      recorded = `${recorded.slice(0, scalar.start)}${placeholder}${recorded.slice(scalar.end)}`;
    }

    return { text: recorded, captures };
  }

  async step(input: StepInput): Promise<StepOutcome> {
    if (this.#names.has(input.name)) throw new Error(`two steps are named ${input.name}`);
    this.#names.add(input.name);

    const port = this.#options.ports.get(input.app);
    if (port === undefined) throw new Error(`${input.name}: no app named ${input.app}`);

    this.#now += 1_000;
    const at = new Date(this.#now);
    this.#options.setTime(at);

    for (const spec of input.mint ?? []) await this.#mint(spec);

    const sent: StepRequest = {
      ...input.request,
      target: this.#substitute(input.request.target),
      headers: input.request.headers.map(([name, value]) => [name, this.#substitute(value)]),
      body: input.request.body === null ? null : this.#substitute(input.request.body),
    };
    const response = await exchange(port, requestBytes(sent)).catch((error: Error) => {
      throw new Error(`${input.name}: ${error.message}`, { cause: error });
    });
    await this.#options.settle();

    const captures: CaptureSpec[] = [];
    const headers: Record<string, string> = {};
    const ignored: readonly string[] = IGNORED_RESPONSE_HEADERS;
    const requestId = response.headers.get("x-request-id");
    for (const name of [...response.headers.keys()].sort()) {
      if (ignored.includes(name)) continue;

      headers[name] = response.headers.get(name) ?? "";
    }
    for (const capture of EVERY_STEP_CAPTURES) {
      if (capture.from !== "header") continue;

      const value = response.headers.get(capture.name);
      if (value === undefined) continue;

      this.#bind(capture, value, input.name);
      headers[capture.name] = `{{${capture.variable}}}`;
    }

    let body: RecordedBody | null = null;
    if (response.body.byteLength > 0) {
      const text = decodeUtf8(response.body);
      if (text === undefined) {
        body = { encoding: "base64", text: response.body.toString("base64") };
      } else if (isJson(text)) {
        const recorded = this.#recordJson(text, input, requestId);
        captures.push(...recorded.captures);
        body = { encoding: "json", text: recorded.text };
      } else {
        body = { encoding: "text", text };
      }
    }
    if (body?.encoding !== "json" && (input.captures ?? []).length > 0) {
      throw new Error(
        `${input.name}: captures were declared but the ${response.status} body is not JSON`,
      );
    }

    const step: RecordedStep = {
      name: input.name,
      app: input.app,
      at: at.toISOString(),
      mint: input.mint === undefined || input.mint.length === 0 ? undefined : input.mint,
      request: input.request,
      response: { status: response.status, headers, body },
      captures,
    };
    this.#steps.push(step);
    this.#variables.delete(REQUEST_ID_VARIABLE);

    return { status: response.status };
  }
}
