package cli

import (
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gorbital.dev/cli/internal/recipes"
)

// newMainApp copies examples/shelfie without the shelves and clubbooks
// modules, which orb gen module generates, and makes the copy the working
// directory. With
// buildable, the copy's replace directives point at this repository, so it
// builds.
func newMainApp(t *testing.T, buildable bool) string {
	t.Helper()
	shelfie := filepath.Join(repoRoot(t), "examples", "shelfie")
	dir := filepath.Join(t.TempDir(), "shelfie")
	err := filepath.WalkDir(shelfie, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(shelfie, path)
		switch {
		case d.IsDir() && (rel == filepath.Join("internal", "modules", "shelves") || rel == filepath.Join("internal", "modules", "clubbooks") ||
			d.Name() == ".orb" || d.Name() == "bin"):
			return filepath.SkipDir
		case d.IsDir():
			return os.MkdirAll(filepath.Join(dir, rel), 0o755)
		case strings.HasSuffix(rel, "_shelves.sql") || strings.HasSuffix(rel, "_club_books.sql") || d.Name() == ".env":
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, rel), data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	app := appInfo{dir: dir, module: "example.com/shelfie"}
	modules, err := findModules(app)
	if err != nil {
		t.Fatal(err)
	}
	list, err := renderModules(modules)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, filepath.FromSlash(modulesGenPath)), string(list))
	if buildable {
		// absoluteReplaces resolves each directive against the application's
		// own directory, so this doesn't care how deep examples/shelfie is.
		goMod := readFile(t, filepath.Join(dir, "go.mod"))
		writeFile(t, filepath.Join(dir, "go.mod"), absoluteReplaces(t, goMod, shelfie))
	}
	t.Chdir(dir)
	return dir
}

// newestMigration is the version of the newest migration already in dir.
func newestMigration(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "db", "migrations"))
	if err != nil {
		t.Fatal(err)
	}
	newest := ""
	for _, e := range entries {
		if v, _, ok := strings.Cut(e.Name(), "_"); ok && v > newest {
			newest = v
		}
	}
	return newest
}

// generatedMigration is the path of the migration orb wrote for suffix, and
// the check that it runs after everything the app already had. The version
// comes from the clock, so the test reads the name that was written instead
// of predicting it: a second ticking over between orb's read of the clock
// and the test's would otherwise fail a correct run.
func generatedMigration(t *testing.T, dir, newest, suffix string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "db", "migrations", "*"+suffix))
	if err != nil || len(matches) != 1 {
		t.Fatalf("db/migrations/*%s = %v, %v, want one file", suffix, matches, err)
	}
	name := filepath.Base(matches[0])
	if v, _, _ := strings.Cut(name, "_"); v <= newest {
		t.Errorf("migration = %s, want a version after the app's newest (%s)", name, newest)
	}
	return "db/migrations/" + name
}

// shelvesArgs is the command that generated Shelfie's shelves module.
var shelvesArgs = []string{"gen", "module", "Shelf", "name:string:unique", "description:text", "visibility:enum(private,shared)", "--plural", "Shelves"}

// clubBooksArgs is the command that generated Shelfie's clubbooks module,
// owned by organisations (chapter 8).
var clubBooksArgs = []string{"gen", "module", "ClubBook", "title:string:unique", "author:string?", "status:enum(proposed,reading,finished)", "note:text", "--org"}

func TestGenModule(t *testing.T) {
	dir := newMainApp(t, false)
	shelfie := filepath.Join(repoRoot(t), "examples", "shelfie")

	code, out, errOut := runOrb(t, append(shelvesArgs, "--dry-run", "--json")...)
	var res genModuleResult
	if code != 0 || json.Unmarshal([]byte(out), &res) != nil || !res.DryRun || res.Module != "shelves" || res.Route != "/v1/shelves" ||
		!slices.Equal(res.Permissions, []string{"shelves.shelf.read", "shelves.shelf.write"}) || len(res.Files) != 28 {
		t.Fatalf("orb gen module --dry-run --json = %d %s %s", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "internal", "modules", "shelves")); err == nil {
		t.Fatal("--dry-run wrote the module")
	}

	newest := newestMigration(t, dir)
	code, out, errOut = runOrb(t, append(shelvesArgs, "--allow-dirty")...)
	if code != 0 || !strings.Contains(out, "✓ Created module shelves") || !strings.Contains(out, "modify internal/modules/modules.gen.go") {
		t.Fatalf("orb gen module = %d %s %s", code, out, errOut)
	}
	// The files are Shelfie's (TestModuleMatchesShelfie keeps the templates
	// and Shelfie equal), and the module list names the module. The
	// migration follows the app's newest one, 20260920000004_phone_sign_in.sql;
	// Shelfie's shelves migration was generated before that one existed.
	if !strings.Contains(readFile(t, filepath.Join(dir, filepath.FromSlash(modulesGenPath))), "shelves.Module(),") {
		t.Error("modules.gen.go doesn't list shelves")
	}
	migration := generatedMigration(t, dir, newest, "_shelves.sql")
	for _, f := range res.Files {
		if f == modulesGenPath || f == manifestPath {
			continue // Shelfie's lists clubbooks too, and records their scopes
		}
		written, golden := f, f
		if strings.HasSuffix(f, "_shelves.sql") {
			written = migration
			golden = "db/migrations/20260920000002_shelves.sql"
		}
		if got, want := readFile(t, filepath.Join(dir, filepath.FromSlash(written))), readFile(t, filepath.Join(shelfie, filepath.FromSlash(golden))); got != want {
			t.Errorf("%s differs from Shelfie's", written)
		}
	}

	// Never overwritten: a second run is refused, and the dry run says so.
	for _, args := range [][]string{append(shelvesArgs, "--allow-dirty"), append(shelvesArgs, "--dry-run")} {
		if code, _, errOut := runOrb(t, args...); code != 1 || !strings.Contains(errOut, "internal/modules/shelves already exists") {
			t.Errorf("orb gen module again = %d %q", code, errOut)
		}
	}
}

// TestGenModulePublicSaysWhoWrites checks what orb gen module --scope
// public tells the developer: no role holds the write permission, and how
// to grant it. A public record has no owner, so the user role every
// account holds must not hold it (ADR-0091 §4). In an app without sign-in
// there are no roles to grant and no grant-role command, so it says the
// app decides who may write.
func TestGenModulePublicSaysWhoWrites(t *testing.T) {
	for _, tt := range []struct {
		name           string
		auth           string // gorbital.yaml's auth line; empty adds none
		want, unwanted []string
	}{
		{"with sign-in", "", []string{
			"catalogues.catalogue.write (writes only; reads need none), held by no role yet",
			"name a role of your own, such as\n               editor, in Roles in internal/modules/catalogues/module.go",
			"go run ./cmd/api grant-role <email> editor", "never user", "platform_admin needs a second factor", "API keys never get its permissions",
		}, nil},
		{"without sign-in", "none", []string{
			"catalogues.catalogue.write (writes only; reads need none), held by no role yet",
			"the app serves no sign-in, so writes answer 401", "gorbital.WithAuth", "puts an actor holding the permission",
		}, []string{"grant-role", "platform_admin", "editor", "guard of its own"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := newMainApp(t, false)
			if tt.auth != "" {
				manifest := filepath.Join(dir, "gorbital.yaml")
				writeFile(t, manifest, readFile(t, manifest)+"auth: "+tt.auth+"\n")
			}
			code, out, errOut := runOrb(t, "gen", "module", "Catalogue", "name:string", "--scope", "public", "--allow-dirty", "--no-input")
			if code != 0 {
				t.Fatalf("orb gen module --scope public = %d %s %s", code, out, errOut)
			}
			for _, want := range tt.want {
				if !strings.Contains(out, want) {
					t.Errorf("the summary doesn't say %q:\n%s", want, out)
				}
			}
			for _, unwanted := range tt.unwanted {
				if strings.Contains(out, unwanted) {
					t.Errorf("the summary says %q in an app without sign-in:\n%s", unwanted, out)
				}
			}
			module := readFile(t, filepath.Join(dir, "internal", "modules", "catalogues", "module.go"))
			if !strings.Contains(module, `{Name: usecase.PermWrite, Description: "Create, change and delete catalogues", Roles: nil},`) {
				t.Errorf("the write permission is held by a role:\n%s", module)
			}
		})
	}
}

func TestGenModuleOrg(t *testing.T) {
	dir := newMainApp(t, false)
	shelfie := filepath.Join(repoRoot(t), "examples", "shelfie")

	code, out, errOut := runOrb(t, append(clubBooksArgs, "--dry-run", "--json")...)
	var res genModuleResult
	if code != 0 || json.Unmarshal([]byte(out), &res) != nil || res.Scope != recipes.ScopeTenant || res.Route != "/v1/orgs/{orgId}/club-books" || res.RowLevelSecurity ||
		!slices.Equal(res.Permissions, []string{"clubbooks.club_book.read", "clubbooks.club_book.write"}) || len(res.Files) != 28 {
		t.Fatalf("orb gen module --org --dry-run --json = %d %s %s", code, out, errOut)
	}

	// Shelfie's main.go adds orgshttp, so the next steps don't ask for it.
	newest := newestMigration(t, dir)
	code, out, errOut = runOrb(t, append(clubBooksArgs, "--allow-dirty")...)
	if code != 0 || !strings.Contains(out, "for an organisation's club books (guard.OrgMember)") || !strings.Contains(out, "GET /v1/orgs") ||
		!strings.Contains(out, "Every organisation role (owner, admin and member)") || strings.Contains(out, "orgshttp.Module(auth)") {
		t.Fatalf("orb gen module --org = %d %s %s", code, out, errOut)
	}
	// The files are Shelfie's clubbooks module, which TestModuleMatchesShelfie
	// keeps equal to the templates.
	migration := generatedMigration(t, dir, newest, "_club_books.sql")
	for _, f := range res.Files {
		if f == modulesGenPath || f == manifestPath {
			continue
		}
		written, golden := f, f
		if strings.HasSuffix(f, "_club_books.sql") {
			written = migration
			golden = "db/migrations/20260920000005_club_books.sql" // Shelfie's, generated when its history was shorter
		}
		if got, want := readFile(t, filepath.Join(dir, filepath.FromSlash(written))), readFile(t, filepath.Join(shelfie, filepath.FromSlash(golden))); got != want {
			t.Errorf("%s differs from Shelfie's", written)
		}
	}
}

// TestGenModuleOrgWiring checks what orb gen module --org says and writes
// around the module: the organisations module as a next step when main.go
// lacks it, never an edit to main.go, and the row-level security policy in
// apps that have row-level security.
func TestGenModuleOrgWiring(t *testing.T) {
	dir := newMainApp(t, false)
	mainGo := filepath.Join(dir, "cmd", "api", "main.go")
	var kept []string
	for line := range strings.Lines(readFile(t, mainGo)) {
		if !strings.Contains(line, "orgshttp") {
			kept = append(kept, line)
		}
	}
	withoutOrgs := strings.Join(kept, "")
	writeFile(t, mainGo, withoutOrgs)

	newest := newestMigration(t, dir)
	code, out, errOut := runOrb(t, "gen", "module", "Project", "name:string", "--org", "--allow-dirty")
	if code != 0 || !strings.Contains(out, "1. Add the organisations module") || !strings.Contains(out, "gorbital.WithModules(orgshttp.Module(auth))") ||
		!strings.Contains(out, "passed to gorbital.WithAuth") {
		t.Fatalf("orb gen module --org without orgshttp in main.go = %d %s %s", code, out, errOut)
	}
	if readFile(t, mainGo) != withoutOrgs {
		t.Error("orb gen module --org changed main.go")
	}
	migration := readFile(t, filepath.Join(dir, filepath.FromSlash(generatedMigration(t, dir, newest, "_projects.sql"))))
	if !strings.Contains(migration, "org_id     text        NOT NULL,") || !strings.Contains(migration, "REFERENCES orgs (id) ON DELETE CASCADE") ||
		strings.Contains(migration, "ROW LEVEL SECURITY") {
		t.Errorf("migration without row-level security:\n%s", migration)
	}

	// With the app's row-level security migration, or rls: true in
	// gorbital.yaml, the migration carries the policy.
	writeFile(t, filepath.Join(dir, "db", "migrations", "20260920000006_row_level_security.sql"), "-- +goose Up\nSELECT 1;\n")
	code, out, errOut = runOrb(t, "gen", "module", "Invoice", "number:string:unique", "--org", "--allow-dirty", "--json")
	var res genModuleResult
	if code != 0 || json.Unmarshal([]byte(out), &res) != nil || !res.RowLevelSecurity {
		t.Fatalf("orb gen module --org with row-level security = %d %s %s", code, out, errOut)
	}
	if got := readFile(t, filepath.Join(dir, filepath.FromSlash(res.Migration))); !strings.Contains(got, "ALTER TABLE invoices FORCE ROW LEVEL SECURITY;") ||
		!strings.Contains(got, "CREATE POLICY org_isolation ON invoices") {
		t.Errorf("migration with row-level security:\n%s", got)
	}
	if err := os.Remove(filepath.Join(dir, "db", "migrations", "20260920000006_row_level_security.sql")); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := runOrb(t, "gen", "module", "Invoice", "number:string", "--org", "--dry-run", "--json"); code != 1 {
		t.Errorf("a second invoices module = %d %s, want refused", code, out)
	}
	writeFile(t, filepath.Join(dir, "gorbital.yaml"), readFile(t, filepath.Join(dir, "gorbital.yaml"))+"rls: true\n")
	code, out, errOut = runOrb(t, "gen", "module", "Receipt", "number:string", "--org", "--dry-run", "--json")
	res = genModuleResult{}
	if code != 0 || json.Unmarshal([]byte(out), &res) != nil || !res.RowLevelSecurity {
		t.Errorf("orb gen module --org with rls: true in gorbital.yaml = %d %s %s", code, out, errOut)
	}
	// Row-level security is for organisations' rows only.
	code, out, errOut = runOrb(t, "gen", "module", "Receipt", "number:string", "--dry-run", "--json")
	res = genModuleResult{}
	if code != 0 || json.Unmarshal([]byte(out), &res) != nil || res.RowLevelSecurity || res.Scope != "user" {
		t.Errorf("orb gen module (user) with rls: true = %d %s %s", code, out, errOut)
	}
}

func TestGenModuleArchitectureTestAndOptional(t *testing.T) {
	dir := newMainApp(t, false)
	if err := os.Remove(filepath.Join(dir, "internal", "modules", "architecture_test.go")); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := runOrb(t, "gen", "module", "Friend", "name:string", "nickname:string?", "--allow-dirty", "--json")
	var res genModuleResult
	if code != 0 || json.Unmarshal([]byte(out), &res) != nil || !slices.Contains(res.Files, "internal/modules/architecture_test.go") {
		t.Fatalf("orb gen module in an app without the architecture test = %d %s %s", code, out, errOut)
	}
	if got := readFile(t, filepath.Join(dir, "db", "migrations", filepath.Base(res.Migration))); !strings.Contains(got, "nickname   text        NOT NULL DEFAULT '' CHECK (char_length(nickname) <= 100)") {
		t.Errorf("optional string column in:\n%s", got)
	}
}

func TestGenModuleErrors(t *testing.T) {
	newMainApp(t, false)
	for _, tt := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"Shelf"}, 2, "missing fields"},
		{[]string{}, 2, "missing record name"},
		{[]string{"Shelf", "name:strin"}, 2, "type must be string, text or enum"},
		{[]string{"Shelf", "nickname:string?"}, 2, "required string field"},
		{[]string{"Page", "name:string"}, 2, "would clash"},
		{[]string{"Book", "title:string"}, 1, "internal/modules/books already exists"},
	} {
		code, _, errOut := runOrb(t, append([]string{"gen", "module", "--no-input", "--allow-dirty"}, tt.args...)...)
		if code != tt.code || !strings.Contains(errOut, tt.want) {
			t.Errorf("orb gen module %q = %d %q, want %d containing %q", tt.args, code, errOut, tt.code, tt.want)
		}
	}
	// orb gen resource --scope org is orb gen module --scope tenant: org is
	// the old name of the scope, and reported under the new one.
	code, out, errOut := runOrb(t, "gen", "resource", "Shelf", "name:string", "--scope", "org", "--dry-run", "--json")
	var res genModuleResult
	if code != 0 || json.Unmarshal([]byte(out), &res) != nil || res.Scope != recipes.ScopeTenant || res.Route != "/v1/orgs/{orgId}/shelfs" {
		t.Errorf("orb gen resource --scope org = %d %s %s", code, out, errOut)
	}

	// A v0.1 app gets orb gen resource.
	newResourceApp(t)
	if code, _, errOut := runOrb(t, "gen", "module", "Shelf", "name:string"); code != 1 || !strings.Contains(errOut, "use orb gen resource") {
		t.Errorf("orb gen module in a v0.1 app = %d %q", code, errOut)
	}
	// An app that is neither.
	t.Chdir(t.TempDir())
	writeFile(t, "go.mod", "module example.com/plain\n")
	if code, _, errOut := runOrb(t, "gen", "module", "Shelf", "name:string"); code != 1 || !strings.Contains(errOut, "isn't an app on gorbital.Main") {
		t.Errorf("orb gen module in a plain module = %d %q", code, errOut)
	}
}

func TestGenResourceIsGenModuleOnMain(t *testing.T) {
	dir := newMainApp(t, false)
	code, out, errOut := runOrb(t, "gen", "resource", "Note", "title:string", "body:text", "--allow-dirty", "--json")
	var res genModuleResult
	if code != 0 || json.Unmarshal([]byte(out), &res) != nil || res.Module != "notes" || len(res.Permissions) != 2 ||
		!strings.Contains(errOut, "runs orb gen module") {
		t.Fatalf("orb gen resource on gorbital.Main = %d %s %s", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "internal", "modules", "notes", "delivery", "routes.go")); err != nil {
		t.Errorf("no layered module: %v", err)
	}
	if !strings.Contains(readFile(t, filepath.Join(dir, filepath.FromSlash(modulesGenPath))), "notes.Module(),") {
		t.Error("modules.gen.go doesn't list notes")
	}
}

// TestGeneratedCodePasses generates modules of every shape, middleware and a
// guard into a copy of Shelfie, then vets and lints the app and runs every
// test, the generated ones included, on PostgreSQL.
func TestGeneratedCodePasses(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and tests a copy of Shelfie")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not installed")
	}
	dir := newMainApp(t, true)
	for _, args := range [][]string{
		shelvesArgs,
		clubBooksArgs,
		{"gen", "module", "Customer", "email:string:unique", "full_name:string", "nickname:string?", "account_code:string:unique", "notes:text", "tier:enum(free,pro,enterprise)", "region:enum(eu,us)"},
		{"gen", "module", "Note", "title:string", "body:text"},
		// The scopes without an ownership column (ADR-0091). The custom
		// module's own tests are red until its policy is written, so this
		// one gets a policy before the suite runs.
		{"gen", "module", "Catalogue", "name:string:unique", "blurb:text", "state:enum(draft,live)", "--scope", "public"},
		// The same scope as generated in an app without sign-in (orb new
		// --auth none): its test has no account to sign up, so it is
		// generated here with auth: none and built and run with the rest.
		{"no-sign-in", "gen", "module", "Leaflet", "title:string:unique", "--scope", "public"},
		{"gen", "module", "Ticket", "subject:string:unique", "body:text", "state:enum(open,closed)", "--scope", "custom"},
		{"policy"},
		{"gen", "middleware", "RequireClientVersion", "--module", "customers"},
		{"gen", "middleware", "ActiveSubscription", "--module", "customers", "--guard"},
		{"gen", "middleware", "TenantHeader", "--global"},
		{"gen", "module", "Project", "name:string", "code:string:unique", "summary:string?", "stage:enum(draft,live)", "--org"},
		// Row-level security from here on: the app's migration covers the
		// organisation tables so far, and the next module's migration carries
		// the policy.
		{"rls"},
		{"gen", "module", "Invoice", "number:string:unique", "notes:text", "--org"},
	} {
		switch args[0] {
		case "rls":
			addRowLevelSecurity(t, dir)
			continue
		case "policy":
			writeTicketPolicy(t, dir)
			writeTicketStateTest(t, dir)
			continue
		case "no-sign-in":
			manifest := filepath.Join(dir, "gorbital.yaml")
			before := readFile(t, manifest)
			writeFile(t, manifest, before+"auth: none\n")
			code, out, errOut := runOrb(t, append(args[1:], "--allow-dirty", "--no-input")...)
			// Take back only the auth line, keeping what orb gen module
			// recorded (leaflets: public under modules).
			after := readFile(t, manifest)
			if !strings.Contains(after, "auth: none\n") {
				t.Fatalf("gorbital.yaml lost its auth line:\n%s", after)
			}
			writeFile(t, manifest, strings.Replace(after, "auth: none\n", "", 1))
			if code != 0 {
				t.Fatalf("orb %s with auth: none = %d\n%s%s", strings.Join(args[1:], " "), code, out, errOut)
			}
			if m := readFile(t, manifest); !strings.Contains(m, "leaflets: public") || strings.Contains(m, "auth: none") {
				t.Fatalf("gorbital.yaml after the step:\n%s", m)
			}
			test := readFile(t, filepath.Join(dir, "internal", "modules", "leaflets", "leaflets_test.go"))
			if strings.Contains(test, "authhttp") || !strings.Contains(test, `gorbital.Grants("user"`) {
				t.Fatalf("the leaflets test isn't the variant without sign-in:\n%s", test)
			}
			continue
		}
		if code, out, errOut := runOrb(t, append(args, "--allow-dirty", "--no-input")...); code != 0 {
			t.Fatalf("orb %s = %d\n%s%s", strings.Join(args, " "), code, out, errOut)
		}
	}
	if invoices, _ := filepath.Glob(filepath.Join(dir, "db", "migrations", "*_invoices.sql")); len(invoices) != 1 ||
		!strings.Contains(readFile(t, invoices[0]), "CREATE POLICY org_isolation ON invoices") {
		t.Errorf("the invoices migration %v has no row-level security policy", invoices)
	}
	run := func(name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	if unformatted := run("gofmt", "-l", "."); unformatted != "" {
		t.Errorf("gofmt -l:\n%s", unformatted)
	}
	run("go", "vet", "./...")
	run("go", "run", "./cmd/api", "openapi", "--dir", "api")
	if lint, err := exec.LookPath("golangci-lint"); err == nil {
		run(lint, "run", "--config", filepath.Join(repoRoot(t), ".golangci.yml"), "./...")
	} else {
		t.Log("golangci-lint isn't installed: generated code not linted")
	}
	if os.Getenv("GORBITAL_TEST_DATABASE_URL") == "" {
		t.Skip("vetted the generated code; set GORBITAL_TEST_DATABASE_URL to run its tests")
	}
	run("go", "test", "-count=1", "./...")
}

// writeTicketPolicy writes the access rule a --scope custom module is
// generated without: the developer's job, done here so the generated
// module's own tests can run. Every ticket is its creator's, which is a
// rule gorbital could have guessed and therefore didn't.
func writeTicketPolicy(t *testing.T, dir string) {
	t.Helper()
	path := filepath.Join(dir, "internal", "modules", "tickets", "policy.go")
	src := readFile(t, path)
	src = strings.ReplaceAll(src, `"gorbital.dev/gorbital"`, `"gorbital.dev/actor"`)
	for method, body := range map[string]string{"CanRead": ownerCheck, "CanWrite": openOwnerCheck} {
		decl := "func (p Policy) " + method + "(ctx context.Context, ticket domain.Ticket) error {\n"
		src = strings.Replace(src, decl+"\treturn gorbital.ErrNotImplemented", decl+body, 1)
	}
	filter := "func (p Policy) Filter(ctx context.Context, q *repository.Query) error {\n"
	src = strings.Replace(src, filter+"\treturn gorbital.ErrNotImplemented", filter+ownerFilter, 1)
	if strings.Contains(src, "return gorbital.ErrNotImplemented") {
		t.Fatalf("the generated policy.go didn't have the stubs this test replaces:\n%s", src)
	}
	writeFile(t, path, src)
}

// The bodies writeTicketPolicy puts in place of the stubs. CanWrite also
// depends on the ticket's state, as real rules do ("until it is
// delivered"): a closed ticket is final, so nobody changes it, deletes it
// or closes one, and the refusal is domain.ErrInvalidTicket, which
// policy.go documents for "you may change it, but not into this".
// writeTicketStateTest checks the use cases against that.
const (
	ownerCheck = "\tif a, ok := actor.From(ctx); !ok || a.ID != ticket.CreatedBy {\n" +
		"\t\treturn domain.ErrTicketNotFound\n\t}\n\treturn nil"
	openOwnerCheck = "\tif a, ok := actor.From(ctx); !ok || a.ID != ticket.CreatedBy {\n" +
		"\t\treturn domain.ErrTicketNotFound\n\t}\n" +
		"\tif ticket.State == domain.StateClosed {\n\t\treturn domain.ErrInvalidTicket\n\t}\n\treturn nil"
	ownerFilter = "\ta, ok := actor.From(ctx)\n\tif !ok {\n\t\treturn domain.ErrUnauthenticated\n\t}\n" +
		"\tq.And(\"created_by = ?\", a.ID)\n\treturn nil"
)

// writeTicketStateTest adds the tests a developer writes once the ticket
// policy depends on state, which a generated module can't write for
// itself. They hold the use cases to what the policy is told: an update is
// asked about the ticket it would store, so it can't close one, and a
// delete is asked about the row it has locked, so nothing can change the
// ticket between the policy's answer and the delete. Each fails against a
// use case that asks about the wrong ticket or doesn't hold the row.
func writeTicketStateTest(t *testing.T, dir string) {
	t.Helper()
	module := ""
	for line := range strings.Lines(readFile(t, filepath.Join(dir, "go.mod"))) {
		if rest, ok := strings.CutPrefix(line, "module "); ok {
			module = strings.TrimSpace(rest)
			break
		}
	}
	if module == "" {
		t.Fatal("the app's go.mod has no module line")
	}
	writeFile(t, filepath.Join(dir, "internal", "modules", "tickets", "state_test.go"),
		strings.ReplaceAll(ticketStateTest, "example.com/app", module))
}

// ticketStateTest is writeTicketStateTest's file, for the app whose module
// path is example.com/app. It reuses newApp, apiTicket and collection from
// the module's generated tests.
const ticketStateTest = `package tickets_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"gorbital.dev/actor"
	"gorbital.dev/gorbital/gorbitaltest"

	"example.com/app/internal/modules/tickets"
	"example.com/app/internal/modules/tickets/domain"
	"example.com/app/internal/modules/tickets/repository"
	"example.com/app/internal/modules/tickets/usecase"
)

// TestUpdateCantCloseATicket checks that an update asks the policy about
// the ticket it would store, and not only the one it found: the policy
// refuses a closed ticket with domain.ErrInvalidTicket, as policy.go
// documents for "you may change it, but not into this", so an owner may
// change an open one but not close it, as they couldn't create one closed.
func TestUpdateCantCloseATicket(t *testing.T) {
	app := newApp(t)
	ada := app.As(gorbitaltest.User("usr_ada", usecase.PermRead, usecase.PermWrite))
	ada.Post(collection, map[string]any{"subject": "Born closed", "state": "closed"}).AssertProblem(t, http.StatusUnprocessableEntity, "validation_failed")

	var ticket apiTicket
	ada.Post(collection, map[string]any{"subject": "Website"}).JSON(t, &ticket)
	item := collection + "/" + ticket.ID
	ada.Patch(item, map[string]any{"version": 1, "state": "closed"}).AssertProblem(t, http.StatusUnprocessableEntity, "validation_failed")
	ada.Patch(item, map[string]any{"version": 1, "subject": "Closed in passing", "state": "closed"}).AssertProblem(t, http.StatusUnprocessableEntity, "validation_failed")

	var after apiTicket
	ada.Get(item).JSON(t, &after)
	if after != ticket {
		t.Errorf("after the refused updates the ticket is %+v, want it unchanged: %+v", after, ticket)
	}
	ada.Patch(item, map[string]any{"version": 1, "subject": "Renamed"}).AssertStatus(t, http.StatusOK)
}

// TestWritesDecideOnTheLockedRow checks that update and delete ask the
// policy about a row nothing else can change until they are done: while
// the policy decides, another transaction tries to lock the ticket, and
// must find it locked. Otherwise it could close the ticket between the
// policy's answer and the write, and the write would go ahead on a ticket
// the policy refuses.
func TestWritesDecideOnTheLockedRow(t *testing.T) {
	app := newApp(t)
	ada := app.As(gorbitaltest.User("usr_ada", usecase.PermRead, usecase.PermWrite))
	deps := app.App().Deps()
	probe := &lockProbe{db: deps.DB}
	svc := usecase.NewService(repository.NewStore(deps.DB, probe), probe, deps.Audit, deps.Logger)
	ctx := actor.With(context.Background(), actor.Actor{Kind: actor.KindUser, ID: "usr_ada", Permissions: []string{usecase.PermRead, usecase.PermWrite}})

	for name, write := range map[string]func(id string) error{
		"update": func(id string) error {
			subject := "Renamed"
			_, err := svc.UpdateTicket(ctx, id, usecase.UpdateTicketInput{Version: 1, Changes: domain.Changes{Subject: &subject}})
			return err
		},
		"delete": func(id string) error { return svc.DeleteTicket(ctx, id) },
	} {
		t.Run(name, func(t *testing.T) {
			var ticket apiTicket
			ada.Post(collection, map[string]any{"subject": "Locked for " + name}).JSON(t, &ticket)
			probe.asked, probe.unlocked, probe.err = 0, 0, nil
			if err := write(ticket.ID); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if probe.asked == 0 {
				t.Fatalf("%s didn't ask the policy", name)
			}
			if probe.unlocked > 0 {
				t.Errorf("another transaction could lock the ticket while the policy decided whether it may %s it: the use case doesn't hold the row it asks about", name)
			}
			if probe.err != nil {
				t.Errorf("lock the ticket: %v, want lock_not_available (55P03)", probe.err)
			}
		})
	}
}

// TestPolicyErrorsReachTheCaller checks that every error policy.go may
// return reaches the caller as itself: a policy that finds nobody signed in
// is a 401 on every operation, not a 500 on all but create.
func TestPolicyErrorsReachTheCaller(t *testing.T) {
	app := newApp(t)
	ada := app.As(gorbitaltest.User("usr_ada", usecase.PermRead, usecase.PermWrite))
	var ticket apiTicket
	ada.Post(collection, map[string]any{"subject": "Website"}).JSON(t, &ticket)
	deps := app.App().Deps()
	for _, refusal := range []error{domain.ErrUnauthenticated, domain.ErrTicketNotFound, domain.ErrInvalidTicket} {
		policy := refuse{err: refusal}
		svc := usecase.NewService(repository.NewStore(deps.DB, tickets.Policy{}), policy, deps.Audit, deps.Logger)
		ctx := actor.With(context.Background(), actor.Actor{Kind: actor.KindUser, ID: "usr_ada"})
		subject := "Renamed"
		for op, err := range map[string]error{
			"create": func() error { _, err := svc.CreateTicket(ctx, domain.TicketFields{Subject: "New"}); return err }(),
			"get":    func() error { _, err := svc.GetTicket(ctx, ticket.ID); return err }(),
			"update": func() error {
				_, err := svc.UpdateTicket(ctx, ticket.ID, usecase.UpdateTicketInput{Version: 1, Changes: domain.Changes{Subject: &subject}})
				return err
			}(),
			"delete": svc.DeleteTicket(ctx, ticket.ID),
		} {
			if !errors.Is(err, refusal) {
				t.Errorf("%s with a policy returning %v = %v, want that error", op, refusal, err)
			}
		}
	}
}

// refuse is a policy that refuses everything with err.
type refuse struct{ err error }

func (r refuse) CanRead(context.Context, domain.Ticket) error  { return r.err }
func (r refuse) CanWrite(context.Context, domain.Ticket) error { return r.err }

// lockProbe is the module's policy, which also tries to lock the ticket
// from another connection whenever it is asked whether it may be changed.
type lockProbe struct {
	tickets.Policy
	db       *pgxpool.Pool
	asked    int
	unlocked int   // the times the other connection locked the ticket
	err      error // a failure to lock it other than lock_not_available
}

func (p *lockProbe) CanWrite(ctx context.Context, ticket domain.Ticket) error {
	p.asked++
	_, err := p.db.Exec(context.WithoutCancel(ctx), "SELECT 1 FROM tickets WHERE id = $1 FOR UPDATE NOWAIT", ticket.ID)
	var pgErr *pgconn.PgError
	switch {
	case err == nil:
		p.unlocked++
	case !errors.As(err, &pgErr) || pgErr.Code != "55P03":
		p.err = err
	}
	return p.Policy.CanWrite(ctx, ticket)
}
`

// addRowLevelSecurity adds the multi-tenant apps' row-level security
// migration (orb add rls's file) to the app in dir, as its next migration.
func addRowLevelSecurity(t *testing.T, dir string) {
	t.Helper()
	version, err := nextMigrationVersion(dir, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	policy := readFile(t, filepath.Join(repoRoot(t), "examples", "v0.1", "full-multi", "db", "row_level_security.sql"))
	writeFile(t, filepath.Join(dir, "db", "migrations", version+"_row_level_security.sql"), policy)
}
