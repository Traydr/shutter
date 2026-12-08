/** biome-ignore-all lint/suspicious/noTemplateCurlyInString: Railway resolves service references at deploy time. */
import {
  defineRailway,
  github,
  group,
  image,
  postgres,
  preserve,
  project,
  ref,
  type ServiceConfigInput,
  service,
  type VariableValue,
  volume,
} from "railway/iac";
import { parseDeploymentInput } from "./deployment-input.ts";

const nodePort = 8080;
const controlPort = 8080;
/** Where Control's Dockerfile installs its binary. */
const controlBinary = "/usr/local/bin/control";
const executorPort = 8080;
/** Where both Executor Dockerfiles install their binary. */
const executorBinary = "/usr/local/bin/executor";
const imgproxyPort = 8080;
/** imgproxy's budget for one whole request: queueing, the source download, and rendering. */
const imgproxyTimeoutSeconds = 45;
const workspaceWatchPatterns = [
  "/package.json",
  "/pnpm-lock.yaml",
  "/pnpm-workspace.yaml",
  "/railpack.json",
];

const executors = {
  pdf: { name: "Shutter-Executor-PDF", roleToken: "PDF_EXECUTOR_TOKEN" },
  video: { name: "Shutter-Executor-Video", roleToken: "VIDEO_EXECUTOR_TOKEN" },
} as const;

/** The variables of one service as the Railway SDK accepts them. */
type ServiceEnv = NonNullable<ServiceConfigInput["env"]>;

function preserved<K extends string>(names: readonly K[]): Record<K, VariableValue> {
  // SAFETY: `names` is exactly the key set K, and every entry maps to a preserve() value.
  return Object.fromEntries(names.map((name) => [name, preserve()] as const)) as Record<
    K,
    VariableValue
  >;
}

export function buildRailwayProject(environment: NodeJS.ProcessEnv) {
  const input = parseDeploymentInput(environment);
  // Only credentials are ever preserve()d, and only once the credential stage
  // has seeded them. Every non-secret value is an unconditional literal from
  // the deployment input, so changing the input actually changes the plan.
  const seeded = input.secretsSeeded;
  const repository = github(input.repository);
  const s3PublicEnv = {
    S3_BUCKET: input.r2Bucket,
    S3_ENDPOINT: input.r2Endpoint,
    S3_REGION: input.r2Region,
  };
  const s3CredentialEnv: Record<string, VariableValue> = seeded
    ? preserved(["S3_ACCESS_KEY_ID", "S3_SECRET_ACCESS_KEY"])
    : {};
  const s3Env = { ...s3PublicEnv, ...s3CredentialEnv };
  const imgproxyCredentialEnv: Record<string, VariableValue> = seeded
    ? preserved(["IMGPROXY_KEY", "IMGPROXY_SALT", "IMGPROXY_SECRET"])
    : {};

  // Every service this file builds is capped at 2 vCPU and 2 GB. Without a cap
  // a container may use the plan's maximum, so a runaway one is billed for it
  // before anyone notices. postgres() has no option for a cap, and one set by
  // hand takes the database out of Railway's support scope (see the
  // self-hosting runbook).
  const serviceLimit = { containers: { cpu: 2, memoryBytes: 2 * 1024 ** 3 } };

  // imgproxy fetches every source over HTTPS, Master Previews included: Control
  // presigns those R2 reads itself. The renderer of untrusted images therefore
  // holds no Media Store credential.
  const Imgproxy = service("Shutter-Imgproxy", {
    source: image("ghcr.io/imgproxy/imgproxy:v4.0.17", {
      autoUpdates: { type: "disabled" },
    }),
    replicas: { [input.railwayRegion]: 1 },
    healthcheck: "/health",
    healthcheckTimeout: 30,
    deploy: {
      // On SIGTERM imgproxy stops accepting and finishes in-flight renders, each
      // bounded by IMGPROXY_TIMEOUT, so a redeploy (an allowlist change, for
      // one) only has to wait that long before Railway's SIGKILL.
      drainingSeconds: imgproxyTimeoutSeconds + 5,
      // imgproxy sizes its default worker pool from the CPUs it is allowed.
      limitOverride: serviceLimit,
    },
    networking: { privateNetworkEndpoint: "shutter-imgproxy" },
    env: {
      IMGPROXY_ALLOWED_SOURCES: input.imgproxyAllowedSources,
      IMGPROXY_ALLOW_LINK_LOCAL_SOURCE_ADDRESSES: "false",
      IMGPROXY_ALLOW_LOOPBACK_SOURCE_ADDRESSES: "false",
      IMGPROXY_ALLOW_PRIVATE_SOURCE_ADDRESSES: "false",
      IMGPROXY_ALLOW_SECURITY_OPTIONS: "false",
      IMGPROXY_BIND: `:${imgproxyPort}`,
      IMGPROXY_DOWNLOAD_TIMEOUT: "30",
      IMGPROXY_IGNORE_SSL_VERIFICATION: "false",
      // The image's entrypoint preloads its bundled jemalloc, which fragments
      // less than glibc malloc under bursts of large decodes.
      IMGPROXY_MALLOC: "jemalloc",
      IMGPROXY_MAX_ANIMATION_FRAMES: "1",
      IMGPROXY_MAX_REDIRECTS: "2",
      IMGPROXY_MAX_RESULT_DIMENSION: "3840",
      IMGPROXY_MAX_SRC_FILE_SIZE: "134217728",
      IMGPROXY_MAX_SRC_RESOLUTION: "50",
      IMGPROXY_PNG_UNLIMITED: "false",
      IMGPROXY_SIGNATURE_SIZE: "32",
      IMGPROXY_SVG_UNLIMITED: "false",
      IMGPROXY_TIMEOUT: String(imgproxyTimeoutSeconds),
      IMGPROXY_TTL: "0",
      // Concurrent image requests, download included; the rest queue within
      // IMGPROXY_TIMEOUT. The default, two per allowed CPU, follows the host.
      IMGPROXY_WORKERS: "4",
      // jemalloc keeps freed pages for ten seconds of allocator activity, and an
      // idle imgproxy has none, so the last burst's pages stay resident until
      // the next request. Returning them as they are freed took resting memory
      // from about 90 MB to 35 MB and the peak of a burst from 365 MB to 65 MB,
      // with no measured change in render time.
      MALLOC_CONF: "dirty_decay_ms:0,muzzy_decay_ms:0",
      ...imgproxyCredentialEnv,
    },
  });

  const Jobs = postgres("Shutter-Jobs", { region: input.railwayRegion });
  // Railway IaC 3.5.2 creates this volume implicitly for postgres(), but does
  // not retain it in the next desired graph. Declare the live volume as soon
  // as its name is known (discovered after the first apply, or supplied for an
  // imported project) so later plans cannot propose deleting the database's
  // attached storage.
  const JobsVolume = input.jobsVolumeName
    ? volume(input.jobsVolumeName, {
        allowOnlineResize: true,
        region: input.railwayRegion,
        sizeMB: 50_000,
        alerts: { usage: { "80": {}, "95": {}, "100": {} } },
      })
    : undefined;

  const controlSecretEnv: Record<string, VariableValue> = seeded
    ? preserved([
        "ADMIN_API_TOKEN",
        "CLOUDFLARE_CACHE_PURGE_TOKEN",
        "EDGE_CONFIG_TOKEN",
        "IMGPROXY_KEY",
        "IMGPROXY_SALT",
        "IMGPROXY_SECRET",
        "ORIGIN_AUTH_TOKEN",
        "PDF_EXECUTOR_TOKEN",
        "SHUTTER_ENCRYPTION_KEY",
        "VIDEO_EXECUTOR_TOKEN",
      ])
    : {};
  const observabilityEnv: Record<string, string | VariableValue> = seeded
    ? {
        ...preserved([
          "OTEL_EXPORTER_OTLP_LOGS_ALLOWED_ENDPOINTS",
          "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT",
          "OTEL_EXPORTER_OTLP_LOGS_HEADERS",
        ]),
        OTEL_EXPORTER_OTLP_LOGS_PROTOCOL: "http/json",
        OTEL_EXPORTER_OTLP_LOGS_TIMEOUT: "5000",
      }
    : {};

  // Control carries no Node or Railpack variable: it names its environment in
  // logs from Railway's own RAILWAY_ENVIRONMENT_NAME, and a Dockerfile build
  // reads neither.
  const controlEnv: ServiceEnv = {
    CLOUDFLARE_ZONE_ID: input.cloudflareZoneId,
    DATABASE_URL: Jobs.env.DATABASE_URL,
    EDGE_BASE_URL: `https://${input.edgeDomain}`,
    IMGPROXY_BASE_URL: `http://\${{Shutter-Imgproxy.RAILWAY_PRIVATE_DOMAIN}}:${imgproxyPort}`,
    IMGPROXY_ALLOWED_SOURCES: Imgproxy.env.IMGPROXY_ALLOWED_SOURCES,
    PDF_EXECUTOR_BASE_URL: `http://\${{Shutter-Executor-PDF.RAILWAY_PRIVATE_DOMAIN}}:${executorPort}`,
    PORT: String(controlPort),
    VIDEO_EXECUTOR_BASE_URL: `http://\${{Shutter-Executor-Video.RAILWAY_PRIVATE_DOMAIN}}:${executorPort}`,
    ...controlSecretEnv,
    ...observabilityEnv,
    ...s3Env,
  };

  // Control is Go (docs/adr/0036), built from its own Dockerfile in the module
  // it shares with the Executors. The binary is PID 1 and receives Railway's
  // SIGTERM itself. The same binary migrates before each deploy with the goose
  // migrations it embeds (docs/adr/0037).
  const Control = service("Shutter-Control", {
    source: repository,
    build: {
      builder: "DOCKERFILE",
      dockerfilePath: "apps/go/control.Dockerfile",
      watchPatterns: ["/apps/go/**"],
      // Railway keeps a command that is merely left out, and this service ran
      // the Node Control: clear its Railpack build command.
      buildCommand: null,
    },
    // Both commands name the binary, so the Node commands this service had
    // cannot survive in their place. `predeploy` migrates and then reads the
    // whole registry without writing; if it cannot, the deploy fails and the
    // release that is running keeps serving.
    start: `${controlBinary} serve`,
    preDeploy: `${controlBinary} predeploy`,
    replicas: { [input.railwayRegion]: 1 },
    healthcheck: "/healthz",
    healthcheckTimeout: 30,
    deploy: { drainingSeconds: 15, limitOverride: serviceLimit },
    networking: { privateNetworkEndpoint: "shutter-control" },
    domains: [{ domain: input.controlDomain, port: controlPort }],
    env: controlEnv,
  });

  // The admin application is the one Node service. It builds with Railpack and
  // the repository's railpack.json; pruning drops devDependencies from the
  // image once the build is done (docs/research/railpack-images.md says what it
  // keeps). It runs its built entrypoint with `node` rather than
  // `pnpm --filter … start`, from the repository root (Railpack's /app), so Node
  // is PID 1, receives Railway's SIGTERM itself, and no package-manager process
  // stays resident beside it.
  const railpackEnv = { RAILPACK_PRUNE_DEPS: "true" };

  // The admin application holds two secrets: its operator login, and Control's
  // admin credential, which it reads from Control's own variable so the two
  // can never drift. It sleeps when idle; an operator visit wakes it.
  const adminSecretEnv: ServiceEnv = seeded
    ? { ADMIN_BOOTSTRAP_TOKEN: preserve(), CONTROL_ADMIN_TOKEN: ref(Control, "ADMIN_API_TOKEN") }
    : {};
  const Admin = service("Shutter-Admin", {
    source: repository,
    build: {
      builder: "RAILPACK",
      buildEnvironment: "V3",
      buildCommand: "pnpm --filter @shutter/admin... build",
      watchPatterns: [
        "/apps/admin/**",
        "/packages/admin-api/**",
        "/packages/protocol/**",
        ...workspaceWatchPatterns,
      ],
    },
    // Railpack bakes CI=true into the image, and Nitro's server (srvx) installs
    // no SIGTERM handler under CI. As PID 1, Node would then ignore SIGTERM
    // until Railway's SIGKILL, so the admin application starts without it.
    start: "env -u CI node apps/admin/.output/server/index.mjs",
    replicas: { [input.railwayRegion]: 1 },
    deploy: { sleepApplication: true, limitOverride: serviceLimit },
    networking: { privateNetworkEndpoint: "shutter-admin" },
    domains: [{ domain: input.adminDomain, port: nodePort }],
    env: {
      ADMIN_TRUST_PROXY_HEADERS: "true",
      CONTROL_BASE_URL: `http://\${{Shutter-Control.RAILWAY_PRIVATE_DOMAIN}}:${controlPort}`,
      NODE_ENV: "production",
      PORT: String(nodePort),
      ...adminSecretEnv,
      ...railpackEnv,
    },
  });

  // The Executors are Go (docs/adr/0035), each built from its own Dockerfile.
  // They run all the time instead of sleeping: a wake then costs no cold start,
  // and an idle one holds under 20 MB because it gives back the page cache its
  // media tools leave behind.
  const executor = (kind: "pdf" | "video") => {
    const { name, roleToken } = executors[kind];
    const env: ServiceEnv = {
      CONTROL_BASE_URL: `http://\${{Shutter-Control.RAILWAY_PRIVATE_DOMAIN}}:${controlPort}`,
      PORT: String(executorPort),
      ...s3Env,
    };
    if (seeded) env.EXECUTOR_ROLE_TOKEN = ref(Control, roleToken);

    return service(name, {
      source: repository,
      build: {
        builder: "DOCKERFILE",
        dockerfilePath: `apps/go/${kind}.Dockerfile`,
        watchPatterns: ["/apps/go/**"],
        // Railway keeps a command that is merely left out, and these services
        // ran the Node Executors: clear their Railpack build command.
        buildCommand: null,
      },
      // The same as the Dockerfile's ENTRYPOINT, stated so the Node start
      // command these services had cannot survive in its place.
      start: executorBinary,
      // Stated rather than left out: these services slept as Node Executors.
      deploy: { sleepApplication: false, limitOverride: serviceLimit },
      replicas: { [input.railwayRegion]: 1 },
      healthcheck: "/healthz",
      healthcheckTimeout: 30,
      networking: { privateNetworkEndpoint: `shutter-executor-${kind}` },
      env,
    });
  };
  const VideoExecutor = executor("video");
  const PdfExecutor = executor("pdf");

  const Delivery = group("Delivery", [Control, Admin, Imgproxy, VideoExecutor, PdfExecutor]);
  return project(input.projectName, {
    resources: [Delivery, Jobs, ...(JobsVolume ? [JobsVolume] : [])],
  });
}

export default defineRailway(() => buildRailwayProject(process.env));
