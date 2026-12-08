/** biome-ignore-all lint/suspicious/noTemplateCurlyInString: Railway resolves service references at deploy time. */
import { readFile } from "node:fs/promises";
import { describe, expect, it } from "vitest";
import { parseDeploymentInput } from "../.railway/deployment-input.ts";
import { buildRailwayProject } from "../.railway/railway.ts";
import {
  IMGPROXY_IDLE_SOCKET_TIMEOUT_MS,
  IMGPROXY_REQUEST_TIMEOUT_MS,
} from "../apps/control/src/imgproxy.ts";

const commonEnvironment = {
  SHUTTER_PROJECT_NAME: "example-shutter",
  SHUTTER_GITHUB_REPOSITORY: "example/shutter",
  SHUTTER_RAILWAY_REGION: "us-west2",
  SHUTTER_CONTROL_DOMAIN: "control.example.com",
  SHUTTER_ADMIN_DOMAIN: "admin.example.com",
  SHUTTER_EDGE_DOMAIN: "media.example.com",
  SHUTTER_R2_BUCKET: "example-media",
  SHUTTER_R2_ENDPOINT: "https://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.r2.cloudflarestorage.com",
  SHUTTER_R2_REGION: "auto",
  SHUTTER_CLOUDFLARE_ZONE_ID: "example-zone-id",
  SHUTTER_IMGPROXY_ALLOWED_SOURCES:
    "https://uploads.example.com/,https://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.r2.cloudflarestorage.com/",
};

function projectFor(environment: Record<string, string>) {
  const definition = buildRailwayProject(environment);
  const resources = (definition.resources ?? []).flat();
  // A mounted volume appears only in its owner's volumeAttachments, so count
  // those alongside the volumes declared as resources.
  const volumes = new Set<string>();
  for (const entry of resources) {
    if (entry.type === "volume") volumes.add(entry.name);
    if (entry.type === "service" || entry.type === "database") {
      for (const attachment of Object.values(entry.volumeAttachments ?? {})) {
        volumes.add(attachment.volume.slice("volume.".length));
      }
    }
  }
  return { name: definition.name, resources, volumes: [...volumes] };
}

function service(project: ReturnType<typeof projectFor>, name: string) {
  const resource = project.resources.find(
    (entry) => entry.type === "service" && entry.name === name,
  );
  if (
    resource?.type !== "service" ||
    !resource.variables ||
    !resource.source ||
    !resource.networking
  ) {
    throw new Error(`Missing service ${name}`);
  }
  return {
    ...resource,
    variables: resource.variables,
    source: resource.source,
    networking: resource.networking,
  };
}

describe("deployment configuration", () => {
  it("builds an unseeded topology without preserved values", () => {
    const project = projectFor({ ...commonEnvironment });
    const control = service(project, "Shutter-Control");
    const imgproxy = service(project, "Shutter-Imgproxy");

    expect(project.name).toBe("example-shutter");
    expect(project.volumes).toEqual([]);
    expect(control.source.repo).toBe("example/shutter");
    expect(control.networking.customDomains).toEqual({
      "control.example.com": { port: 8080 },
    });
    expect(control.variables.ADMIN_BOOTSTRAP_TOKEN).toBeUndefined();
    expect(control.variables.ADMIN_API_TOKEN).toBeUndefined();
    expect(control.variables.S3_ACCESS_KEY_ID).toBeUndefined();

    const admin = service(project, "Shutter-Admin");
    expect(admin.networking.customDomains).toEqual({ "admin.example.com": { port: 8080 } });
    expect(admin.variables.ADMIN_BOOTSTRAP_TOKEN).toBeUndefined();
    expect(admin.variables.CONTROL_ADMIN_TOKEN).toBeUndefined();
    expect(admin.variables.CONTROL_BASE_URL).toMatchObject({ type: "literal" });
    expect(admin.variables.ADMIN_TRUST_PROXY_HEADERS).toMatchObject({
      type: "literal",
      value: "true",
    });
    expect(control.variables.S3_BUCKET).toMatchObject({
      type: "literal",
      value: "example-media",
    });
    expect(imgproxy.variables.IMGPROXY_ALLOWED_SOURCES).toMatchObject({
      type: "literal",
      value: commonEnvironment.SHUTTER_IMGPROXY_ALLOWED_SOURCES,
    });
    expect(control.variables.CLOUDFLARE_ZONE_ID).toMatchObject({
      type: "literal",
      value: "example-zone-id",
    });
    expect(control.variables.EDGE_BASE_URL).toMatchObject({
      type: "literal",
      value: "https://media.example.com",
    });
  });

  it("preserves only credentials once seeded, and declares the known volume", () => {
    const project = projectFor({
      ...commonEnvironment,
      SHUTTER_SECRETS_SEEDED: "true",
      SHUTTER_JOBS_VOLUME_NAME: "existing-jobs-volume",
    });
    const control = service(project, "Shutter-Control");
    const imgproxy = service(project, "Shutter-Imgproxy");

    expect(project.volumes).toEqual(["existing-jobs-volume"]);
    // The operator login lives on the admin service; Control keeps only the machine credential.
    expect(control.variables.ADMIN_BOOTSTRAP_TOKEN).toBeUndefined();
    expect(control.variables.ADMIN_API_TOKEN).toEqual({ type: "preserve" });
    expect(control.variables.SHUTTER_ENCRYPTION_KEY).toEqual({ type: "preserve" });
    // The admin application reads Control's admin credential by reference, never a copy.
    const admin = service(project, "Shutter-Admin");
    expect(admin.variables.ADMIN_BOOTSTRAP_TOKEN).toEqual({ type: "preserve" });
    expect(admin.variables.CONTROL_ADMIN_TOKEN).toMatchObject({ type: "reference" });
    expect(control.variables.S3_ACCESS_KEY_ID).toEqual({ type: "preserve" });
    // Non-secret values stay literals: changing the input must change the plan
    // even after bootstrap, or Source purge targets a dead host.
    expect(control.variables.S3_BUCKET).toMatchObject({
      type: "literal",
      value: "example-media",
    });
    expect(control.variables.EDGE_BASE_URL).toMatchObject({
      type: "literal",
      value: "https://media.example.com",
    });
    expect(control.variables.CLOUDFLARE_ZONE_ID).toMatchObject({
      type: "literal",
      value: "example-zone-id",
    });
    expect(imgproxy.variables.IMGPROXY_ALLOWED_SOURCES).toMatchObject({
      type: "literal",
      value: commonEnvironment.SHUTTER_IMGPROXY_ALLOWED_SOURCES,
    });
  });

  it("declares the volume for an unseeded project as soon as the name is known", () => {
    const project = projectFor({
      ...commonEnvironment,
      SHUTTER_JOBS_VOLUME_NAME: "discovered-jobs-volume",
    });
    const control = service(project, "Shutter-Control");
    expect(project.volumes).toEqual(["discovered-jobs-volume"]);
    expect(control.variables.ADMIN_BOOTSTRAP_TOKEN).toBeUndefined();
  });

  it("caps every service at 2 vCPU and 2 GB", () => {
    const project = projectFor({ ...commonEnvironment, SHUTTER_SECRETS_SEEDED: "true" });

    // Without a cap a container may use the plan's maximum. Postgres takes the
    // same cap on the service in Railway, because postgres() has no option for it.
    for (const name of [
      "Shutter-Control",
      "Shutter-Admin",
      "Shutter-Imgproxy",
      "Shutter-Executor-Video",
      "Shutter-Executor-PDF",
    ]) {
      expect(service(project, name).deploy?.limitOverride, name).toEqual({
        containers: { cpu: 2, memoryBytes: 2_147_483_648 },
      });
    }
  });

  it("starts the admin application's built entrypoint with node, from a pruned image", () => {
    const admin = service(projectFor({ ...commonEnvironment }), "Shutter-Admin");

    expect(admin.deploy?.startCommand).toBe("env -u CI node apps/admin/.output/server/index.mjs");
    expect(admin.variables.RAILPACK_PRUNE_DEPS).toMatchObject({ type: "literal", value: "true" });
  });

  it("runs the Go Control from its Dockerfile and migrates and checks before each deploy", () => {
    const project = projectFor({ ...commonEnvironment, SHUTTER_SECRETS_SEEDED: "true" });
    const control = service(project, "Shutter-Control");

    // This service ran the Node Control: the null clears its Railpack build
    // command, and both commands replace their `node` ones with the binary
    // the Dockerfile installs.
    expect(control.build).toEqual({
      builder: "DOCKERFILE",
      dockerfilePath: "apps/go/control.Dockerfile",
      watchPatterns: ["/apps/go/**"],
      buildCommand: null,
    });
    expect(control.deploy).toEqual({
      drainingSeconds: 15,
      startCommand: "/usr/local/bin/control serve",
      preDeployCommand: ["/usr/local/bin/control predeploy"],
      healthcheckPath: "/healthz",
      healthcheckTimeout: 30,
      limitOverride: { containers: { cpu: 2, memoryBytes: 2_147_483_648 } },
      multiRegionConfig: { "us-west2": { numReplicas: 1 } },
    });
    expect(control.networking).toEqual({
      privateNetworkEndpoint: "shutter-control",
      customDomains: { "control.example.com": { port: 8080 } },
    });
    // No Railpack or Node variable is left for a Dockerfile build to ignore.
    expect(Object.keys(control.variables).sort()).toEqual([
      "ADMIN_API_TOKEN",
      "CLOUDFLARE_CACHE_PURGE_TOKEN",
      "CLOUDFLARE_ZONE_ID",
      "DATABASE_URL",
      "EDGE_BASE_URL",
      "EDGE_CONFIG_TOKEN",
      "IMGPROXY_ALLOWED_SOURCES",
      "IMGPROXY_BASE_URL",
      "IMGPROXY_KEY",
      "IMGPROXY_SALT",
      "IMGPROXY_SECRET",
      "ORIGIN_AUTH_TOKEN",
      "OTEL_EXPORTER_OTLP_LOGS_ALLOWED_ENDPOINTS",
      "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT",
      "OTEL_EXPORTER_OTLP_LOGS_HEADERS",
      "OTEL_EXPORTER_OTLP_LOGS_PROTOCOL",
      "OTEL_EXPORTER_OTLP_LOGS_TIMEOUT",
      "PDF_EXECUTOR_BASE_URL",
      "PDF_EXECUTOR_TOKEN",
      "PORT",
      "S3_ACCESS_KEY_ID",
      "S3_BUCKET",
      "S3_ENDPOINT",
      "S3_REGION",
      "S3_SECRET_ACCESS_KEY",
      "SHUTTER_ENCRYPTION_KEY",
      "VIDEO_EXECUTOR_BASE_URL",
      "VIDEO_EXECUTOR_TOKEN",
    ]);
    expect(control.variables.PORT).toMatchObject({ type: "literal", value: "8080" });
  });

  it("sets no variable on Control that the Go service does not read", async () => {
    const source = await readFile("apps/go/internal/control/env.go", "utf8");
    const read = new Set(
      Array.from(source.matchAll(/\b(?:text|url)\("([A-Z][A-Z0-9_]*)"\)/gu), (match) => match[1]),
    );
    const control = service(
      projectFor({ ...commonEnvironment, SHUTTER_SECRETS_SEEDED: "true" }),
      "Shutter-Control",
    );

    // A variable the service ignores is a setting that silently does nothing.
    expect(read.size).toBeGreaterThan(20);
    expect(Object.keys(control.variables).filter((name) => !read.has(name))).toEqual([]);
  });

  it("builds the Control image as one static binary with a certificate store", async () => {
    const dockerfile = await readFile("apps/go/control.Dockerfile", "utf8");

    expect(dockerfile).toContain(
      'CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/control ./cmd/control',
    );
    // Control runs no media tool, so the certificate store is all it installs.
    expect(dockerfile).toContain("apt-get install -y --no-install-recommends ca-certificates \\\n");
    // CMD, so a start or pre-deploy command that names the binary runs as
    // written however the platform passes it; an ENTRYPOINT would be handed
    // the binary's own path as its first argument by one that appends.
    expect(dockerfile).toContain('CMD ["/usr/local/bin/control"]');
    expect(dockerfile).not.toMatch(/^ENTRYPOINT/mu);
    expect(dockerfile).toContain("USER shutter");
  });

  it("runs the Go tests against a Postgres they cannot skip", async () => {
    const dockerfile = await readFile("apps/go/test.Dockerfile", "utf8");

    expect(dockerfile).toContain("SHUTTER_REQUIRE_DATABASE=1");
    expect(dockerfile).toContain("SHUTTER_REQUIRE_MEDIA_TOOLS=1");
    expect(dockerfile).toContain(
      "SHUTTER_TEST_DATABASE_URL=postgres://postgres@127.0.0.1:5432/postgres",
    );
    expect(dockerfile).toContain("go test -race ./...");
  });

  it("pins Railpack's pnpm to packageManager and keeps pnpm's cache out of the image", async () => {
    const railpack = JSON.parse(await readFile("railpack.json", "utf8"));
    const workspace = JSON.parse(await readFile("package.json", "utf8"));

    // Railpack does not read packageManager for pnpm, so the two must move together.
    expect(`pnpm@${railpack.packages.pnpm}`).toBe(workspace.packageManager);
    // An install step named here would otherwise ship its unpruned /app.
    expect(railpack.steps).toEqual({
      install: { variables: { PNPM_CONFIG_CACHE_DIR: "/tmp/pnpm-cache" }, deployOutputs: [] },
      build: { variables: { PNPM_CONFIG_CACHE_DIR: "/tmp/pnpm-cache" } },
    });
  });

  it("bounds imgproxy and gives it no Media Store credential", () => {
    const project = projectFor({ ...commonEnvironment, SHUTTER_SECRETS_SEEDED: "true" });
    const imgproxy = service(project, "Shutter-Imgproxy");

    // Control presigns every R2 read imgproxy makes, Master Previews included.
    expect(Object.keys(imgproxy.variables).filter((name) => name.startsWith("S3_"))).toEqual([]);
    expect(service(project, "Shutter-Control").variables.S3_ACCESS_KEY_ID).toEqual({
      type: "preserve",
    });
    expect(imgproxy.variables.IMGPROXY_WORKERS).toMatchObject({ type: "literal", value: "4" });
    expect(imgproxy.variables.IMGPROXY_MALLOC).toMatchObject({
      type: "literal",
      value: "jemalloc",
    });
    // Freed pages go back to the kernel at once, so an idle imgproxy rests near its floor.
    expect(imgproxy.variables.MALLOC_CONF).toMatchObject({
      type: "literal",
      value: "dirty_decay_ms:0,muzzy_decay_ms:0",
    });
    expect(imgproxy.variables.IMGPROXY_TIMEOUT).toMatchObject({ type: "literal", value: "45" });
    expect(imgproxy.deploy).toMatchObject({
      drainingSeconds: 50,
      limitOverride: { containers: { cpu: 2, memoryBytes: 2_147_483_648 } },
    });
  });

  it("runs the Go Executors always on, each built from its Dockerfile", () => {
    const project = projectFor({ ...commonEnvironment, SHUTTER_SECRETS_SEEDED: "true" });
    const control = service(project, "Shutter-Control");
    const executors = [
      { kind: "video", name: "Shutter-Executor-Video", roleToken: "VIDEO_EXECUTOR_TOKEN" },
      { kind: "pdf", name: "Shutter-Executor-PDF", roleToken: "PDF_EXECUTOR_TOKEN" },
    ];

    expect(control.variables.VIDEO_EXECUTOR_BASE_URL).toMatchObject({
      type: "literal",
      value: "http://${{Shutter-Executor-Video.RAILWAY_PRIVATE_DOMAIN}}:8080",
    });
    expect(control.variables.PDF_EXECUTOR_BASE_URL).toMatchObject({
      type: "literal",
      value: "http://${{Shutter-Executor-PDF.RAILWAY_PRIVATE_DOMAIN}}:8080",
    });

    for (const { kind, name, roleToken } of executors) {
      const executor = service(project, name);

      // These services ran the Node Executors: the null clears their Railpack
      // build command, and the start command replaces their `node` one with the
      // Dockerfile's ENTRYPOINT. An Executor never sleeps.
      expect(executor.build).toEqual({
        builder: "DOCKERFILE",
        dockerfilePath: `apps/go/${kind}.Dockerfile`,
        watchPatterns: ["/apps/go/**"],
        buildCommand: null,
      });
      expect(executor.deploy).toEqual({
        sleepApplication: false,
        startCommand: "/usr/local/bin/executor",
        healthcheckPath: "/healthz",
        healthcheckTimeout: 30,
        limitOverride: { containers: { cpu: 2, memoryBytes: 2_147_483_648 } },
        multiRegionConfig: { "us-west2": { numReplicas: 1 } },
      });
      expect(executor.networking).toEqual({ privateNetworkEndpoint: `shutter-executor-${kind}` });
      // The Media Store keys stay where the credential stage put them, and no
      // Railpack or Node variable is left for a Dockerfile build to ignore.
      expect(executor.variables).toEqual({
        CONTROL_BASE_URL: {
          type: "literal",
          value: "http://${{Shutter-Control.RAILWAY_PRIVATE_DOMAIN}}:8080",
        },
        PORT: { type: "literal", value: "8080" },
        S3_BUCKET: { type: "literal", value: "example-media" },
        S3_ENDPOINT: {
          type: "literal",
          value: "https://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.r2.cloudflarestorage.com",
        },
        S3_REGION: { type: "literal", value: "auto" },
        S3_ACCESS_KEY_ID: { type: "preserve" },
        S3_SECRET_ACCESS_KEY: { type: "preserve" },
        EXECUTOR_ROLE_TOKEN: {
          type: "reference",
          resource: "service.Shutter-Control",
          output: roleToken,
        },
      });
    }
  });

  it("gives an unseeded Executor no credential", () => {
    const project = projectFor({ ...commonEnvironment });

    for (const name of ["Shutter-Executor-Video", "Shutter-Executor-PDF"]) {
      expect(Object.keys(service(project, name).variables).sort()).toEqual([
        "CONTROL_BASE_URL",
        "PORT",
        "S3_BUCKET",
        "S3_ENDPOINT",
        "S3_REGION",
      ]);
    }
  });

  it("builds each Go Executor image with its media tools and a certificate store", async () => {
    const tools = {
      video: "ca-certificates ffmpeg",
      pdf: "ca-certificates ffmpeg poppler-data poppler-utils",
    };

    for (const [kind, packages] of Object.entries(tools)) {
      const dockerfile = await readFile(`apps/go/${kind}.Dockerfile`, "utf8");

      expect(dockerfile).toContain(
        `go build -trimpath -ldflags="-s -w" -o /out/executor ./cmd/executor-${kind}`,
      );
      // Recommended packages are skipped, so what the Executor needs is named here.
      expect(dockerfile).toContain(`apt-get install -y --no-install-recommends ${packages} \\\n`);
      expect(dockerfile).toContain('ENTRYPOINT ["/usr/local/bin/executor"]');
      expect(dockerfile).toContain("USER shutter");
    }
  });

  it("rejects ambiguous seeding state and invalid inputs", () => {
    expect(() =>
      parseDeploymentInput({ ...commonEnvironment, SHUTTER_SECRETS_SEEDED: "maybe" }),
    ).toThrow("must be true or false");
    expect(() =>
      parseDeploymentInput({
        ...commonEnvironment,
        SHUTTER_R2_BUCKET: "Invalid_Bucket",
      }),
    ).toThrow("3-63 lowercase");
  });

  it("binds the Worker to the Media Store on Web standards only", async () => {
    const wrangler = JSON.parse(await readFile("apps/edge/wrangler.jsonc", "utf8"));
    expect(wrangler.name).toBe("shutter-edge");
    expect(wrangler.compatibility_flags).toBeUndefined();
    // ADR 0031: no Workers Caching in front of the delivery Worker. Enabling it
    // changes private, range, HEAD, and purge behaviour, not just hit rates.
    expect(wrangler.cache).toBeUndefined();
    expect(wrangler.exports).toBeUndefined();
    // The Worker runs where the request lands; Smart Placement stays off.
    expect(wrangler.placement).toBeUndefined();
    expect(wrangler.r2_buckets).toEqual([
      { binding: "MEDIA_STORE", bucket_name: "shutter-renditions" },
    ]);
    expect(wrangler.routes).toEqual([{ pattern: "shutter-edge.traydr.dev", custom_domain: true }]);
    expect(wrangler.secrets.required).toEqual([
      "EDGE_CONFIG_TOKEN",
      "ORIGIN_AUTH_TOKEN",
      "ORIGIN_BASE_URL",
    ]);
  });

  it("retains the R2 lifecycle and imgproxy network guards", async () => {
    const lifecycle = JSON.parse(await readFile("infra/cloudflare/r2-lifecycle.json", "utf8"));
    expect(lifecycle.rules).toEqual([
      {
        id: "expire-delivery-cache-after-30-days",
        enabled: true,
        conditions: { prefix: "cache/" },
        deleteObjectsTransition: { condition: { type: "Age", maxAge: 2_592_000 } },
      },
    ]);

    const project = projectFor({ ...commonEnvironment });
    const imgproxy = service(project, "Shutter-Imgproxy");
    expect(imgproxy.source.image).toBe("ghcr.io/imgproxy/imgproxy:v4.0.17");
    for (const guard of [
      "IMGPROXY_ALLOW_LINK_LOCAL_SOURCE_ADDRESSES",
      "IMGPROXY_ALLOW_LOOPBACK_SOURCE_ADDRESSES",
      "IMGPROXY_ALLOW_PRIVATE_SOURCE_ADDRESSES",
      "IMGPROXY_ALLOW_SECURITY_OPTIONS",
    ]) {
      expect(imgproxy.variables[guard]).toMatchObject({ type: "literal", value: "false" });
    }
  });

  it("keeps Control's imgproxy timeouts on the right side of imgproxy's own", async () => {
    const imgproxy = service(projectFor({ ...commonEnvironment }), "Shutter-Imgproxy");
    const source = await readFile("apps/go/internal/imgproxy/imgproxy.go", "utf8");
    const seconds = (name: string) => {
      const declared = new RegExp(`^\\t${name} = (\\d+) \\* time\\.Second$`, "mu").exec(source);
      if (declared?.[1] === undefined) throw new Error(`${name} is not declared in whole seconds`);

      return Number(declared[1]);
    };

    // imgproxy answers its own processing timeout before Control gives up.
    expect(imgproxy.variables.IMGPROXY_TIMEOUT).toMatchObject({ type: "literal", value: "45" });
    expect(seconds("RequestTimeout")).toBeGreaterThan(45);
    // Control drops an idle connection before imgproxy's 10-second default closes it.
    expect(imgproxy.variables.IMGPROXY_KEEP_ALIVE_TIMEOUT).toBeUndefined();
    expect(seconds("IdleSocketTimeout")).toBeLessThan(10);
    // The Node Control, kept for a rollback, holds the same two bounds.
    expect(IMGPROXY_REQUEST_TIMEOUT_MS).toBe(seconds("RequestTimeout") * 1_000);
    expect(IMGPROXY_IDLE_SOCKET_TIMEOUT_MS).toBe(seconds("IdleSocketTimeout") * 1_000);
  });
});
