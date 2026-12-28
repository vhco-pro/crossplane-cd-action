// Package cd packages a validated Crossplane bundle and publishes it to an OCI registry.
package cd

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

type Format string

const (
	FormatHelm Format = "helm"
	FormatOCI  Format = "oci"
	FormatRaw  Format = "raw"
	FormatXpkg Format = "xpkg"
)

const (
	workPrefix      = "crossplane-cd-"
	defaultRegistry = "ghcr.io"
	installFile     = "install.yaml"
	docsArchive     = "docs.zip"
)

var (
	tagPattern       = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	hostPattern      = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]{1,5})?$`)
	componentPattern = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*$`)
	repositorySlug   = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	workflowPattern  = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/\.github/workflows/[^@\s]+@(?:refs/\S+|[0-9a-f]{40})$`)
)

// Command is one external process. Secrets belong in Stdin, never in Args.
type Command struct {
	Name  string
	Args  []string
	Dir   string
	Stdin string
	Env   []string
}

// Runner executes a command and returns its standard output.
type Runner interface {
	Run(ctx context.Context, command Command) ([]byte, error)
}

// CommandError carries stderr so that callers can classify a failure.
type CommandError struct {
	Command string
	Stderr  string
	Err     error
}

func (e *CommandError) Error() string {
	return fmt.Sprintf("%s: %v: %s", e.Command, e.Err, strings.TrimSpace(e.Stderr))
}

func (e *CommandError) Unwrap() error { return e.Err }

// ExecRunner runs commands found on PATH.
type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, command Command) ([]byte, error) {
	cmd := exec.CommandContext(ctx, command.Name, command.Args...)
	cmd.Dir = command.Dir
	cmd.Stdin = strings.NewReader(command.Stdin)
	// Registry credentials reach child processes only through the temporary config.
	env := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return slices.Contains([]string{"REGISTRY_TOKEN", "GITHUB_TOKEN", "GH_TOKEN"}, name)
	})
	cmd.Env = append(env, command.Env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		label := command.Name
		if len(command.Args) > 0 {
			label += " " + command.Args[0]
		}
		return nil, &CommandError{Command: label, Stderr: stderr.String(), Err: err}
	}
	return stdout.Bytes(), nil
}

// Config holds the raw inputs of the action.
type Config struct {
	Source      string
	Bundle      string
	Format      Format
	Repository  string
	Tag         string
	Ref         string
	Workspace   string
	RunnerTemp  string
	Output      string
	Owner       string
	WorkflowRef string
	SourceRepo  string
	Username    string
	Token       string
	GitHubToken string
	Work        string
	Package     string
}

// ConfigFromEnv reads the inputs. REGISTRY_USERNAME and REGISTRY_TOKEN hold the
// registry credentials; GITHUB_ACTOR and GITHUB_TOKEN are the ghcr.io fallback.
func ConfigFromEnv(getenv func(string) string) Config {
	username := getenv("REGISTRY_USERNAME")
	if username == "" {
		username = getenv("GITHUB_ACTOR")
	}
	return Config{
		Source:      getenv("SOURCE"),
		Bundle:      getenv("BUNDLE"),
		Format:      Format(getenv("FORMAT")),
		Repository:  getenv("REPOSITORY"),
		Tag:         getenv("TAG"),
		Ref:         getenv("GITHUB_REF"),
		Workspace:   getenv("GITHUB_WORKSPACE"),
		RunnerTemp:  getenv("RUNNER_TEMP"),
		Output:      getenv("GITHUB_OUTPUT"),
		Owner:       getenv("GITHUB_REPOSITORY_OWNER"),
		WorkflowRef: cmp.Or(getenv("SIGNING_WORKFLOW_REF"), getenv("GITHUB_WORKFLOW_REF")),
		SourceRepo:  getenv("GITHUB_REPOSITORY"),
		Username:    username,
		Token:       getenv("REGISTRY_TOKEN"),
		GitHubToken: getenv("GITHUB_TOKEN"),
		Work:        getenv("WORK"),
		Package:     getenv("PACKAGE"),
	}
}

// Run executes one of the package, publish and cleanup commands.
func Run(ctx context.Context, command string, config Config, runner Runner) error {
	var action func(context.Context, Config, Runner) error
	switch command {
	case "package":
		action = runPackage
	case "publish":
		action = runPublish
	case "cleanup":
		return runCleanup(config)
	default:
		return fmt.Errorf("unknown command %q: want package, publish or cleanup", command)
	}
	if err := config.resolveRoots(); err != nil {
		return err
	}
	if err := config.resolveRelease(); err != nil {
		return err
	}
	if err := verifyCheckout(ctx, runner, config.Workspace, config.Tag); err != nil {
		return err
	}
	return action(ctx, config, runner)
}

func runPackage(ctx context.Context, config Config, runner Runner) (err error) {
	bundle, err := resolveWithin("BUNDLE", config.Bundle, config.Workspace, config.Workspace, config.RunnerTemp)
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp(config.RunnerTemp, workPrefix)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(work))
		}
	}()
	file, err := PackageBundle(ctx, runner, PackageRequest{
		Format: config.Format,
		Name:   path.Base(config.Repository),
		Tag:    config.Tag,
		Source: config.Source,
		Bundle: bundle,
		Work:   work,
	})
	if err != nil {
		return err
	}
	return writeOutputs(config.Output, [][2]string{{"work", work}, {"package", file}})
}

func runPublish(ctx context.Context, config Config, runner Runner) (err error) {
	identity, err := workflowIdentity(config.WorkflowRef)
	if err != nil {
		return err
	}
	if !repositorySlug.MatchString(config.SourceRepo) {
		return fmt.Errorf("GITHUB_REPOSITORY %q must name the source owner and repository", config.SourceRepo)
	}
	work, err := workPath(config.RunnerTemp, config.Work)
	if err != nil {
		return err
	}
	if err := requireDir("WORK", work); err != nil {
		return err
	}
	name := path.Base(config.Repository)
	file := packagePath(work, config.Format, name, config.Tag)
	if filepath.Clean(config.Package) != file {
		return fmt.Errorf("PACKAGE %q is not the package built in WORK (%q)", config.Package, file)
	}

	host, _, _ := strings.Cut(config.Repository, "/")
	token := config.Token
	// The GitHub token must never be offered to a third-party registry.
	if token == "" && host == defaultRegistry {
		token = config.GitHubToken
	}
	registry, err := NewRegistry(runner, work)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, registry.Close()) }()
	if err := registry.Login(ctx, host, config.Username, token); err != nil {
		return err
	}
	published, err := registry.PushPackage(ctx, PushRequest{
		Format:     config.Format,
		Repository: config.Repository,
		Tag:        config.Tag,
		Package:    file,
	})
	if err != nil {
		return err
	}
	ref := config.Repository + "@" + published.Digest
	if err := registry.SignAndVerify(ctx, ref, identity, config.SourceRepo, config.Ref, published.Reused); err != nil {
		return err
	}
	assets, files, err := writeAssets(config.Workspace, work, config.Format, file, ref)
	if err != nil {
		return err
	}
	return writeOutputs(config.Output, [][2]string{
		{"digest", published.Digest},
		{"ref", ref},
		{"repository", config.Repository},
		{"files", strings.Join(files, "\n")},
		{"assets", assets},
	})
}

// runCleanup removes only the directories derived from a well-formed WORK path.
func runCleanup(config Config) error {
	if config.Work == "" {
		return nil
	}
	if err := config.resolveRoots(); err != nil {
		return err
	}
	work, err := workPath(config.RunnerTemp, config.Work)
	if err != nil {
		return err
	}
	return errors.Join(
		removeWithin(config.RunnerTemp, filepath.Base(work)),
		removeWithin(config.Workspace, assetsDir(work)),
	)
}

func removeWithin(parent, name string) error {
	root, err := os.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return root.RemoveAll(name)
}

func (c *Config) resolveRoots() error {
	for _, root := range []struct {
		name  string
		value *string
	}{{"GITHUB_WORKSPACE", &c.Workspace}, {"RUNNER_TEMP", &c.RunnerTemp}} {
		if !filepath.IsAbs(*root.value) {
			return fmt.Errorf("%s must be an absolute path", root.name)
		}
		resolved, err := filepath.EvalSymlinks(*root.value)
		if err != nil {
			return fmt.Errorf("%s: %w", root.name, err)
		}
		if err := requireDir(root.name, resolved); err != nil {
			return err
		}
		*root.value = resolved
	}
	return nil
}

func (c *Config) resolveRelease() error {
	switch c.Format {
	case FormatHelm, FormatOCI, FormatRaw, FormatXpkg:
	default:
		return fmt.Errorf("FORMAT %q must be helm, oci, raw or xpkg", c.Format)
	}
	if !tagPattern.MatchString(c.Tag) {
		return fmt.Errorf("TAG %q must have the form vX.Y.Z", c.Tag)
	}
	if c.Ref != "refs/tags/"+c.Tag {
		return fmt.Errorf("GITHUB_REF %q does not match TAG %q", c.Ref, c.Tag)
	}
	if c.Output == "" {
		return errors.New("GITHUB_OUTPUT is required")
	}
	source, err := resolveWithin("SOURCE", c.Source, c.Workspace, c.Workspace)
	if err != nil {
		return err
	}
	c.Source = source
	if c.Repository == "" {
		if c.Owner == "" {
			return errors.New("GITHUB_REPOSITORY_OWNER is required when REPOSITORY is blank")
		}
		c.Repository = strings.ToLower(defaultRegistry + "/" + c.Owner + "/" + filepath.Base(source))
	}
	return validateRepository(c.Repository)
}

func validateRepository(repository string) error {
	host, name, found := strings.Cut(repository, "/")
	valid := found && hostPattern.MatchString(host) &&
		(strings.ContainsAny(host, ".:") || host == "localhost")
	for component := range strings.SplitSeq(name, "/") {
		valid = valid && componentPattern.MatchString(component)
	}
	if !valid {
		return fmt.Errorf("REPOSITORY %q must be a registry host and path without scheme, tag or digest", repository)
	}
	return nil
}

// resolveWithin follows symlinks and requires the result to stay below a root.
func resolveWithin(name, value, base string, roots ...string) (string, error) {
	if value == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	if !filepath.IsAbs(value) {
		value = filepath.Join(base, value)
	}
	resolved, err := filepath.EvalSymlinks(value)
	if err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	for _, root := range roots {
		if relative, err := filepath.Rel(root, resolved); err == nil && filepath.IsLocal(relative) {
			return resolved, requireDir(name, resolved)
		}
	}
	return "", fmt.Errorf("%s %q is outside the permitted directories", name, value)
}

func requireDir(name, dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s %q is not a directory", name, dir)
	}
	return nil
}

// workPath accepts only a direct child of temp that this tool could have created.
func workPath(temp, work string) (string, error) {
	clean := filepath.Clean(work)
	base := filepath.Base(clean)
	if filepath.Dir(clean) != temp || !strings.HasPrefix(base, workPrefix) || base == workPrefix {
		return "", fmt.Errorf("WORK %q is not a work directory below RUNNER_TEMP", work)
	}
	return clean, nil
}

func assetsDir(work string) string { return "." + filepath.Base(work) }

func verifyCheckout(ctx context.Context, runner Runner, workspace, tag string) error {
	var commits [2]string
	for i, revision := range []string{"HEAD^{commit}", "refs/tags/" + tag + "^{commit}"} {
		output, err := runner.Run(ctx, Command{
			Name: "git",
			Args: []string{"rev-parse", "--verify", revision},
			Dir:  workspace,
		})
		if err != nil {
			return fmt.Errorf("resolve %s: %w", revision, err)
		}
		commits[i] = strings.TrimSpace(string(output))
	}
	if commits[0] == "" || commits[0] != commits[1] {
		return fmt.Errorf("checked out commit %q is not the commit of tag %s (%q)", commits[0], tag, commits[1])
	}
	return nil
}

func workflowIdentity(workflowRef string) (string, error) {
	if !workflowPattern.MatchString(workflowRef) {
		return "", fmt.Errorf("%q is not a valid signing workflow ref", workflowRef)
	}
	return "https://github.com/" + workflowRef, nil
}

// writeAssets collects the release files below the workspace and returns the
// directory and file paths relative to it.
func writeAssets(workspace, work string, format Format, pkg, ref string) (string, []string, error) {
	type asset struct {
		name string
		data []byte
	}
	var assets []asset
	sources := []string{pkg, filepath.Join(work, docsArchive)}
	if format == FormatRaw {
		sources = append(sources, filepath.Join(work, installFile))
	}
	for _, source := range sources {
		data, err := readRegular(source)
		if err != nil {
			return "", nil, err
		}
		assets = append(assets, asset{filepath.Base(source), data})
	}
	assets = append(assets, asset{"digest.txt", []byte(ref + "\n")})
	var checksums strings.Builder
	for _, item := range assets {
		sum := sha256.Sum256(item.data)
		fmt.Fprintf(&checksums, "%s  %s\n", hex.EncodeToString(sum[:]), item.name)
	}
	assets = append(assets, asset{"checksums.txt", []byte(checksums.String())})

	root, err := os.OpenRoot(workspace)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = root.Close() }()
	dir := assetsDir(work)
	if err := root.RemoveAll(dir); err != nil {
		return "", nil, err
	}
	if err := root.Mkdir(dir, 0o755); err != nil {
		return "", nil, err
	}
	var files []string
	for _, item := range assets {
		file := path.Join(dir, item.name)
		if err := root.WriteFile(file, item.data, 0o644); err != nil {
			return "", nil, err
		}
		files = append(files, file)
	}
	return dir, files, nil
}

func writeOutputs(file string, outputs [][2]string) (err error) {
	delimiter := "EOF_" + rand.Text()
	var text strings.Builder
	for _, output := range outputs {
		fmt.Fprintf(&text, "%s<<%s\n%s\n%s\n", output[0], delimiter, output[1], delimiter)
	}
	handle, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, handle.Close()) }()
	_, err = handle.WriteString(text.String())
	return err
}

func readRegular(file string) ([]byte, error) {
	info, err := os.Lstat(file)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, &fs.PathError{Op: "read", Path: file, Err: errors.New("not a regular file")}
	}
	return os.ReadFile(file)
}
