// Command localproxy writes a module proxy directory that serves every
// module the repository releases (ADR-0081) at a version that isn't tagged
// yet, built from a commit of this repository, so that gorelease can check
// a module that requires its siblings at that version before any tag
// exists (scripts/gorelease.sh):
//
//	go run -C internal/tools/localproxy . -version v0.3.7 -out /tmp/proxy
//	GOPROXY=file:///tmp/proxy,https://proxy.golang.org GONOSUMDB=gorbital.dev gorelease ...
//
// Each module's zip is made from the commit (-rev, default HEAD), as git
// archive gives it, the way the go command makes one from a tag, so
// uncommitted changes are not in it. Like the go command, it adds the
// repository's LICENSE to a module in a subdirectory that has none, so
// the zips hash as proxy.golang.org's do.
//
// The proxy has no version lists, only the files for the version itself.
// gorelease refuses a version that the module's list already holds, so
// the list must come from the public proxy, which names only released
// versions; the go command asks the next proxy in GOPROXY for anything
// this one lacks.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
	"golang.org/x/mod/zip"
)

func main() {
	root := flag.String("root", "", "repository root (default: found from the working directory)")
	version := flag.String("version", "", "version to serve every module at, such as v0.3.7")
	out := flag.String("out", "", "directory to write the proxy to")
	rev := flag.String("rev", "HEAD", "commit to build the modules from")
	flag.Parse()
	if err := run(*root, *version, *out, *rev); err != nil {
		fmt.Fprintln(os.Stderr, "localproxy:", err)
		os.Exit(1)
	}
}

func run(root, version, out, rev string) error {
	if !semver.IsValid(version) || semver.Canonical(version) != version || semver.Build(version) != "" {
		return fmt.Errorf("-version %q is not a canonical semantic version such as v0.3.7", version)
	}
	if out == "" {
		return errors.New("-out is required")
	}
	if root == "" {
		top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
		if err != nil {
			return fmt.Errorf("find the repository root: %w", err)
		}
		root = strings.TrimSpace(string(top))
	}
	commit, err := exec.Command("git", "-C", root, "show", "-s", "--format=%H %cI", "--end-of-options", rev+"^{commit}").Output() //nolint:gosec // git, on the -rev the person running it gave
	if err != nil {
		return fmt.Errorf("read commit %s: %w", rev, err)
	}
	fields := strings.Fields(string(commit))
	if len(fields) != 2 {
		return fmt.Errorf("read commit %s: unexpected output %q", rev, commit)
	}
	when, err := time.Parse(time.RFC3339, fields[1])
	if err != nil {
		return fmt.Errorf("read commit %s: %w", rev, err)
	}

	dirs, err := releasedModules(root, fields[0])
	if err != nil {
		return err
	}
	tree, err := os.MkdirTemp("", "localproxy-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tree)
	archive := exec.Command("sh", "-c", `git -C "$1" archive --format=tar "$2" | tar -x -C "$3"`, "sh", root, fields[0], tree) //nolint:gosec // fixed script; the values are arguments, not code
	archive.Stderr = os.Stderr
	if err := archive.Run(); err != nil {
		return fmt.Errorf("extract %.12s: %w", fields[0], err)
	}
	for _, dir := range dirs {
		if err := serve(tree, when, dir, version, out); err != nil {
			return fmt.Errorf("%s: %w", dir, err)
		}
	}
	fmt.Fprintf(os.Stderr, "localproxy: %d modules at %s from %.12s in %s\n", len(dirs), version, fields[0], out)
	return nil
}

// releasedModules lists the directories of the modules a release tags, as
// scripts/set-requirements.sh does: the root, every module under modules/,
// the composition module and the CLI. It reads the commit, not the working
// tree.
func releasedModules(root, commit string) ([]string, error) {
	files, err := exec.Command("git", "-C", root, "ls-tree", "-r", "--name-only", commit).Output() //nolint:gosec // git, on the commit git resolved
	if err != nil {
		return nil, fmt.Errorf("list the files of %.12s: %w", commit, err)
	}
	dirs := []string{"."}
	var mods []string
	for _, f := range strings.Split(strings.TrimSpace(string(files)), "\n") {
		if path.Base(f) != "go.mod" || strings.Contains("/"+f, "/testdata/") {
			continue
		}
		dir := path.Dir(f)
		if strings.HasPrefix(dir, "modules/") {
			mods = append(mods, dir)
		}
	}
	slices.Sort(mods)
	dirs = append(dirs, mods...)
	for _, dir := range []string{"gorbital", "cli"} {
		if err := exec.Command("git", "-C", root, "cat-file", "-e", commit+":"+dir+"/go.mod").Run(); err == nil { //nolint:gosec // git, on the commit git resolved
			dirs = append(dirs, dir)
		}
	}
	return dirs, nil
}

// serve writes the module in tree's dir at version into the proxy at out:
// the .info, .mod and .zip files of GOPROXY's protocol.
func serve(tree string, when time.Time, dir, version, out string) error {
	gomod, err := os.ReadFile(filepath.Join(tree, filepath.FromSlash(dir), "go.mod")) //nolint:gosec // the repository's own files
	if err != nil {
		return err
	}
	f, err := modfile.ParseLax("go.mod", gomod, nil)
	if err != nil {
		return err
	}
	if f.Module == nil {
		return errors.New("go.mod has no module line")
	}
	m := module.Version{Path: f.Module.Mod.Path, Version: version}
	escaped, err := module.EscapePath(m.Path)
	if err != nil {
		return err
	}
	at := filepath.Join(out, filepath.FromSlash(escaped), "@v")
	if err := os.MkdirAll(at, 0o755); err != nil { //nolint:gosec // a proxy directory the go command reads
		return err
	}

	// The go command gives a module in a subdirectory without a LICENSE
	// the repository's.
	if dir != "." {
		if err := addRootLicense(tree, dir); err != nil {
			return err
		}
	}

	// CreateFromDir leaves out the nested modules, as the proxy does.
	var z bytes.Buffer
	if err := zip.CreateFromDir(&z, m, filepath.Join(tree, filepath.FromSlash(dir))); err != nil {
		return fmt.Errorf("zip the module: %w", err)
	}
	info, err := json.Marshal(struct {
		Version string
		Time    time.Time
	}{version, when.UTC()})
	if err != nil {
		return err
	}
	for name, data := range map[string][]byte{
		version + ".info": info,
		version + ".mod":  gomod,
		version + ".zip":  z.Bytes(),
	} {
		if err := os.WriteFile(filepath.Join(at, name), data, 0o644); err != nil { //nolint:gosec // a proxy directory the go command reads
			return err
		}
	}
	return nil
}

// addRootLicense copies tree's LICENSE into the module in dir when the
// module has none, as the go command does when it makes a module zip.
func addRootLicense(tree, dir string) error {
	own := filepath.Join(tree, filepath.FromSlash(dir), "LICENSE")
	if _, err := os.Lstat(own); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	data, err := os.ReadFile(filepath.Join(tree, "LICENSE")) //nolint:gosec // the repository's own files
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return os.WriteFile(own, data, 0o644) //nolint:gosec // a file of the extracted tree, read only by the zip
}
