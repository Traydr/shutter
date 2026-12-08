import { readdir, readFile } from "node:fs/promises";
import { describe, expect, it } from "vitest";

/** A file the Go module carries a copy of, and where the copy lives. */
interface CopiedFile {
  source: string;
  copy: string;
}

async function differing(files: readonly CopiedFile[]): Promise<string[]> {
  const stale: string[] = [];
  for (const { source, copy } of files) {
    const [original, copied] = await Promise.all([
      readFile(source),
      readFile(copy).catch(() => undefined),
    ]);
    if (copied === undefined || !original.equals(copied)) stale.push(copy);
  }

  return stale;
}

async function filesNamed(directory: string, pattern: RegExp): Promise<string[]> {
  const entries = await readdir(directory, { withFileTypes: true });

  return entries
    .flatMap((entry) => (entry.isFile() && pattern.test(entry.name) ? [entry.name] : []))
    .sort();
}

/**
 * The Go module embeds files that live elsewhere in the repository, because
 * `go:embed` cannot reach outside the module. Each copy must equal its source
 * byte for byte; these checks say which way to copy when one does not.
 */
describe("files the Go Control embeds", () => {
  it("serves the same favicons as the workspace assets", async () => {
    const embedded = "apps/go/internal/control/assets";
    const names = await filesNamed(embedded, /^favicon\./u);

    expect(names).toEqual(["favicon.ico", "favicon.svg"]);
    // The artwork is edited in assets/, so that side is the source.
    expect(
      await differing(
        names.map((name) => ({ source: `assets/${name}`, copy: `${embedded}/${name}` })),
      ),
      `these copies differ from assets/; copy from assets/ into ${embedded}`,
    ).toEqual([]);
  });
});

describe("the Go module's environment", () => {
  it("is read only where a process starts", async () => {
    const entries = await readdir("apps/go", { recursive: true, withFileTypes: true });
    const reading: string[] = [];
    for (const entry of entries) {
      if (!entry.isFile() || !entry.name.endsWith(".go") || entry.name.endsWith("_test.go")) {
        continue;
      }

      const path = `${entry.parentPath}/${entry.name}`;
      // A comment may name the function; only code that calls it counts.
      const code = (await readFile(path, "utf8")).replace(/\/\/.*$/gmu, "");
      if (
        /\b(?:os\.(?:Getenv|LookupEnv|Environ|ExpandEnv)|syscall\.(?:Getenv|Environ))\b/u.test(code)
      ) {
        reading.push(path);
      }
    }

    // Control parses its configuration once, in internal/control/env.go, from
    // the lookup cmd/control hands in. A package that asks the process itself
    // has a setting no test can supply and no boot report names. A new entry
    // here needs the same care as a new variable.
    expect(reading.sort()).toEqual([
      "apps/go/cmd/control/main.go",
      "apps/go/internal/app/serve.go",
      "apps/go/internal/database/dbtest/dbtest.go",
      "apps/go/internal/executor/server.go",
      "apps/go/internal/media/command.go",
    ]);
  });
});
