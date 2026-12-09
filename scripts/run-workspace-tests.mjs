import { spawnSync } from "node:child_process";

// Cloudflare Workers Builds sets WORKERS_CI=1. It builds and deploys the Worker,
// so it runs the Worker's tests and leaves the Node suite to the local gate.
const skipNodeTests = process.env.WORKERS_CI === "1";
const steps = skipNodeTests
  ? [["pnpm", ["test:worker"]]]
  : [
      ["pnpm", ["test:node"]],
      ["pnpm", ["test:worker"]],
    ];

if (skipNodeTests) {
  console.log("WORKERS_CI=1: skipping pnpm test:node");
}

for (const [command, args] of steps) {
  const result = spawnSync(command, args, { stdio: "inherit", shell: true });
  if (result.status) process.exit(result.status ?? 1);
}
