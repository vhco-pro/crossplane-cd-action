package cd

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	testManifest = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: demo\n"
	testToken    = "not-a-real-token"
)

// fakeRunner emulates the CLIs on top of an in-memory registry.
type fakeRunner struct {
	calls      []Command
	head       string
	tagged     string
	tags       map[string]string
	content    map[string][]byte
	signed     map[string]bool
	resolveErr string
	rendered   string
	chartTime  time.Time
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{
		head:    "abc",
		tagged:  "abc",
		tags:    map[string]string{},
		content: map[string][]byte{},
		signed:  map[string]bool{},
	}
}

func flagValue(args []string, name string) string {
	if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

func (f *fakeRunner) store(data []byte) string {
	digest := digestOf(data)
	f.content[digest] = data
	return digest
}

func (f *fakeRunner) Run(_ context.Context, command Command) ([]byte, error) {
	f.calls = append(f.calls, command)
	fail := func(stderr string) ([]byte, error) {
		return nil, &CommandError{Command: command.Name, Stderr: stderr, Err: errors.New("exit status 1")}
	}
	args := command.Args
	last := args[len(args)-1]
	switch command.Name + " " + args[0] {
	case "git rev-parse":
		if strings.HasPrefix(last, "HEAD") {
			return []byte(f.head + "\n"), nil
		}
		return []byte(f.tagged + "\n"), nil
	case "oras login":
		return nil, nil
	case "oras resolve":
		if f.resolveErr != "" {
			return fail(f.resolveErr)
		}
		digest, found := f.tags[last]
		if !found {
			return fail("Error: failed to resolve digest: " + last + ": not found\n")
		}
		return []byte(digest + "\n"), nil
	case "oras push":
		file, mediaType, _ := strings.Cut(last, ":")
		data, err := os.ReadFile(filepath.Join(command.Dir, file))
		if err != nil {
			return nil, err
		}
		manifest, err := json.Marshal(imageManifest{
			ArtifactType: flagValue(args, "--artifact-type"),
			Layers:       []descriptor{{MediaType: mediaType, Digest: f.store(data)}},
		})
		if err != nil {
			return nil, err
		}
		f.tags[args[len(args)-2]] = f.store(manifest)
		return nil, nil
	case "oras manifest", "oras blob":
		_, digest, _ := strings.Cut(last, "@")
		return nil, os.WriteFile(flagValue(args, "--output"), f.content[digest], 0o600)
	case "cosign sign":
		f.signed[last] = true
		return nil, nil
	case "cosign verify":
		if !f.signed[last] {
			return fail("no signatures found")
		}
		return nil, nil
	case "helm package":
		var output bytes.Buffer
		compressed := gzip.NewWriter(&output)
		archive := tar.NewWriter(compressed)
		data := "name: demo\nversion: " + flagValue(args, "--version") + "\n"
		err := errors.Join(
			archive.WriteHeader(&tar.Header{
				Typeflag: tar.TypeReg, Name: "demo/Chart.yaml", Mode: 0o644,
				Size: int64(len(data)), ModTime: f.chartTime,
			}),
			func() error { _, err := io.WriteString(archive, data); return err }(),
			archive.Close(),
			compressed.Close(),
		)
		if err != nil {
			return nil, err
		}
		name := "demo-" + flagValue(args, "--version") + ".tgz"
		return nil, os.WriteFile(filepath.Join(flagValue(args, "--destination"), name), output.Bytes(), 0o600)
	case "helm template":
		return []byte(f.rendered), nil
	}
	return fail("unexpected command")
}

func (f *fakeRunner) count(name, subcommand string) int {
	count := 0
	for _, call := range f.calls {
		if call.Name == name && call.Args[0] == subcommand {
			count++
		}
	}
	return count
}

func writeFile(t *testing.T, file, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func testConfig(t *testing.T, format Format) Config {
	t.Helper()
	workspace, temp := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(workspace, "charts/demo/Chart.yaml"), "name: demo\nversion: 0.0.0\n")
	writeFile(t, filepath.Join(workspace, "bundle/install.yaml"), testManifest)
	writeFile(t, filepath.Join(workspace, "bundle/docs/index.md"), "# demo\n")
	return Config{
		Source:      "charts/demo",
		Bundle:      "bundle",
		Format:      format,
		Tag:         "v1.2.3",
		Ref:         "refs/tags/v1.2.3",
		Workspace:   workspace,
		RunnerTemp:  temp,
		Output:      filepath.Join(temp, "output"),
		Owner:       "Vhco-Pro",
		WorkflowRef: "vhco-pro/demo/.github/workflows/release.yaml@refs/tags/v1.2.3",
		SourceRepo:  "vhco-pro/demo",
		Username:    "tester",
		GitHubToken: testToken,
	}
}

func readOutputs(t *testing.T, file string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	outputs := map[string]string{}
	lines := strings.Split(string(data), "\n")
	for i := 0; i < len(lines); i++ {
		name, delimiter, found := strings.Cut(lines[i], "<<")
		if !found {
			continue
		}
		var value []string
		for i++; i < len(lines) && lines[i] != delimiter; i++ {
			value = append(value, lines[i])
		}
		outputs[name] = strings.Join(value, "\n")
	}
	return outputs
}

func mustRun(t *testing.T, command string, config Config, runner Runner) {
	t.Helper()
	if err := Run(t.Context(), command, config, runner); err != nil {
		t.Fatalf("%s: %v", command, err)
	}
}

func packaged(t *testing.T, config Config, runner Runner) Config {
	t.Helper()
	mustRun(t, "package", config, runner)
	outputs := readOutputs(t, config.Output)
	config.Work, config.Package = outputs["work"], outputs["package"]
	return config
}

func TestReusableWorkflowVerifiesJobIdentity(t *testing.T) {
	runner := newFakeRunner()
	config := packaged(t, testConfig(t, FormatOCI), runner)
	jobRef := "vhco-pro/crossplane-release-workflow/.github/workflows/crossplane.yml@584ed6200bcef6cfea1873316fd3304367cb9375"
	config.WorkflowRef = ConfigFromEnv(func(name string) string {
		return map[string]string{
			"SIGNING_WORKFLOW_REF": jobRef,
			"GITHUB_WORKFLOW_REF":  config.WorkflowRef,
		}[name]
	}).WorkflowRef
	mustRun(t, "publish", config, runner)
	for _, command := range runner.calls {
		if command.Name == "cosign" && command.Args[0] == "verify" {
			if got := flagValue(command.Args, "--certificate-identity"); got != "https://github.com/"+jobRef {
				t.Errorf("signing identity = %q, want the reusable workflow %q", got, jobRef)
			}
			if got := flagValue(command.Args, "--certificate-github-workflow-repository"); got != "vhco-pro/demo" {
				t.Errorf("certificate source repository = %q, want vhco-pro/demo", got)
			}
			if got := flagValue(command.Args, "--certificate-github-workflow-ref"); got != config.Ref {
				t.Errorf("certificate source ref = %q, want %q", got, config.Ref)
			}
			return
		}
	}
	t.Fatal("the published digest was not verified")
}

func TestRawReleaseLifecycle(t *testing.T) {
	runner := newFakeRunner()
	config := packaged(t, testConfig(t, FormatRaw), runner)
	mustRun(t, "publish", config, runner)

	outputs := readOutputs(t, config.Output)
	wantRepository := "ghcr.io/vhco-pro/demo"
	if outputs["repository"] != wantRepository {
		t.Errorf("attestation subject name = %q, want %q", outputs["repository"], wantRepository)
	}
	wantRef := wantRepository + "@" + outputs["digest"]
	if outputs["ref"] != wantRef || !runner.signed[wantRef] {
		t.Fatalf("ref %q was not published and signed", outputs["ref"])
	}
	var names []string
	for file := range strings.SplitSeq(outputs["files"], "\n") {
		if !filepath.IsLocal(file) {
			t.Errorf("asset path %q is not workspace relative", file)
		}
		if _, err := os.Stat(filepath.Join(config.Workspace, file)); err != nil {
			t.Error(err)
		}
		names = append(names, filepath.Base(file))
	}
	want := []string{"demo-v1.2.3.tar.gz", "docs.zip", "install.yaml", "digest.txt", "checksums.txt"}
	if !slices.Equal(names, want) {
		t.Errorf("assets = %v, want %v", names, want)
	}
	for _, call := range runner.calls {
		if strings.Contains(strings.Join(call.Args, " "), testToken) {
			t.Errorf("token exposed in arguments of %s %s", call.Name, call.Args[0])
		}
	}
	if left, _ := filepath.Glob(filepath.Join(config.Work, "auth-*")); len(left) != 0 {
		t.Errorf("credentials left behind: %v", left)
	}

	mustRun(t, "publish", config, runner)
	if pushes, signs := runner.count("oras", "push"), runner.count("cosign", "sign"); pushes != 1 || signs != 1 {
		t.Errorf("rerun: %d pushes and %d signatures, want 1 and 1", pushes, signs)
	}

	mustRun(t, "cleanup", config, runner)
	for _, dir := range []string{config.Work, filepath.Join(config.Workspace, outputs["assets"])} {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still exists", dir)
		}
	}
}

func TestPublishRejectsConflictingVersion(t *testing.T) {
	runner := newFakeRunner()
	first := packaged(t, testConfig(t, FormatOCI), runner)
	mustRun(t, "publish", first, runner)

	second := testConfig(t, FormatOCI)
	writeFile(t, filepath.Join(second.Workspace, "bundle/install.yaml"), testManifest+"data: {changed: \"true\"}\n")
	second = packaged(t, second, runner)
	err := Run(t.Context(), "publish", second, runner)
	if err == nil || !strings.Contains(err.Error(), "different content") {
		t.Fatalf("error = %v, want a conflict", err)
	}
	if runner.count("oras", "push") != 1 {
		t.Error("conflicting version was pushed")
	}
}

func TestPublishDoesNotPushWhenResolveFails(t *testing.T) {
	runner := newFakeRunner()
	config := packaged(t, testConfig(t, FormatOCI), runner)
	runner.resolveErr = "Error: response status code 401: unauthorized"
	if err := Run(t.Context(), "publish", config, runner); err == nil {
		t.Fatal("publish succeeded")
	}
	if runner.count("oras", "push") != 0 {
		t.Error("pushed after an unauthorized resolve")
	}
}

func TestGitHubTokenIsNotSentToOtherRegistries(t *testing.T) {
	runner := newFakeRunner()
	config := testConfig(t, FormatOCI)
	config.Repository = "registry.example.com/team/demo"
	config = packaged(t, config, runner)
	if err := Run(t.Context(), "publish", config, runner); err == nil {
		t.Fatal("publish succeeded without REGISTRY_TOKEN")
	}
	if runner.count("oras", "login") != 0 {
		t.Error("login attempted with the GitHub token")
	}
}

func TestInvalidInputs(t *testing.T) {
	outside := t.TempDir()
	tests := map[string]func(*Config, *fakeRunner){
		"source traversal":   func(c *Config, _ *fakeRunner) { c.Source = "../" },
		"bundle outside":     func(c *Config, _ *fakeRunner) { c.Bundle = outside },
		"repository tag":     func(c *Config, _ *fakeRunner) { c.Repository = "ghcr.io/team/demo:v1" },
		"repository scheme":  func(c *Config, _ *fakeRunner) { c.Repository = "https://ghcr.io/team/demo" },
		"repository no host": func(c *Config, _ *fakeRunner) { c.Repository = "team/demo" },
		"prerelease tag":     func(c *Config, _ *fakeRunner) { c.Tag, c.Ref = "v1.2.3-rc.1", "refs/tags/v1.2.3-rc.1" },
		"ref mismatch":       func(c *Config, _ *fakeRunner) { c.Ref = "refs/heads/main" },
		"commit mismatch":    func(_ *Config, f *fakeRunner) { f.tagged = "def" },
		"format":             func(c *Config, _ *fakeRunner) { c.Format = "zip" },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			config, runner := testConfig(t, FormatOCI), newFakeRunner()
			change(&config, runner)
			if err := Run(t.Context(), "package", config, runner); err == nil {
				t.Fatal("invalid input was accepted")
			}
		})
	}
}

func TestSourceSymlinkCannotEscapeWorkspace(t *testing.T) {
	config := testConfig(t, FormatOCI)
	if err := os.Symlink(t.TempDir(), filepath.Join(config.Workspace, "link")); err != nil {
		t.Skip(err)
	}
	config.Source = "link"
	if err := Run(t.Context(), "package", config, newFakeRunner()); err == nil {
		t.Fatal("escaping symlink was accepted")
	}
}

func TestCleanupRejectsForeignPaths(t *testing.T) {
	config := testConfig(t, FormatOCI)
	victim := filepath.Join(config.RunnerTemp, "other")
	writeFile(t, filepath.Join(victim, "keep"), "")
	for _, work := range []string{
		victim,
		config.RunnerTemp,
		config.RunnerTemp + "/crossplane-cd-1/../other",
		filepath.Join(victim, "crossplane-cd-1"),
	} {
		config.Work = work
		if err := Run(t.Context(), "cleanup", config, nil); err == nil {
			t.Errorf("cleanup accepted %q", work)
		}
	}
	if _, err := os.Stat(filepath.Join(victim, "keep")); err != nil {
		t.Error(err)
	}
}

func TestLayerIsDeterministic(t *testing.T) {
	var packages [2][]byte
	for i := range packages {
		config := packaged(t, testConfig(t, FormatOCI), newFakeRunner())
		data, err := os.ReadFile(config.Package)
		if err != nil {
			t.Fatal(err)
		}
		packages[i] = data
	}
	if !bytes.Equal(packages[0], packages[1]) {
		t.Fatal("identical bundles produced different layers")
	}
	compressed, err := gzip.NewReader(bytes.NewReader(packages[0]))
	if err != nil {
		t.Fatal(err)
	}
	archive := tar.NewReader(compressed)
	header, err := archive.Next()
	if err != nil || header.Name != installFile {
		t.Fatalf("first entry = %v, %v", header, err)
	}
	if data, err := io.ReadAll(archive); err != nil || string(data) != testManifest {
		t.Fatalf("content = %q, %v", data, err)
	}
	if _, err := archive.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("unexpected second entry: %v", err)
	}
}

func TestHelmPackage(t *testing.T) {
	build := func(rendered string, stamp time.Time) ([]byte, error) {
		runner := newFakeRunner()
		runner.rendered, runner.chartTime = rendered, stamp
		config := testConfig(t, FormatHelm)
		if err := Run(t.Context(), "package", config, runner); err != nil {
			return nil, err
		}
		file := readOutputs(t, config.Output)["package"]
		if filepath.Base(file) != "demo-1.2.3.tgz" {
			t.Errorf("package = %q", file)
		}
		return os.ReadFile(file)
	}
	reordered := "# Source: demo\nkind: ConfigMap\napiVersion: v1\nmetadata: {name: demo}\n"
	first, err := build(reordered, time.Unix(1000, 0))
	if err != nil {
		t.Fatal(err)
	}
	second, err := build(testManifest, time.Unix(2000, 0))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Error("chart depends on the packaging time")
	}
	if _, err := build(strings.Replace(testManifest, "demo", "other", 1), time.Unix(0, 0)); err == nil {
		t.Error("chart that renders different manifests was accepted")
	}
}

func TestHelmChartNameMustMatchRepository(t *testing.T) {
	config := testConfig(t, FormatHelm)
	config.Repository = "ghcr.io/vhco-pro/other"
	err := Run(t.Context(), "package", config, newFakeRunner())
	if err == nil || !strings.Contains(err.Error(), "does not match repository") {
		t.Fatalf("error = %v", err)
	}
}

func TestCompareManifests(t *testing.T) {
	a := "kind: A\nvalue: 1\n---\n# empty\n---\nkind: B\n"
	if err := compareManifests([]byte(a), []byte("kind: B\n---\nvalue: 1\nkind: A\n")); err != nil {
		t.Error(err)
	}
	if err := compareManifests([]byte(a), []byte("kind: B\n---\nvalue: \"1\"\nkind: A\n")); err == nil {
		t.Error("string and integer values compared equal")
	}
	if err := compareManifests([]byte("kind: A\n"), []byte("kind: A\n---\nkind: A\n")); err == nil {
		t.Error("different document counts compared equal")
	}
}

func TestXpkgFunctionsBecomeDependencies(t *testing.T) {
	metadata := `apiVersion: meta.pkg.crossplane.io/v1
kind: Configuration
metadata:
  name: demo
spec:
  dependsOn:
  - apiVersion: pkg.crossplane.io/v1
    kind: Function
    package: xpkg.crossplane.io/contrib/function-a
    version: ">=v0.1.0"
`
	dependencies, err := configurationFunctions([]byte(metadata))
	if err != nil {
		t.Fatal(err)
	}
	install := `apiVersion: pkg.crossplane.io/v1
kind: Function
metadata:
  name: function-a
spec:
  package: xpkg.crossplane.io/contrib/function-a:v0.1.0
---
apiVersion: apiextensions.crossplane.io/v1
kind: Composition
metadata:
  name: demo
`
	documents, err := decodeDocuments([]byte(install))
	if err != nil {
		t.Fatal(err)
	}
	output, err := withoutFunctions(documents, dependencies)
	if err != nil {
		t.Fatal(err)
	}
	if text := string(output); strings.Contains(text, "kind: Function") || !strings.Contains(text, "kind: Composition") {
		t.Errorf("filtered manifests:\n%s", text)
	}
	if _, err := withoutFunctions(documents, nil); err == nil {
		t.Error("undeclared Function dependency was accepted")
	}
	if _, err := configurationFunctions([]byte(strings.Replace(metadata, "kind: Configuration", "kind: Provider", 1))); err == nil {
		t.Error("non-Configuration metadata was accepted")
	}
}

// Set CROSSPLANE_CD_TEST_REGISTRY=localhost:5000 to run against a disposable
// local registry. No credentials or signatures are involved.
func TestLoopbackRegistry(t *testing.T) {
	host := os.Getenv("CROSSPLANE_CD_TEST_REGISTRY")
	if host == "" {
		t.Skip("CROSSPLANE_CD_TEST_REGISTRY is not set")
	}
	if host != "localhost" && !strings.HasPrefix(host, "localhost:") {
		t.Fatalf("refusing non-loopback registry %q", host)
	}
	if _, err := exec.LookPath("oras"); err != nil {
		t.Skip(err)
	}
	config := packaged(t, testConfig(t, FormatOCI), newFakeRunner())
	registry, err := NewRegistry(ExecRunner{}, config.Work)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registry.Close() }()
	request := PushRequest{
		Format:     FormatOCI,
		Repository: host + "/crossplane-cd-test/run-" + time.Now().UTC().Format("20060102150405"),
		Tag:        config.Tag,
		Package:    config.Package,
	}
	first, err := registry.PushPackage(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	second, err := registry.PushPackage(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if first.Reused || !second.Reused || first.Digest != second.Digest {
		t.Errorf("first = %+v, second = %+v", first, second)
	}
}
