package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/huh"

	"gorbital.dev/cli/internal/genplan"
	"gorbital.dev/cli/internal/recipes"
)

const genModuleUsage = `Usage: orb gen module <Name> <field:type>... [flags]

Generates a module for an app on gorbital.Main (ADR-0083): records that
belong to the signed-in user, or with --org to an organisation, in
internal/modules/<names>/ with four layers and one file per operation in
each:

  module.go                  name, error codes, permissions, routes
  domain/                    the record, its rules, its errors
  usecase/                   service.go, ports.go, create, get, list, update, delete
  repository/                store.go, then one SQL statement per file
  delivery/                  routes.go (the route table), responses.go, one file per operation

with HTTP tests through gorbitaltest, domain tests, a migration in
db/migrations, internal/modules/architecture_test.go when the app has none,
and internal/modules/modules.gen.go updated. It never overwrites a file. The
code is yours to change.

Field types:
  name:string                1 to 100 characters, required and sortable;
                             name:string:unique is unique per user, ignoring case
  nickname:string?           0 to 100 characters, optional and sortable
  notes:text                 up to 2000 characters, optional
  'status:enum(open,done)'   one of the values, the first by default; filterable

The first required string field is the title. For example:
  orb gen module Shelf name:string:unique description:text 'visibility:enum(private,shared)' --plural Shelves

--scope states who may read and write the records, and the generated code
says which rule it follows (ADR-0091). There is no guessing beyond the
default: tenant in an app with a tenancy, user otherwise.

  user     they belong to the signed-in user, and to nobody else
  tenant   they belong to a tenant — an organisation unless gorbital.yaml
           names another — whose members reach them through their role: the
           routes are under /v1/orgs/{orgId}/<names>, the table has org_id
           NOT NULL referencing orgs, and the app needs the organisations
           module (add orgshttp.Module(auth) in main.go). --org is the old
           name of this scope, and org the old name of the value
  public    world-readable: reads are guard.Public() and need no sign-in,
           writes still need the write permission, and the table has no
           ownership column
  custom   the module's own rule, in a policy.go the generator writes once
           and never touches again. Its CanRead, CanWrite and Filter return
           gorbital.ErrNotImplemented, and the module's tests fail until
           they don't. No tenant filter and no tenant column are added

When the app has row-level security (a *_row_level_security.sql migration,
or rls: true in gorbital.yaml), a tenant module's migration adds the policy.

In an app on the v0.1 layout (internal/app/modules.go), use orb gen resource.
`

type genModuleResult struct {
	Name   string `json:"name"`
	Module string `json:"module"`
	Route  string `json:"route"`
	Table  string `json:"table"`
	Scope  string `json:"scope"`
	// Permissions are the read and write permissions the routes require.
	Permissions []string `json:"permissions"`
	Migration   string   `json:"migration"`
	// RowLevelSecurity reports an organisation module whose migration adds
	// the row-level security policy, in apps that have it (ADR-0061).
	RowLevelSecurity bool     `json:"row_level_security,omitempty"`
	Files            []string `json:"files"`
	DryRun           bool     `json:"dry_run"`
}

// App layouts orb gen tells apart.
const (
	// layoutMain is an app on gorbital.Main: modules in internal/modules,
	// listed by modules.gen.go (ADR-0083).
	layoutMain = "main"
	// layoutV01 is an app wired by internal/app, as orb new wrote them in
	// v0.1.
	layoutV01 = "v0.1"
)

// appLayout returns the layout of the app in dir, or "" when it is
// neither.
func appLayout(dir string) string {
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(modulesGenPath))); err == nil || isGorbitalApp(dir) {
		return layoutMain
	}
	if _, err := os.Stat(filepath.Join(dir, "internal", "app", "modules.go")); err == nil {
		return layoutV01
	}
	return ""
}

// errV01Layout is orb gen module's answer in a v0.1 app.
var errV01Layout = errors.New("this app uses the v0.1 layout (internal/app/modules.go), and orb gen module writes modules for apps on gorbital.Main; use orb gen resource <Name> <field:type>..., which writes the same layers and registers them in internal/app")

// moduleInput holds orb gen module's answers.
type moduleInput struct {
	name     string
	specs    []string
	plural   string
	idPrefix string
	// scope is who the records belong to: user, tenant, public or custom
	// (ADR-0091), or "" for the app's default. org is the old spelling of
	// --scope tenant, kept as a flag for all of v0.x.
	scope string
	org   bool
}

// resolveScope returns the module's scope: --scope, --org, or the app's
// default — tenant in an app with a tenancy, user otherwise. The generator
// never guesses beyond that: public and custom are always asked for.
func (in moduleInput) resolveScope(dir string) (string, error) {
	scope, err := recipes.ParseScope(in.scope)
	if err != nil {
		return "", usageError(err.Error())
	}
	switch {
	case scope != "" && in.org && scope != recipes.ScopeTenant:
		return "", usageError(fmt.Sprintf("--org is the old name of --scope tenant, so it can't be given with --scope %s", scope))
	case scope != "":
		return scope, nil
	case in.org, appTenancy(dir) == recipes.TenancyMulti:
		return recipes.ScopeTenant, nil
	}
	return recipes.ScopeUser, nil
}

func runGenModule(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("orb gen module", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var in moduleInput
	flags.StringVar(&in.plural, "plural", "", "plural name when adding -s or -es is wrong, such as Shelves")
	flags.StringVar(&in.idPrefix, "id-prefix", "", "2 to 8 lowercase letters that start every ID (default: derived from the name, such as shl)")
	flags.StringVar(&in.scope, "scope", "", "who may read and write the records: "+recipes.ScopeUsage+" (default: tenant in an app with a tenancy, user otherwise)")
	flags.BoolVar(&in.org, "org", false, "the old name of --scope tenant")
	dryRun := flags.Bool("dry-run", false, "show what would be generated without writing")
	diff := flags.Bool("diff", false, "print the plan as a unified diff")
	asJSON := flags.Bool("json", false, "print the result as JSON")
	allowDirty := flags.Bool("allow-dirty", false, "allow uncommitted changes in the git repository")
	var p promptFlags
	flags.BoolVar(&p.yes, "yes", false, "use defaults for everything not given by flags, without prompts")
	flags.BoolVar(&p.noInput, "no-input", false, "never prompt; fail if a required value is missing")
	flags.BoolVar(&p.plain, "plain", false, "plain line-by-line prompts (screen-reader friendly)")
	flags.Usage = func() {
		fmt.Fprint(stderr, genModuleUsage+"\nFlags:\n")
		flags.PrintDefaults()
	}
	positional, err := parseInterspersed(flags, args)
	if err != nil {
		return err
	}
	if len(positional) > 0 {
		in.name, in.specs = positional[0], positional[1:]
	}
	app, err := findApp()
	if err != nil {
		return err
	}
	return genModule(ctx, app, in, genModuleRun{dryRun: *dryRun, diff: *diff, asJSON: *asJSON, allowDirty: *allowDirty, prompts: p}, stdin, stdout, stderr)
}

// genModuleRun holds how orb gen module (or orb gen resource in an app on
// gorbital.Main) runs.
type genModuleRun struct {
	dryRun, diff, asJSON, allowDirty bool
	prompts                          promptFlags
}

func genModule(ctx context.Context, app appInfo, in moduleInput, run genModuleRun, stdin io.Reader, stdout, stderr io.Writer) error {
	if err := checkModuleApp(app); err != nil {
		return err
	}
	ask := shouldPrompt(run.prompts, run.asJSON, stdin, stdout)
	if ask {
		if err := promptModule(&in, run.prompts, stdin, stderr); err != nil {
			return err
		}
	}
	plan, data, err := planModule(app, in, time.Now())
	if err != nil {
		return err
	}
	result := plan.Result.(genModuleResult)
	result.DryRun = run.dryRun

	if !run.dryRun && ask {
		ok, err := confirm("Generate this module?", plan.Summary, run.prompts, stdin, stderr)
		if err != nil {
			return err
		}
		if !ok {
			return errAborted
		}
	}
	if !run.dryRun {
		if !run.allowDirty {
			if err := requireCleanGit(ctx, app.dir); err != nil {
				return err
			}
		}
		if err := genplan.Apply(app.dir, plan); err != nil {
			return err
		}
	}

	if run.asJSON {
		return writeJSON(stdout, result)
	}
	verb := "Created"
	if run.dryRun {
		verb = "Would create (dry run)"
	}
	fmt.Fprintf(stdout, "✓ %s module %s\n\n%s\n", verb, data.Package, plan.Summary)
	if run.diff {
		fmt.Fprintf(stdout, "\n%s", genplan.Diff(plan))
	}
	if !run.dryRun {
		fmt.Fprintf(stdout, "\nNext:\n%s\nThe code is yours: change the rules in %s/domain and the SQL in %s/repository.\n",
			numbered(plan.Next), data.Dir(), data.Dir())
		switch data.Scope {
		case recipes.ScopeTenant:
			fmt.Fprintf(stdout, "Every %s role (%s) gets %s and %s; change %s in %s/module.go.\n",
				data.ScopeName(), data.ScopeRoleList(), data.PermRead(), data.PermWrite(), data.ScopeRolesField(), data.Dir())
		case recipes.ScopePublic:
			fmt.Fprintf(stdout, "Every %s is world-readable: GET %s and GET %s/{id} serve callers who aren't signed in. Writes still need %s.\n",
				data.Human, data.RoutePath(), data.RoutePath(), data.PermWrite())
		case recipes.ScopeCustom:
			fmt.Fprintf(stdout, "The %s module does not pass its own tests yet, and that is deliberate: CanRead, CanWrite and Filter in %s/policy.go return gorbital.ErrNotImplemented until you write them. gorbital doesn't know who may see %s %s.\n",
				data.Package, data.Dir(), data.A(), data.Human)
		}
		if result.RowLevelSecurity {
			fmt.Fprintf(stdout, "The migration forces row-level security on %s with the organisation policy.\n", data.Table)
		}
	}
	return nil
}

// checkModuleApp checks that the app can take a module before any question
// is asked.
func checkModuleApp(app appInfo) error {
	switch appLayout(app.dir) {
	case layoutV01:
		return errV01Layout
	case "":
		return fmt.Errorf("%s isn't an app on gorbital.Main: orb gen module needs gorbital.dev/gorbital in go.mod or internal/modules/modules.gen.go", app.dir)
	}
	return nil
}

// promptModule asks for the name and fields when they weren't given.
func promptModule(in *moduleInput, p promptFlags, stdin io.Reader, stderr io.Writer) error {
	var group []huh.Field
	if in.name == "" {
		group = append(group, huh.NewInput().Title("Record name").
			Description("Singular, such as Shelf, Customer or OrderItem. The module is its plural.").
			Placeholder("Shelf").Value(&in.name).Validate(recipes.ValidateModuleName))
	}
	line := strings.Join(in.specs, " ")
	if len(in.specs) == 0 {
		group = append(group, huh.NewInput().Title("Fields").
			Description("Separated by spaces: title:string (add :unique), nickname:string?, notes:text, status:enum(open,done). The first required string field is the title.").
			Placeholder("name:string:unique description:text status:enum(private,shared)").Value(&line).
			Validate(func(s string) error { _, err := recipes.ParseModuleFields(strings.Fields(s)); return err }))
	}
	if len(group) == 0 {
		return nil
	}
	if err := runForm(huh.NewForm(huh.NewGroup(group...)), p, stdin, stderr); err != nil {
		return err
	}
	in.specs = strings.Fields(line)
	return nil
}

// planModule returns what orb gen module would write for in: the module,
// its migration, the architecture test when the app has none, and
// modules.gen.go listing the new module.
func planModule(app appInfo, in moduleInput, now time.Time) (genplan.Plan, recipes.ModuleData, error) {
	var none recipes.ModuleData
	if err := checkModuleApp(app); err != nil {
		return genplan.Plan{}, none, err
	}
	switch {
	case in.name == "":
		return genplan.Plan{}, none, usageError("missing record name: orb gen module <Name> <field:type>... (or run it in a terminal to be asked)")
	case len(in.specs) == 0:
		return genplan.Plan{}, none, usageError(fmt.Sprintf("missing fields: orb gen module %s name:string ... (orb gen module -h lists the field types)", in.name))
	}
	fields, err := recipes.ParseModuleFields(in.specs)
	if err != nil {
		return genplan.Plan{}, none, usageError(err.Error())
	}
	if err := checkMigrationsPackage(app.dir); err != nil {
		return genplan.Plan{}, none, err
	}
	version, err := nextMigrationVersion(app.dir, now)
	if err != nil {
		return genplan.Plan{}, none, err
	}
	scope, err := in.resolveScope(app.dir)
	if err != nil {
		return genplan.Plan{}, none, err
	}
	opts := recipes.ResourceOptions{
		Plural: in.plural, IDPrefix: in.idPrefix, Migration: version,
		Scope: scope, Vocabulary: appVocabulary(app.dir),
	}
	if scope == recipes.ScopeTenant {
		opts.RLS = mainAppRowLevelSecurity(app.dir)
	}
	opts.NoSignIn = recipes.ProfileFromManifest(manifestSource(app.dir)).Auth == recipes.AuthNone
	data, err := recipes.NewModuleData(app.module, in.name, fields, opts)
	if err != nil {
		return genplan.Plan{}, none, usageError(err.Error())
	}
	files, err := recipes.RenderModule(data)
	if err != nil {
		return genplan.Plan{}, none, err
	}
	if files, err = importEjected(app, files); err != nil {
		return genplan.Plan{}, none, err
	}

	root, err := os.OpenRoot(app.dir)
	if err != nil {
		return genplan.Plan{}, none, err
	}
	defer root.Close()
	if _, err := root.Stat(filepath.FromSlash(data.Dir())); err == nil {
		return genplan.Plan{}, none, fmt.Errorf("%s already exists; choose another name or --plural", data.Dir())
	}
	plan := genplan.Plan{Generator: "module", Name: data.Ident}
	for _, f := range files {
		if _, err := root.Stat(filepath.FromSlash(f.Path)); err == nil {
			return genplan.Plan{}, none, fmt.Errorf("%s already exists; choose another name or --plural", f.Path)
		}
		plan.Changes = append(plan.Changes, genplan.Change{Path: f.Path, Kind: genplan.Create, Content: f.Content})
	}
	if _, err := root.Stat(filepath.FromSlash(recipes.ArchitectureTestPath)); errors.Is(err, fs.ErrNotExist) {
		arch, err := recipes.RenderArchitectureTest(app.module)
		if err != nil {
			return genplan.Plan{}, none, err
		}
		plan.Changes = append(plan.Changes, genplan.Change{Path: arch.Path, Kind: genplan.Create, Content: arch.Content})
	}
	list, err := moduleListChange(app, appModule{dir: data.Package, pkg: data.Package, importPath: data.ImportPath()})
	if err != nil {
		return genplan.Plan{}, none, err
	}
	plan.Changes = append(plan.Changes, list)
	if manifest := manifestSource(app.dir); len(manifest) > 0 {
		// The module records its scope in gorbital.yaml as well as in its
		// own header comment, so orb routes and orb doctor can read the
		// access rule back (ADR-0091 §2).
		plan.Changes = append(plan.Changes, genplan.Change{
			Path: manifestPath, Kind: genplan.Modify, Before: manifest,
			Content: recipes.SetModuleScope(manifest, data.Package, data.Scope),
		})
	}

	plan.Summary = moduleSummary(data, plan)
	plan.Next = []string{
		"go run ./cmd/api migrate (orb dev runs it)",
		"go run ./cmd/api openapi --dir api",
		"go test ./" + data.Dir() + "/...",
		"go run ./cmd/api, sign in, then POST " + data.RoutePath(),
	}
	switch data.Scope {
	case recipes.ScopeTenant:
		if data.Vocabulary.IsOrganisations() {
			plan.Next[3] = "go run ./cmd/api, sign in, find your personal workspace's ID with GET /v1/orgs, then POST " + data.RoutePath()
		} else {
			plan.Next[3] = "go run ./cmd/api, sign in as a member of " + data.ScopeA() + " " + data.ScopeName() + ", then POST " + data.RoutePath()
		}
	case recipes.ScopePublic:
		plan.Next[3] = "go run ./cmd/api, then GET " + data.RoutePath() + " without signing in; POST needs " + data.PermWrite()
	case recipes.ScopeCustom:
		plan.Next = slices.Insert(plan.Next, 0, "Write CanRead, CanWrite and Filter in "+data.Dir()+"/policy.go; the module's tests fail until you do")
	}
	if _, err := root.Stat(filepath.FromSlash(surfaceTestPath)); err == nil {
		plan.Next = slices.Insert(plan.Next, 2, surfaceCommand(recipes.LayoutV02)+" (records the new error codes, audit actions and permissions in api/surface.json)")
	}
	if data.Org {
		if !mainUsesOrgs(app.dir) {
			plan.Next = append([]string{orgsNextStep}, plan.Next...)
		}
	}
	if !mainUsesModuleList(app.dir) {
		plan.Next = append([]string{"Add gorbital.WithModules(modules.All()...) to gorbital.Main in cmd/api/main.go, importing " + app.module + "/internal/modules"}, plan.Next...)
	}
	plan.Result = genModuleResult{
		Name: data.Ident, Module: data.Package, Route: data.RoutePath(), Table: data.Table, Scope: data.Scope,
		Permissions: []string{data.PermRead(), data.PermWrite()}, Migration: data.MigrationPath(),
		RowLevelSecurity: data.RLS, Files: plan.Paths(),
	}
	return plan, data, nil
}

// moduleListChange returns the change to modules.gen.go that lists added
// with the app's other modules: a new file, or the current one rewritten.
func moduleListChange(app appInfo, added appModule) (genplan.Change, error) {
	var modules []appModule
	if _, err := os.Stat(filepath.Join(app.dir, "internal", "modules")); err == nil {
		if modules, err = findModules(app); err != nil {
			return genplan.Change{}, err
		}
	}
	modules = append(modules, added)
	slices.SortFunc(modules, func(a, b appModule) int { return strings.Compare(a.dir, b.dir) })
	content, err := renderModules(modules)
	if err != nil {
		return genplan.Change{}, err
	}
	before, err := os.ReadFile(filepath.Join(app.dir, filepath.FromSlash(modulesGenPath)))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return genplan.Change{Path: modulesGenPath, Kind: genplan.Create, Content: content}, nil
	case err != nil:
		return genplan.Change{}, err
	}
	return genplan.Change{Path: modulesGenPath, Kind: genplan.Modify, Before: before, Content: content}, nil
}

// surfaceTestPath records an app's public names in the v0.2 layout.
const surfaceTestPath = "internal/modules/surface_test.go"

// checkMigrationsPackage checks that db/migrations is a Go package, as the
// generated tests import it for gorbital.WithMigrations.
func checkMigrationsPackage(dir string) error {
	matches, _ := filepath.Glob(filepath.Join(dir, "db", "migrations", "*.go"))
	for _, m := range matches {
		if !strings.HasSuffix(m, "_test.go") {
			return nil
		}
	}
	return fmt.Errorf("%s/db/migrations isn't a Go package: add migrations.go embedding the files as FS (//go:embed *.sql), which gorbital.WithMigrations and the generated tests use; see examples/shelfie/db/migrations/migrations.go", dir)
}

// mainUsesModuleList reports whether cmd/api passes modules.All to
// gorbital.Main.
func mainUsesModuleList(dir string) bool { return mainMentions(dir, "modules.All()") }

// orgsNextStep is orb gen module --org's first step in an app without the
// organisations module. orb gen never edits main.go (ADR-0083).
const orgsNextStep = "Add the organisations module, which guard.OrgMember needs, to gorbital.Main in cmd/api/main.go: " +
	"gorbital.WithModules(orgshttp.Module(auth)), importing gorbital.dev/gorbital/orgshttp, where auth is the authenticator " +
	"passed to gorbital.WithAuth (auth := authhttp.New()); tests that build the app from modules.All() need both too"

// mainUsesOrgs reports whether cmd/api adds the organisations module.
func mainUsesOrgs(dir string) bool { return mainMentions(dir, "orgshttp") }

// mainMentions reports whether a non-test Go file of cmd/api contains s.
func mainMentions(dir, s string) bool {
	matches, _ := filepath.Glob(filepath.Join(dir, "cmd", "api", "*.go"))
	for _, m := range matches {
		if strings.HasSuffix(m, "_test.go") {
			continue
		}
		if src, err := os.ReadFile(m); err == nil && bytes.Contains(src, []byte(s)) {
			return true
		}
	}
	return false
}

// mainAppRowLevelSecurity reports whether an app on gorbital.Main has
// row-level security: a *_row_level_security.sql migration, the name orb add
// rls gives it, or rls: true in gorbital.yaml, as orb add rls records it. An
// organisation module's migration then adds the policy, which that
// migration gave only the tables that existed when it ran.
func mainAppRowLevelSecurity(dir string) bool {
	matches, _ := filepath.Glob(filepath.Join(dir, "db", "migrations", "*_row_level_security.sql"))
	return len(matches) > 0 || appRowLevelSecurity(dir)
}

func moduleSummary(d recipes.ModuleData, plan genplan.Plan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "  Module:      %s (table %s, IDs like %s_…)\n", d.Package, d.Table, d.IDPrefix)
	switch d.Scope {
	case recipes.ScopeTenant:
		fmt.Fprintf(&b, "  API:         %s, for %s %s's %s (%s)\n", d.RoutePath(), d.OwnerA(), d.Owner(), d.PluralHuman, d.ScopeGuard())
		fmt.Fprintf(&b, "  Permissions: %s, %s (%s roles %s)\n", d.PermRead(), d.PermWrite(), d.ScopeName(), d.ScopeRoleList())
		if d.RLS {
			b.WriteString("  Security:    row-level security policy in the migration\n")
		}
	case recipes.ScopePublic:
		fmt.Fprintf(&b, "  API:         %s, world-readable: reads are guard.Public()\n", d.RoutePath())
		fmt.Fprintf(&b, "  Permissions: %s (writes only; reads need none), held by no role yet\n", d.PermWrite())
		if d.NoSignIn {
			// An app without sign-in has no accounts, roles or grant-role
			// command: who may write is the app's own decision.
			b.WriteString("  Writers:     none: the app serves no sign-in, so writes answer 401 until\n")
			b.WriteString("               it decides who may write, with an authenticator of its own\n")
			b.WriteString("               (gorbital.WithAuth) that gives the permission to its callers,\n")
			fmt.Fprintf(&b, "               or a guard of its own on the writes in %s/delivery\n", d.Dir())
			break
		}
		b.WriteString("  Writers:     none until the app grants it: name a role of your own, such as\n")
		fmt.Fprintf(&b, "               editor, in Roles in %s/module.go, then\n", d.Dir())
		b.WriteString("               go run ./cmd/api grant-role <email> editor (never user, which\n")
		b.WriteString("               every account holds; platform_admin needs a second factor,\n")
		b.WriteString("               and API keys never get its permissions)\n")
	case recipes.ScopeCustom:
		fmt.Fprintf(&b, "  API:         %s, with the module's own rule in policy.go\n", d.RoutePath())
		fmt.Fprintf(&b, "  Permissions: %s, %s, and then CanRead, CanWrite and Filter\n", d.PermRead(), d.PermWrite())
		b.WriteString("  Policy:      unimplemented: the module's tests fail until policy.go is written\n")
	default:
		fmt.Fprintf(&b, "  API:         %s, for the signed-in user's %s\n", d.RoutePath(), d.PluralHuman)
		fmt.Fprintf(&b, "  Permissions: %s, %s (the user role)\n", d.PermRead(), d.PermWrite())
	}
	b.WriteString("  Fields:\n")
	for _, f := range d.Fields {
		var kind string
		switch {
		case f.Kind == recipes.KindString && f.Optional:
			kind = fmt.Sprintf("string, up to %d characters, optional", f.MaxLength())
		case f.Kind == recipes.KindString:
			kind = fmt.Sprintf("string, 1 to %d characters", f.MaxLength())
			if f.Unique {
				kind += ", unique"
			}
		case f.Kind == recipes.KindText:
			kind = fmt.Sprintf("text, up to %d characters", f.MaxLength())
		default:
			kind = "one of " + strings.ReplaceAll(f.EnumTag(), ",", ", ") + " (default " + f.FirstValue().Value + ")"
		}
		fmt.Fprintf(&b, "    %-20s %s\n", f.Name, kind)
	}
	b.WriteString("  Files:\n")
	for line := range strings.Lines(genplan.Describe(plan)) {
		b.WriteString("  " + line)
	}
	return strings.TrimRight(b.String(), "\n")
}
