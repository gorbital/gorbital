package main

import (
	"archive/zip"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/mod/module"
	modzip "golang.org/x/mod/zip"
)

// repo makes a git repository with a root module and one under modules/,
// as this repository lays them out, and commits it.
func repo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git isn't installed")
	}
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":                    "module example.com/root\n\ngo 1.26.0\n",
		"LICENSE":                   "the root licence\n",
		"root.go":                   "package root\n",
		"modules/auth/go.mod":       "module example.com/root/modules/auth\n\ngo 1.26.0\n\nrequire example.com/root v0.1.0\n\nreplace example.com/root => ../..\n",
		"modules/auth/auth.go":      "package auth\n",
		"modules/auth/testdata/x":   "fixture\n",
		"modules/x/testdata/go.mod": "module ignored\n",
	}
	for name, body := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"add", "-A"},
		{"-c", "user.name=t", "-c", "user.email=t@localhost", "commit", "-q", "-m", "fixture"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	// Not committed, so not served.
	if err := os.WriteFile(filepath.Join(dir, "uncommitted.go"), []byte("package root\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestServesEveryReleasedModuleWithoutLists(t *testing.T) {
	root := repo(t)
	out := t.TempDir()
	// An annotated tag, as every release tag is, names the commit.
	tag := exec.Command("git", "-c", "user.name=t", "-c", "user.email=t@localhost", "tag", "-a", "-m", "fixture", "v0.1.0")
	tag.Dir = root
	if b, err := tag.CombinedOutput(); err != nil {
		t.Fatalf("git tag: %v\n%s", err, b)
	}
	if err := run(root, "v0.2.0", out, "v0.1.0"); err != nil {
		t.Fatal(err)
	}

	for path, want := range map[string][]string{
		"example.com/root":              {"example.com/root@v0.2.0/LICENSE", "example.com/root@v0.2.0/go.mod", "example.com/root@v0.2.0/root.go"},
		"example.com/root/modules/auth": {"example.com/root/modules/auth@v0.2.0/LICENSE", "example.com/root/modules/auth@v0.2.0/auth.go", "example.com/root/modules/auth@v0.2.0/go.mod", "example.com/root/modules/auth@v0.2.0/testdata/x"},
	} {
		at := filepath.Join(out, filepath.FromSlash(path), "@v")
		if _, err := os.Stat(filepath.Join(at, "list")); !os.IsNotExist(err) {
			t.Errorf("%s has a version list (err %v); gorelease would take v0.2.0 as released", path, err)
		}

		info, err := os.ReadFile(filepath.Join(at, "v0.2.0.info"))
		if err != nil {
			t.Fatal(err)
		}
		var v struct{ Version string }
		if err := json.Unmarshal(info, &v); err != nil || v.Version != "v0.2.0" {
			t.Errorf("%s .info = %s (%v), want version v0.2.0", path, info, err)
		}

		zipPath := filepath.Join(at, "v0.2.0.zip")
		if _, err := modzip.CheckZip(module.Version{Path: path, Version: "v0.2.0"}, zipPath); err != nil {
			t.Errorf("%s: the zip isn't a valid module zip: %v", path, err)
		}
		z, err := zip.OpenReader(zipPath)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, f := range z.File {
			got = append(got, f.Name)
		}
		z.Close()
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s zip holds %v, want %v (the nested module and uncommitted files left out)", path, got, want)
		}

		mod, err := os.ReadFile(filepath.Join(at, "v0.2.0.mod"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(mod), "module "+path+"\n") {
			t.Errorf("%s .mod = %q", path, mod)
		}
	}
	if _, err := os.Stat(filepath.Join(out, "example.com", "root", "modules", "x")); !os.IsNotExist(err) {
		t.Errorf("a go.mod under testdata was served as a module (err %v)", err)
	}
}

func TestRefusesAVersionThatIsntCanonical(t *testing.T) {
	for _, v := range []string{"", "0.2.0", "v0.2", "v0.2.0+build"} {
		if err := run(t.TempDir(), v, t.TempDir(), "HEAD"); err == nil {
			t.Errorf("run(-version %q) = nil, want an error", v)
		}
	}
}
