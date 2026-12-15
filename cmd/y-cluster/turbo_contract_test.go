package main

import (
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/Yolean/y-cluster/pkg/dockerhost"
)

// turbo runs the tasks in turbo.json through the scripts in package.json
// (`turbo run checks compile contain`). These tests pin the files that
// have to agree with each other and with the rest of the repo, without
// turbo installed.

type turboTask struct {
	DependsOn      []string `json:"dependsOn"`
	Env            []string `json:"env"`
	PassThroughEnv []string `json:"passThroughEnv"`
	Outputs        []string `json:"outputs"`
}

type turboConfig struct {
	GlobalPassThroughEnv []string             `json:"globalPassThroughEnv"`
	Tasks                map[string]turboTask `json:"tasks"`
}

func repoFile(elem ...string) string {
	return filepath.Join(append([]string{"..", ".."}, elem...)...)
}

// stripJSONC removes // line comments, which turbo.json allows, and
// leaves string contents alone.
func stripJSONC(src string) string {
	var out strings.Builder
	inString := false
	for i := 0; i < len(src); i++ {
		c := src[i]
		switch {
		case inString:
			out.WriteByte(c)
			if c == '\\' && i+1 < len(src) {
				i++
				out.WriteByte(src[i])
			} else if c == '"' {
				inString = false
			}
		case c == '"':
			inString = true
			out.WriteByte(c)
		case c == '/' && i+1 < len(src) && src[i+1] == '/':
			for i < len(src) && src[i] != '\n' {
				i++
			}
			out.WriteByte('\n')
		default:
			out.WriteByte(c)
		}
	}
	return out.String()
}

func loadTurbo(t *testing.T) turboConfig {
	t.Helper()
	raw, err := os.ReadFile(repoFile("turbo.json"))
	if err != nil {
		t.Fatal(err)
	}
	var c turboConfig
	if err := json.Unmarshal([]byte(stripJSONC(string(raw))), &c); err != nil {
		t.Fatalf("turbo.json: %v", err)
	}
	return c
}

func loadPackageScripts(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(repoFile("package.json"))
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		Scripts map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("package.json: %v", err)
	}
	return p.Scripts
}

// passesThrough reports whether turbo hands name to a task given its
// env-list patterns: exact names, and a trailing * as a prefix wildcard.
func passesThrough(patterns []string, name string) bool {
	for _, p := range patterns {
		if p == name || (strings.HasSuffix(p, "*") && strings.HasPrefix(name, strings.TrimSuffix(p, "*"))) {
			return true
		}
	}
	return false
}

// the pnpm versions package.json accepts, as devEngines.packageManager
const pnpmRange = ">=12.16.1 <13"

// turbo runs the scripts with the package manager devEngines names; pnpm
// with onFail error fails outside the range instead of switching to a
// version of its own, which a packageManager field would make it do. pnpm
// writes the lockfile on a run without one; committed, the run leaves the
// tree as it was.
func TestTurboContract_PackageManager(t *testing.T) {
	raw, err := os.ReadFile(repoFile("package.json"))
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		PackageManager *string `json:"packageManager"`
		DevEngines     struct {
			PackageManager struct {
				Name    string `json:"name"`
				Version string `json:"version"`
				OnFail  string `json:"onFail"`
			} `json:"packageManager"`
		} `json:"devEngines"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("package.json: %v", err)
	}
	pm := p.DevEngines.PackageManager
	if pm.Name != "pnpm" || pm.Version != pnpmRange || pm.OnFail != "error" {
		t.Errorf("package.json devEngines.packageManager %+v, want pnpm %s with onFail error", pm, pnpmRange)
	}
	if p.PackageManager != nil {
		t.Errorf("package.json packageManager %q next to devEngines", *p.PackageManager)
	}
	lock, err := os.ReadFile(repoFile("pnpm-lock.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	checkPnpmLock(t, lock, pnpmRange)
}

// checkPnpmLock fails unless raw is the pnpm-lock.yaml pnpm 12 writes for
// a project without dependencies: a document with pnpm itself under the
// root importer's packageManagerDependencies, specified as versionRange,
// and the project's document, which pnpm install adds and without which
// the next pnpm install rewrites the file.
func checkPnpmLock(t *testing.T, raw []byte, versionRange string) {
	t.Helper()
	type lockDoc struct {
		LockfileVersion string `json:"lockfileVersion"`
		Importers       map[string]struct {
			PackageManagerDependencies map[string]struct {
				Specifier string `json:"specifier"`
			} `json:"packageManagerDependencies"`
		} `json:"importers"`
	}
	var docs []lockDoc
	for _, d := range strings.Split(string(raw), "\n---\n") {
		d = strings.TrimPrefix(d, "---\n")
		if strings.TrimSpace(d) == "" {
			continue
		}
		var doc lockDoc
		if err := yaml.Unmarshal([]byte(d), &doc); err != nil {
			t.Fatalf("pnpm-lock.yaml: %v", err)
		}
		docs = append(docs, doc)
	}
	if len(docs) != 2 {
		t.Fatalf("pnpm-lock.yaml has %d documents, want pnpm's and the project's", len(docs))
	}
	if got := docs[0].Importers["."].PackageManagerDependencies["pnpm"].Specifier; got != versionRange {
		t.Errorf("pnpm-lock.yaml records pnpm %q, want %q", got, versionRange)
	}
	if _, ok := docs[1].Importers["."]; !ok || docs[1].LockfileVersion == "" {
		t.Errorf("pnpm-lock.yaml lacks the project's document, which pnpm install writes")
	}
}

func TestTurboContract_TasksHaveScripts(t *testing.T) {
	cfg := loadTurbo(t)
	scripts := loadPackageScripts(t)
	if len(cfg.Tasks) == 0 {
		t.Fatal("turbo.json has no tasks")
	}
	for name, task := range cfg.Tasks {
		if scripts[name] == "" {
			t.Errorf("turbo task %q has no script of that name in package.json", name)
		}
		for _, dep := range task.DependsOn {
			if _, ok := cfg.Tasks[dep]; !ok {
				t.Errorf("turbo task %q depends on %q, which is not a task", name, dep)
			}
		}
	}
	for name := range scripts {
		if _, ok := cfg.Tasks[name]; !ok {
			t.Errorf("package.json script %q is not a turbo task", name)
		}
	}
	if got := scripts["checks"]; got != "./test.sh" {
		t.Errorf("checks script %q, want ./test.sh", got)
	}
	if !strings.HasPrefix(scripts["compile"], "scripts/build-linux.sh") {
		t.Errorf("compile script %q does not run scripts/build-linux.sh", scripts["compile"])
	}
}

// turbo runs tasks with a filtered environment. test.sh decides what to
// run from `docker info` and the e2e suites and y-cluster read the
// variables below, so a task that lacks one behaves differently from
// ./test.sh, mostly by skipping tests.
func TestTurboContract_ChecksEnvironment(t *testing.T) {
	cfg := loadTurbo(t)
	checks, ok := cfg.Tasks["checks"]
	if !ok {
		t.Fatal("no checks task")
	}
	passed := append(append([]string{}, cfg.GlobalPassThroughEnv...), checks.PassThroughEnv...)
	passed = append(passed, checks.Env...)

	// What `y-cluster dockerhost env` exports (DOCKERHOST.md: a build
	// tool such as turbo must pass them through), and the directory
	// override its tests use.
	want := append(append([]string{}, dockerhost.EnvVars...), dockerhost.DirEnv)
	// The Docker client config, the cache and config roots, the user's
	// systemd for the lifetime timer, and the kubeconfig the e2e suites
	// are pointed at.
	want = append(want, "DOCKER_CONFIG", "XDG_CACHE_HOME", "XDG_CONFIG_HOME",
		"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "KUBECONFIG",
		"Y_CLUSTER_CACHE_DIR", "Y_CLUSTER_INVENTORY_DIR", "Y_CLUSTER_QEMU_CACHE_DIR",
		"Y_CLUSTER_E2E_DOCKER", "Y_CLUSTER_E2E_BUILDCTL")
	for _, name := range want {
		if !passesThrough(passed, name) {
			t.Errorf("turbo run checks does not pass %s to test.sh", name)
		}
	}
}

// contain.yaml names, relative to cmd/y-cluster, the binaries it
// layers into the image. compile has to produce exactly those paths,
// and turbo has to know them as outputs.
func TestTurboContract_CompileMatchesContainYaml(t *testing.T) {
	cfg := loadTurbo(t)
	scripts := loadPackageScripts(t)

	raw, err := os.ReadFile(filepath.Join("contain.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Platforms []string `json:"platforms"`
		Layers    []struct {
			LocalFile struct {
				PathPerPlatform map[string]string `json:"pathPerPlatform"`
			} `json:"localFile"`
		} `json:"layers"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("contain.yaml: %v", err)
	}

	script, err := os.ReadFile(repoFile("scripts", "build-linux.sh"))
	if err != nil {
		t.Fatal(err)
	}
	targetM := regexp.MustCompile(`target=\$\{TARGET_DIR:-([^}]+)\}`).FindSubmatch(script)
	platformsM := regexp.MustCompile(`\$\{PLATFORMS:-([^}]+)\}`).FindSubmatch(script)
	if targetM == nil || platformsM == nil {
		t.Fatal("scripts/build-linux.sh lost its TARGET_DIR or PLATFORMS default")
	}
	scriptTarget := string(targetM[1])
	scriptPlatforms := strings.Fields(string(platformsM[1]))
	if !strings.Contains(string(script), `"$target/$p/y-cluster"`) {
		t.Error("scripts/build-linux.sh no longer writes $target/<os>/<arch>/y-cluster")
	}

	var outputs []string
	for _, o := range cfg.Tasks["compile"].Outputs {
		outputs = append(outputs, strings.TrimSuffix(o, "/**"))
	}
	if len(outputs) == 0 {
		t.Fatal("compile task declares no outputs")
	}

	seen := 0
	for _, layer := range spec.Layers {
		for platform, p := range layer.LocalFile.PathPerPlatform {
			seen++
			// linux/arm64/v8 is built as GOARCH=arm64
			osArch := strings.Join(strings.SplitN(platform, "/", 3)[:2], "/")
			if p != path.Join(path.Base(scriptTarget), osArch, "y-cluster") {
				t.Errorf("contain.yaml expects %s at %s; build-linux.sh writes %s/%s/y-cluster", platform, p, scriptTarget, osArch)
			}
			if !strings.HasPrefix(scriptTarget+"/", "cmd/y-cluster/") {
				t.Errorf("build-linux.sh target %s is not under cmd/y-cluster, where contain.yaml's paths start", scriptTarget)
			}
			built := false
			for _, o := range scriptPlatforms {
				built = built || o == osArch
			}
			if !built {
				t.Errorf("contain.yaml needs %s, build-linux.sh builds %v", osArch, scriptPlatforms)
			}
			full := path.Join("cmd/y-cluster", p)
			covered := false
			for _, o := range outputs {
				covered = covered || full == o || strings.HasPrefix(full, o+"/")
			}
			if !covered {
				t.Errorf("%s is not among the compile outputs %v", full, cfg.Tasks["compile"].Outputs)
			}
		}
	}
	if seen != len(spec.Platforms) {
		t.Errorf("contain.yaml has %d platforms and %d pathPerPlatform entries", len(spec.Platforms), seen)
	}

	// contain runs in cmd/y-cluster and writes its metadata file relative to it
	m := regexp.MustCompile(`^cd cmd/y-cluster && contain build --metadata-file (\S+)$`).FindStringSubmatch(scripts["contain"])
	if m == nil {
		t.Fatalf("contain script %q does not have the shape `cd cmd/y-cluster && contain build --metadata-file <file>`", scripts["contain"])
	}
	wantOutput := path.Join("cmd/y-cluster", m[1])
	got := cfg.Tasks["contain"].Outputs
	if len(got) != 1 || got[0] != wantOutput {
		t.Errorf("contain outputs %v, want [%s]", got, wantOutput)
	}
	if !strings.HasPrefix(wantOutput, "cmd/y-cluster/target/") {
		t.Errorf("metadata file %s is outside the target directory, which .gitignore covers", wantOutput)
	}
}
