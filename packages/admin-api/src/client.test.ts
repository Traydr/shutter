import { describe, expect, it } from "vitest";
import { type AdminApiClient, AdminApiError, createAdminApiClient } from "./client.js";
import type { CreateSpaceRequest, ResolverRequest } from "./wire.js";

const TOKEN = "admin_api_token_0123456789abcdefghijklmnop";

interface SentRequest {
  method: string;
  url: string;
  authorization: string | null;
  accept: string | null;
  contentType: string | null;
  body: string | null;
}

type Answer = () => Response | Promise<Response>;

/** Whatever a client call resolves to. */
type AdminResult = Awaited<ReturnType<AdminApiClient[keyof AdminApiClient]>>;

function json(status: number, document: string, contentType = "application/json"): Answer {
  return () => new Response(document, { status, headers: { "content-type": contentType } });
}

const NOT_FOUND = json(
  404,
  JSON.stringify({
    type: "https://shutter.example/problems/not_found",
    title: "Not found",
    status: 404,
    code: "not_found",
    detail: "the Space does not exist",
    requestId: "request-1",
  }),
  "application/problem+json",
);

/** A client over a fetch that records what it was sent and answers as told. */
function clientAnswering(answer: Answer, baseUrl = "https://control.example.test") {
  const sent: SentRequest[] = [];
  const client = createAdminApiClient({
    baseUrl,
    token: TOKEN,
    fetch: async (input, init) => {
      const headers = new Headers(init?.headers);
      sent.push({
        method: init?.method ?? "GET",
        url: String(input),
        authorization: headers.get("authorization"),
        accept: headers.get("accept"),
        contentType: headers.get("content-type"),
        body: init?.body === undefined || init.body === null ? null : String(init.body),
      });

      return answer();
    },
  });

  return { client, sent };
}

async function failure(call: Promise<AdminResult>): Promise<AdminApiError> {
  try {
    await call;
  } catch (error) {
    if (error instanceof AdminApiError) return error;

    throw error;
  }

  throw new Error("the call succeeded");
}

const POLICY = {
  id: "example-public",
  routeClass: "public",
  qualities: [75],
  defaultQuality: 75,
  allowedSourceOrigins: [{ origin: "https://uploads.example.test" }],
} satisfies CreateSpaceRequest;

const RESOLVER = {
  resolver: {
    id: "media",
    type: "template",
    url: "https://uploads.example.test/f/{file}",
    placeholders: { file: {} },
  },
} satisfies ResolverRequest;

/** Every call the client makes, with the request line the admin API contract gives it. */
const CALLS: readonly (readonly [string, (client: AdminApiClient) => Promise<AdminResult>])[] = [
  ["GET /v1/admin/overview", (client) => client.overview()],
  ["POST /v1/admin/spaces", (client) => client.createSpace(POLICY)],
  ["GET /v1/admin/spaces/example-public", (client) => client.space("example-public")],
  [
    "PUT /v1/admin/spaces/example-public/policy",
    (client) => client.updateSpacePolicy("example-public", POLICY),
  ],
  [
    "POST /v1/admin/spaces/example-public/decommission",
    (client) => client.decommissionSpace("example-public"),
  ],
  [
    "POST /v1/admin/spaces/example-public/resolvers",
    (client) => client.createResolver("example-public", RESOLVER),
  ],
  [
    "PUT /v1/admin/spaces/example-public/resolvers/media",
    (client) => client.replaceResolver("example-public", "media", RESOLVER),
  ],
  [
    "DELETE /v1/admin/spaces/example-public/resolvers/media",
    (client) => client.removeResolver("example-public", "media"),
  ],
  [
    "POST /v1/admin/spaces/example-public/resolvers/media/test",
    (client) => client.testResolver("example-public", "media", { reference: ["a.jpg"] }),
  ],
  [
    "POST /v1/admin/spaces/example-public/api-tokens",
    (client) => client.issueApiToken("example-public", { label: "deploy" }),
  ],
  [
    "POST /v1/admin/spaces/example-public/api-tokens/7/revoke",
    (client) => client.revokeApiToken("example-public", 7),
  ],
  [
    "POST /v1/admin/spaces/example-public/capability-keys",
    (client) => client.addCapabilityKey("example-public", { keyId: "k-2026-12" }),
  ],
  [
    "POST /v1/admin/spaces/example-public/capability-keys/k-2026-12/disable",
    (client) => client.disableCapabilityKey("example-public", "k-2026-12"),
  ],
];

describe("admin API client", () => {
  it.each(CALLS)("sends %s", async (requestLine, call) => {
    const { client, sent } = clientAnswering(NOT_FOUND);

    await failure(call(client));

    expect(sent.map(({ method, url }) => `${method} ${new URL(url).pathname}`)).toEqual([
      requestLine,
    ]);
  });

  it("presents the token and sends a body as JSON", async () => {
    const { client, sent } = clientAnswering(NOT_FOUND, "https://control.example.test//");

    await failure(client.issueApiToken("example-public", { label: "deploy" }));
    await failure(client.decommissionSpace("example-public"));

    expect(sent).toEqual([
      {
        method: "POST",
        url: "https://control.example.test/v1/admin/spaces/example-public/api-tokens",
        authorization: `Bearer ${TOKEN}`,
        accept: "application/json, application/problem+json",
        contentType: "application/json",
        body: '{"label":"deploy"}',
      },
      {
        method: "POST",
        url: "https://control.example.test/v1/admin/spaces/example-public/decommission",
        authorization: `Bearer ${TOKEN}`,
        accept: "application/json, application/problem+json",
        contentType: null,
        body: null,
      },
    ]);
  });

  it("escapes an identifier so it stays one path segment", async () => {
    const { client, sent } = clientAnswering(NOT_FOUND);

    await failure(client.removeResolver("example-public", "a/b c"));

    expect(sent[0]?.url).toBe(
      "https://control.example.test/v1/admin/spaces/example-public/resolvers/a%2Fb%20c",
    );
  });

  it("returns the document Control answered with", async () => {
    const { client } = clientAnswering(
      json(
        200,
        '{"generation":3,"registryUpdatedAt":"2026-12-09T23:22:37.926Z","spaces":[],"coverage":{"derivedValue":"","uncovered":[]}}',
      ),
    );

    expect(await client.overview()).toEqual({
      generation: 3,
      registryUpdatedAt: "2026-12-09T23:22:37.926Z",
      spaces: [],
      coverage: { derivedValue: "", uncovered: [] },
    });
  });

  it("reports a problem document by its code, detail, and request ID", async () => {
    const { client } = clientAnswering(NOT_FOUND);

    const error = await failure(client.space("missing"));

    expect(error.message).toBe("the Space does not exist");
    expect({
      status: error.status,
      code: error.code,
      detail: error.detail,
      requestId: error.requestId,
    }).toEqual({
      status: 404,
      code: "not_found",
      detail: "the Space does not exist",
      requestId: "request-1",
    });
  });

  it("reports a Control it cannot reach as a transport error", async () => {
    const { client } = clientAnswering(() => {
      throw new TypeError("fetch failed");
    });

    const error = await failure(client.overview());

    expect({ status: error.status, code: error.code }).toEqual({
      status: undefined,
      code: "transport",
    });
    expect(error.message).toBe("Control could not be reached");
  });

  it.each([
    ["a body that is not JSON", json(502, "<html>bad gateway</html>", "text/html"), 502],
    ["an error that is not a problem document", json(500, '{"error":"boom"}'), 500],
    ["a success it does not understand", json(200, '{"generation":"three"}'), 200],
  ])("reports %s as a transport error", async (_name, answer, status) => {
    const { client } = clientAnswering(answer);

    const error = await failure(client.overview());

    expect({ status: error.status, code: error.code }).toEqual({ status, code: "transport" });
  });
});
