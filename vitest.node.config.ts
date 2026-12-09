import { defineConfig } from "vitest/config";

export default defineConfig({
  test: {
    projects: [
      {
        test: {
          name: "services",
          include: [
            "apps/admin/src/**/*.test.ts",
            "apps/cli/src/**/*.test.ts",
            "packages/*/src/**/*.test.ts",
          ],
        },
      },
      {
        // The guards on what is outside the workspace packages: the deployment
        // configuration and the Go module's generated fixtures and copied files.
        test: {
          name: "deployment",
          include: ["test/**/*.test.ts"],
        },
      },
    ],
  },
});
