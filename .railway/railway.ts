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
const imgproxyPort = 8080;
/** imgproxy's budget for one whole request: queueing, the source download, and rendering. */
const imgproxyTimeoutSeconds = 45;
const workspaceWatchPatterns = [
  "/package.json",
  "/pnpm-lock.yaml",
  "/pnpm-workspace.yaml",
  "/railpack.json",
];
const executorWatchPatterns = [
  "/packages/executor-runtime/**",
  "/packages/protocol/**",
  ...workspaceWatchPatterns,
];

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
      // Without a cap the container may use the plan's maximum, and imgproxy
      // sizes its default worker pool from the CPUs it is allowed.
      limitOverride: { containers: { cpu: 2, memoryBytes: 2 * 1024 ** 3 } },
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

  // The Node services build with Railpack and the repository's railpack.json.
  // Pruning drops devDependencies from the image once the build is done; see
  // docs/research/railpack-images.md for what it keeps.
  const railpackEnv = { RAILPACK_PRUNE_DEPS: "true" };

  const controlEnv: ServiceEnv = {
    CLOUDFLARE_ZONE_ID: input.cloudflareZoneId,
    DATABASE_URL: Jobs.env.DATABASE_URL,
    EDGE_BASE_URL: `https://${input.edgeDomain}`,
    IMGPROXY_BASE_URL: `http://\${{Shutter-Imgproxy.RAILWAY_PRIVATE_DOMAIN}}:${imgproxyPort}`,
    IMGPROXY_ALLOWED_SOURCES: Imgproxy.env.IMGPROXY_ALLOWED_SOURCES,
    NODE_ENV: "production",
    PDF_EXECUTOR_BASE_URL: `http://\${{Shutter-Executor-PDF.RAILWAY_PRIVATE_DOMAIN}}:${nodePort}`,
    PORT: String(nodePort),
    VIDEO_EXECUTOR_BASE_URL: `http://\${{Shutter-Executor-Video.RAILWAY_PRIVATE_DOMAIN}}:${nodePort}`,
    ...controlSecretEnv,
    ...observabilityEnv,
    ...s3Env,
    ...railpackEnv,
  };

  // Every Node service runs its built entrypoint with `node` rather than
  // `pnpm --filter … start`, from the repository root (Railpack's /app). Node is
  // then PID 1 and receives Railway's SIGTERM itself, and no package-manager
  // process stays resident beside it.
  const Control = service("Shutter-Control", {
    source: repository,
    build: {
      builder: "RAILPACK",
      buildEnvironment: "V3",
      buildCommand: "pnpm --filter @shutter/control... build",
      watchPatterns: [
        "/apps/control/**",
        "/packages/admin-api/**",
        "/packages/protocol/**",
        ...workspaceWatchPatterns,
      ],
    },
    start: "node apps/control/dist/index.js",
    preDeploy: "node apps/control/dist/migrate.js",
    replicas: { [input.railwayRegion]: 1 },
    healthcheck: "/healthz",
    healthcheckTimeout: 30,
    deploy: { drainingSeconds: 15 },
    networking: { privateNetworkEndpoint: "shutter-control" },
    domains: [{ domain: input.controlDomain, port: nodePort }],
    env: controlEnv,
  });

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
    deploy: { sleepApplication: true },
    networking: { privateNetworkEndpoint: "shutter-admin" },
    domains: [{ domain: input.adminDomain, port: nodePort }],
    env: {
      ADMIN_TRUST_PROXY_HEADERS: "true",
      CONTROL_BASE_URL: `http://\${{Shutter-Control.RAILWAY_PRIVATE_DOMAIN}}:${nodePort}`,
      NODE_ENV: "production",
      PORT: String(nodePort),
      ...adminSecretEnv,
      ...railpackEnv,
    },
  });

  const executorEnvironment = (roleToken: "PDF_EXECUTOR_TOKEN" | "VIDEO_EXECUTOR_TOKEN") => {
    const values: ServiceEnv = {
      CONTROL_BASE_URL: `http://\${{Shutter-Control.RAILWAY_PRIVATE_DOMAIN}}:${nodePort}`,
      NODE_ENV: "production",
      PORT: String(nodePort),
      ...s3Env,
      ...railpackEnv,
    };
    if (seeded) values.EXECUTOR_ROLE_TOKEN = ref(Control, roleToken);
    return values;
  };

  const VideoExecutor = service("Shutter-Executor-Video", {
    source: repository,
    build: {
      builder: "RAILPACK",
      buildEnvironment: "V3",
      buildCommand: "pnpm --filter @shutter/executor-video... build",
      watchPatterns: ["/apps/executor-video/**", ...executorWatchPatterns],
    },
    start: "node apps/executor-video/dist/index.js",
    replicas: { [input.railwayRegion]: 1 },
    healthcheck: "/healthz",
    healthcheckTimeout: 30,
    deploy: { sleepApplication: true },
    networking: { privateNetworkEndpoint: "shutter-executor-video" },
    env: {
      ...executorEnvironment("VIDEO_EXECUTOR_TOKEN"),
      RAILPACK_DEPLOY_APT_PACKAGES: "ffmpeg",
    },
  });

  const PdfExecutor = service("Shutter-Executor-PDF", {
    source: repository,
    build: {
      builder: "RAILPACK",
      buildEnvironment: "V3",
      buildCommand: "pnpm --filter @shutter/executor-pdf... build",
      watchPatterns: ["/apps/executor-pdf/**", ...executorWatchPatterns],
    },
    start: "node apps/executor-pdf/dist/index.js",
    replicas: { [input.railwayRegion]: 1 },
    healthcheck: "/healthz",
    healthcheckTimeout: 30,
    deploy: { sleepApplication: true },
    networking: { privateNetworkEndpoint: "shutter-executor-pdf" },
    env: {
      ...executorEnvironment("PDF_EXECUTOR_TOKEN"),
      RAILPACK_DEPLOY_APT_PACKAGES: "ffmpeg poppler-utils",
    },
  });

  const Delivery = group("Delivery", [Control, Admin, Imgproxy, VideoExecutor, PdfExecutor]);
  return project(input.projectName, {
    resources: [Delivery, Jobs, ...(JobsVolume ? [JobsVolume] : [])],
  });
}

export default defineRailway(() => buildRailwayProject(process.env));
