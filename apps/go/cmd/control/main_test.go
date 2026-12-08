package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"shutter/internal/database"
	"shutter/internal/database/dbtest"
)

const (
	encryptionKey = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	importToken   = "sht_v1_0123456789abcdefghijklmnopqrstuvwxyzABCDE"
	importKey     = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"
)

const importDocument = `{
  "schemaVersion": "v1",
  "spaces": [
    {
      "policy": {
        "id": "example-private",
        "routeClass": "private",
        "qualities": [75],
        "defaultQuality": 75,
        "allowedSourceOrigins": [{ "origin": "https://sources.example.com" }],
        "resolvers": []
      },
      "apiTokens": [{ "label": "cutover", "token": "` + importToken + `" }],
      "capabilityKeys": [{ "keyId": "cutover-key", "key": "` + importKey + `" }]
    }
  ]
}`

// result is how one command line ended.
type result struct {
	code   int
	stdout string
	stderr string
}

// command runs one command line in an environment.
func command(environment map[string]string, arguments ...string) result {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), arguments, cli{
		lookup: func(name string) (string, bool) {
			value, set := environment[name]

			return value, set
		},
		stdout: &stdout,
		stderr: &stderr,
	})

	return result{code, stdout.String(), stderr.String()}
}

func (ended result) expect(t *testing.T, code int, stdout string, stderr string) {
	t.Helper()

	if ended.code != code || ended.stdout != stdout || ended.stderr != stderr {
		t.Fatalf("exit %d\nstdout %q\nstderr %q\nwant exit %d\nstdout %q\nstderr %q", ended.code, ended.stdout, ended.stderr, code, stdout, stderr)
	}
}

func document(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "spaces.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func TestACommandLineThisBinaryDoesNotUnderstandExitsWithTwo(t *testing.T) {
	cases := []struct {
		arguments []string
		problem   string
	}{
		{[]string{"sht_v1_pasted-by-mistake"}, "unknown command"},
		{[]string{"serve", "sht_v1_pasted-by-mistake"}, "serve takes no arguments"},
		{[]string{"migrate", "sht_v1_pasted-by-mistake"}, "migrate takes no arguments"},
		{[]string{"check", "sht_v1_pasted-by-mistake"}, "check takes no arguments"},
		{[]string{"predeploy", "sht_v1_pasted-by-mistake"}, "predeploy takes no arguments"},
		{[]string{"import-spaces"}, "import-spaces takes one argument, the document to import"},
		{[]string{"import-spaces", "one.json", "sht_v1_pasted-by-mistake"}, "import-spaces takes one argument, the document to import"},
	}
	for _, testCase := range cases {
		ended := command(map[string]string{}, testCase.arguments...)
		// The argument is never echoed: it may be a pasted secret.
		ended.expect(t, 2, "", "control: "+testCase.problem+"\n\n"+usage)
	}
}

func TestHelpPrintsTheCommands(t *testing.T) {
	for _, flag := range []string{"help", "-h", "--help"} {
		command(map[string]string{}, flag).expect(t, 0, usage, "")
	}
	for _, name := range []string{"serve", "migrate", "import-spaces FILE", "check", "predeploy"} {
		if !strings.Contains(usage, "  "+name) {
			t.Errorf("the usage does not list %s", name)
		}
	}
}

func TestServeIsTheDefaultCommandAndFailsOnAnUnusableEnvironment(t *testing.T) {
	for _, arguments := range [][]string{{}, {"serve"}} {
		ended := command(map[string]string{"PORT": "not-a-port", "SHUTTER_ENCRYPTION_KEY": encryptionKey}, arguments...)
		ended.expect(t, 1, "", "invalid environment variables: PORT\n")
	}

	malformed := command(map[string]string{"PORT": "3999", "SHUTTER_ENCRYPTION_KEY": "too-short-to-be-a-key"})
	malformed.expect(t, 1, "", "SHUTTER_ENCRYPTION_KEY is set but not usable: expected 32 bytes encoded as hex or base64url\n")
}

func TestRegistryCommandsNameTheConfigurationTheyLack(t *testing.T) {
	command(map[string]string{}, "migrate").expect(t, 1, "", "DATABASE_URL is required\n")
	command(map[string]string{"DATABASE_URL": ""}, "migrate").expect(t, 1, "", "DATABASE_URL is required\n")

	path := document(t, importDocument)
	const importUsage = "Usage: DATABASE_URL=... SHUTTER_ENCRYPTION_KEY=... control import-spaces <input.json>\n"
	command(map[string]string{}, "import-spaces", path).expect(t, 1, "", importUsage)
	command(map[string]string{"DATABASE_URL": "postgres://localhost/shutter"}, "import-spaces", path).expect(t, 1, "", importUsage)
	command(map[string]string{"SHUTTER_ENCRYPTION_KEY": encryptionKey}, "check").
		expect(t, 1, "", "Usage: DATABASE_URL=... SHUTTER_ENCRYPTION_KEY=... control check\n")

	// A malformed key is named by its variable and rule, not repeated.
	for _, arguments := range [][]string{{"import-spaces", path}, {"check"}} {
		ended := command(map[string]string{"DATABASE_URL": "postgres://localhost/shutter", "SHUTTER_ENCRYPTION_KEY": "too-short-to-be-a-key"}, arguments...)
		ended.expect(t, 1, "", "SHUTTER_ENCRYPTION_KEY must be 32 bytes encoded as hex or base64url\n")
	}

	// A database URL that is not one is refused without being repeated.
	for _, arguments := range [][]string{{"migrate"}, {"import-spaces", path}, {"check"}} {
		ended := command(map[string]string{"DATABASE_URL": "mysql://shutter:hunter2hunter2@db.internal/shutter", "SHUTTER_ENCRYPTION_KEY": encryptionKey}, arguments...)
		if ended.code != 1 || ended.stdout != "" || strings.Contains(ended.stderr, "hunter2hunter2") || strings.Contains(ended.stderr, "db.internal") {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", arguments, ended.code, ended.stdout, ended.stderr)
		}
	}
}

// What `migrate` prints for a database it built and for one already built.
const (
	applied = "migrate: applied 00001_baseline.sql\n"
	current = "migrate: the schema is current\n"
)

func TestMigrateImportAndCheckTakeARegistryToCutover(t *testing.T) {
	target := dbtest.NewURL(t)
	environment := map[string]string{"DATABASE_URL": target, "SHUTTER_ENCRYPTION_KEY": encryptionKey}
	path := document(t, importDocument)

	// Before the migrations there is no registry to read.
	unmigrated := command(environment, "check")
	if unmigrated.code != 1 || unmigrated.stdout != "" || !strings.HasPrefix(unmigrated.stderr, "The Space Registry could not be read.\n") {
		t.Fatalf("check before migrate: exit %d, stdout %q, stderr %q", unmigrated.code, unmigrated.stdout, unmigrated.stderr)
	}

	command(environment, "migrate").expect(t, 0, applied, "")
	// Applying them again changes nothing.
	command(environment, "migrate").expect(t, 0, current, "")

	command(environment, "check").expect(t, 0, "spaces: 0 read, 0 active, 0 with failures\n"+
		"capability keys: 0 opened\n"+
		"resolver credentials: 0 opened\n"+
		"api tokens: 0 read\n"+
		"registry generation: 0\n"+
		"failures: 0\n"+
		"ok: this implementation reads the registry in full\n", "")

	command(environment, "import-spaces", path).expect(t, 0, "Imported 1 Spaces at generation 3.\n", "")

	const healthy = "spaces: 1 read, 1 active, 0 with failures\n" +
		"capability keys: 1 opened\n" +
		"resolver credentials: 0 opened\n" +
		"api tokens: 1 read\n" +
		"registry generation: 3\n" +
		"failures: 0\n" +
		"ok: this implementation reads the registry in full\n"
	command(environment, "check").expect(t, 0, healthy, "")
	// The check wrote nothing: a second one reads the same registry.
	command(environment, "check").expect(t, 0, healthy, "")

	// An import into a registry that already holds the Space is refused whole.
	again := command(environment, "import-spaces", path)
	if again.code != 1 || again.stdout != "" || !strings.HasPrefix(again.stderr, "Space Registry import failed.\n") {
		t.Fatalf("second import: exit %d, stdout %q, stderr %q", again.code, again.stdout, again.stderr)
	}
	if strings.Contains(again.stderr, importToken) || strings.Contains(again.stderr, importKey) {
		t.Errorf("the import failure repeats a secret: %q", again.stderr)
	}

	// Under another encryption key the stored Capability Key does not open.
	other := map[string]string{"DATABASE_URL": target, "SHUTTER_ENCRYPTION_KEY": strings.Repeat("b", 64)}
	command(other, "check").expect(t, 1, "spaces: 1 read, 1 active, 1 with failures\n"+
		"capability keys: 0 opened\n"+
		"resolver credentials: 0 opened\n"+
		"api tokens: 1 read\n"+
		"registry generation: 3\n"+
		"failures: 1\n"+
		"failure: space example-private: 1 Capability Keys could not be opened\n",
		"This implementation cannot read the registry in full; do not cut over.\n")

	// A stored policy this implementation refuses is named by its Space.
	ctx := context.Background()
	pool, err := database.Open(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `update space_source_origins set origin = 'ftp://not-allowed.example'`); err != nil {
		t.Fatal(err)
	}

	broken := command(environment, "check")
	if broken.code != 1 || broken.stderr != "This implementation cannot read the registry in full; do not cut over.\n" {
		t.Fatalf("check on a broken registry: exit %d, stderr %q", broken.code, broken.stderr)
	}
	for _, line := range []string{
		"spaces: 1 read, 0 active, 1 with failures\n",
		"failure: space example-private: the stored policy is not valid here: ",
		"failure: the Edge snapshot could not be built\n",
	} {
		if !strings.Contains(broken.stdout, line) {
			t.Errorf("the report lacks %q:\n%s", line, broken.stdout)
		}
	}
	if strings.Contains(broken.stdout, "ok:") || strings.Contains(broken.stdout, "not-allowed.example") {
		t.Errorf("report:\n%s", broken.stdout)
	}
}

func TestPredeployMigratesThenRefusesARegistryItCannotRead(t *testing.T) {
	target := dbtest.NewURL(t)
	environment := map[string]string{"DATABASE_URL": target, "SHUTTER_ENCRYPTION_KEY": encryptionKey}

	command(map[string]string{}, "predeploy").expect(t, 1, "", "DATABASE_URL is required\n")

	// A release with no encryption key does not read the registry: the first
	// deploy of a new environment migrates and has nothing to check.
	command(map[string]string{"DATABASE_URL": target}, "predeploy").
		expect(t, 0, applied+"check skipped: SHUTTER_ENCRYPTION_KEY is not set, so this release does not read the registry\n", "")
	// A key that is not one fails the deploy instead of skipping the check.
	command(map[string]string{"DATABASE_URL": target, "SHUTTER_ENCRYPTION_KEY": "too-short-to-be-a-key"}, "predeploy").
		expect(t, 1, current, "SHUTTER_ENCRYPTION_KEY must be 32 bytes encoded as hex or base64url\n")

	// With the key it checks what it migrated: the empty registry reads in full.
	const empty = "spaces: 0 read, 0 active, 0 with failures\n" +
		"capability keys: 0 opened\n" +
		"resolver credentials: 0 opened\n" +
		"api tokens: 0 read\n" +
		"registry generation: 0\n" +
		"failures: 0\n" +
		"ok: this implementation reads the registry in full\n"
	command(environment, "predeploy").expect(t, 0, current+empty, "")
	// It is what every later deploy runs too.
	command(environment, "predeploy").expect(t, 0, current+empty, "")

	command(environment, "import-spaces", document(t, importDocument)).expect(t, 0, "Imported 1 Spaces at generation 3.\n", "")

	// Under another encryption key the deploy must not go ahead.
	other := map[string]string{"DATABASE_URL": target, "SHUTTER_ENCRYPTION_KEY": strings.Repeat("b", 64)}
	refused := command(other, "predeploy")
	if refused.code != 1 || refused.stderr != "This implementation cannot read the registry in full; do not cut over.\n" {
		t.Fatalf("predeploy under another key: exit %d, stderr %q", refused.code, refused.stderr)
	}
	if !strings.HasPrefix(refused.stdout, current) || !strings.Contains(refused.stdout, "failure: space example-private: 1 Capability Keys could not be opened\n") {
		t.Errorf("report:\n%s", refused.stdout)
	}
}

func TestImportSpacesReportsWhyADocumentWasRefused(t *testing.T) {
	target := dbtest.NewURL(t)
	environment := map[string]string{"DATABASE_URL": target, "SHUTTER_ENCRYPTION_KEY": encryptionKey}
	command(environment, "migrate").expect(t, 0, applied, "")

	missing := filepath.Join(t.TempDir(), "absent.json")
	command(environment, "import-spaces", missing).expect(t, 1, "", "Space Registry import failed.\nthe document could not be opened\n")

	refused := command(environment, "import-spaces", document(t, `{"schemaVersion": "v2", "spaces": []}`))
	refused.expect(t, 1, "", "Space Registry import failed.\nregistry import is not v1\n")

	// A document with a key that is not a key is refused by field, and the
	// material it carried is not repeated.
	malformed := strings.Replace(importDocument, importKey, "bm90LWEta2V5", 1)
	unusable := command(environment, "import-spaces", document(t, malformed))
	unusable.expect(t, 1, "", "Space Registry import failed.\ncapabilityKeys[] is invalid\n")

	// Nothing was written by a refused import.
	command(environment, "check").expect(t, 0, "spaces: 0 read, 0 active, 0 with failures\n"+
		"capability keys: 0 opened\n"+
		"resolver credentials: 0 opened\n"+
		"api tokens: 0 read\n"+
		"registry generation: 0\n"+
		"failures: 0\n"+
		"ok: this implementation reads the registry in full\n", "")
}

func TestTheCheckConnectsReadOnly(t *testing.T) {
	target := dbtest.NewURL(t)
	if _, err := readOnly("mysql://db.internal/shutter"); err == nil {
		t.Error("a URL for another database was accepted")
	}

	guarded, err := readOnly(target)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	pool, err := database.Open(ctx, guarded)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	var setting string
	if err := pool.QueryRow(ctx, `show default_transaction_read_only`).Scan(&setting); err != nil || setting != "on" {
		t.Fatalf("default_transaction_read_only is %q (%v)", setting, err)
	}
	if _, err := pool.Exec(ctx, `create table written_by_the_check (id int)`); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Errorf("a write through the check's connection: %v", err)
	}
	// The session keeps the pool's other settings.
	if err := pool.QueryRow(ctx, `show statement_timeout`).Scan(&setting); err != nil || setting != "10s" {
		t.Errorf("statement_timeout is %q (%v)", setting, err)
	}
}
