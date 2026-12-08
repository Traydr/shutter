// Command control is Shutter Control: the origin's control plane.
//
//	control [serve]              run the service (the default)
//	control migrate              apply pending database migrations
//	control import-spaces FILE   import a Space Registry document
//	control check                read every Space as this implementation would, and report
//	control predeploy            migrate, then check: what a deploy runs before it starts
//
// Exit codes: 0 for success, 1 for a failure, 2 for a command line this binary
// does not understand.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	"shutter/internal/app"
	"shutter/internal/database"
	"shutter/internal/registry"
)

const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

const usage = `Usage: control [command]

Commands:
  serve                 run the service (the default)
  migrate               apply pending database migrations (needs DATABASE_URL)
  import-spaces FILE    import a Space Registry document
                        (needs DATABASE_URL and SHUTTER_ENCRYPTION_KEY)
  check                 read every Space, Capability Key, and resolver credential
                        as this implementation would, without writing, and report
                        (needs DATABASE_URL and SHUTTER_ENCRYPTION_KEY)
  predeploy             migrate, then check, so a release that cannot read the
                        registry does not replace the one that is running
                        (needs DATABASE_URL; checks when SHUTTER_ENCRYPTION_KEY is set)
`

// cli is the process a command runs in.
type cli struct {
	lookup func(name string) (string, bool)
	stdout io.Writer
	stderr io.Writer
}

// variable reads an environment variable; an empty one is unset.
func (process cli) variable(name string) string {
	value, _ := process.lookup(name)

	return value
}

func main() {
	os.Exit(run(context.Background(), os.Args[1:], cli{lookup: os.LookupEnv, stdout: os.Stdout, stderr: os.Stderr}))
}

func run(ctx context.Context, arguments []string, process cli) int {
	command := "serve"
	if len(arguments) > 0 {
		command, arguments = arguments[0], arguments[1:]
	}

	switch command {
	case "serve":
		if len(arguments) > 0 {
			return process.misuse("serve takes no arguments")
		}

		return app.Serve(ctx, app.Process{Lookup: process.lookup, Stdout: process.stdout, Stderr: process.stderr})
	case "migrate":
		if len(arguments) > 0 {
			return process.misuse("migrate takes no arguments")
		}

		return process.migrate(ctx)
	case "import-spaces":
		if len(arguments) != 1 {
			return process.misuse("import-spaces takes one argument, the document to import")
		}

		return process.importSpaces(ctx, arguments[0])
	case "check":
		if len(arguments) > 0 {
			return process.misuse("check takes no arguments")
		}

		return process.check(ctx)
	case "predeploy":
		if len(arguments) > 0 {
			return process.misuse("predeploy takes no arguments")
		}

		return process.predeploy(ctx)
	case "help", "-h", "--help":
		fmt.Fprint(process.stdout, usage)

		return exitOK
	default:
		return process.misuse("unknown command")
	}
}

// misuse reports a command line this binary does not understand. It never
// echoes an argument: one may be a pasted secret.
func (process cli) misuse(problem string) int {
	fmt.Fprintf(process.stderr, "control: %s\n\n%s", problem, usage)

	return exitUsage
}

func (process cli) migrate(ctx context.Context) int {
	databaseURL := process.variable("DATABASE_URL")
	if databaseURL == "" {
		fmt.Fprintln(process.stderr, "DATABASE_URL is required")

		return exitFailure
	}

	done, err := database.MigrateURL(ctx, databaseURL)
	if err != nil {
		fmt.Fprintln(process.stderr, "Database migration failed.")
		fmt.Fprintln(process.stderr, err.Error())

		return exitFailure
	}
	if len(done) == 0 {
		fmt.Fprintln(process.stdout, "migrate: the schema is current")
	}
	for _, line := range done {
		fmt.Fprintln(process.stdout, "migrate: "+line)
	}

	return exitOK
}

// predeploy is what a deploy runs before it starts the new release: the
// migrations, then the check. Either failing fails the deploy, which leaves the
// release that is running in place. A release with no encryption key does not
// read the registry (the feature is off), so there is nothing to check and the
// first deploy of a new environment, before its secrets exist, still migrates.
func (process cli) predeploy(ctx context.Context) int {
	if code := process.migrate(ctx); code != exitOK {
		return code
	}
	if process.variable("SHUTTER_ENCRYPTION_KEY") == "" {
		fmt.Fprintln(process.stdout, "check skipped: SHUTTER_ENCRYPTION_KEY is not set, so this release does not read the registry")

		return exitOK
	}

	return process.check(ctx)
}

// registryInputs reads the two variables every registry command needs. It
// reports false after telling the operator which one is missing or malformed.
func (process cli) registryInputs(command string) (databaseURL string, encryptionKey []byte, ok bool) {
	databaseURL = process.variable("DATABASE_URL")
	encoded := process.variable("SHUTTER_ENCRYPTION_KEY")
	if databaseURL == "" || encoded == "" {
		fmt.Fprintf(process.stderr, "Usage: DATABASE_URL=... SHUTTER_ENCRYPTION_KEY=... control %s\n", command)

		return "", nil, false
	}

	encryptionKey, err := registry.DecodeEncryptionKey(encoded)
	if err != nil {
		fmt.Fprintln(process.stderr, registry.ErrEncryptionKey.Error())

		return "", nil, false
	}

	return databaseURL, encryptionKey, true
}

func (process cli) importSpaces(ctx context.Context, inputPath string) int {
	databaseURL, encryptionKey, ok := process.registryInputs("import-spaces <input.json>")
	if !ok {
		return exitFailure
	}

	// The import runs inside a timed maintenance window; the operator needs
	// the precise diagnostic. Parse and verification messages name fields,
	// never token or key material.
	failed := func(err error) int {
		fmt.Fprintln(process.stderr, "Space Registry import failed.")
		fmt.Fprintln(process.stderr, err.Error())

		return exitFailure
	}

	document, err := os.Open(inputPath)
	if err != nil {
		return failed(errors.New("the document could not be opened"))
	}
	defer document.Close()

	pool, err := database.Open(ctx, databaseURL)
	if err != nil {
		return failed(err)
	}
	defer pool.Close()

	spaces, err := registry.NewPostgres(pool, registry.Options{EncryptionKey: encryptionKey})
	if err != nil {
		return failed(err)
	}
	defer spaces.Wait()

	result, err := registry.ImportDocument(ctx, spaces, document)
	if err != nil {
		return failed(err)
	}
	fmt.Fprintf(process.stdout, "Imported %d Spaces at generation %d.\n", result.SpaceCount, result.Generation)

	return exitOK
}

// readOnly returns the connection URL with every transaction read-only by
// default, so the preflight cannot write even through a defect.
func readOnly(databaseURL string) (string, error) {
	parsed, err := url.Parse(databaseURL)
	if err != nil || !strings.HasPrefix(parsed.Scheme, "postgres") {
		return "", database.ErrInvalidURL
	}

	query := parsed.Query()
	query.Set("default_transaction_read_only", "on")
	parsed.RawQuery = query.Encode()

	return parsed.String(), nil
}

func (process cli) check(ctx context.Context) int {
	databaseURL, encryptionKey, ok := process.registryInputs("check")
	if !ok {
		return exitFailure
	}

	failed := func(err error) int {
		fmt.Fprintln(process.stderr, "The Space Registry could not be read.")
		fmt.Fprintln(process.stderr, err.Error())

		return exitFailure
	}

	target, err := readOnly(databaseURL)
	if err != nil {
		return failed(err)
	}
	pool, err := database.Open(ctx, target)
	if err != nil {
		return failed(err)
	}
	defer pool.Close()

	report, err := app.Preflight(ctx, pool, encryptionKey)
	if err != nil {
		return failed(err)
	}
	report.Write(process.stdout)
	if !report.OK() {
		fmt.Fprintln(process.stderr, "This implementation cannot read the registry in full; do not cut over.")

		return exitFailure
	}
	fmt.Fprintln(process.stdout, "ok: this implementation reads the registry in full")

	return exitOK
}
