package cd

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	artifactType    = "application/vnd.vhco.crossplane.manifests.v1"
	layerMediaType  = "application/vnd.oci.image.layer.v1.tar+gzip"
	helmConfigType  = "application/vnd.cncf.helm.config.v1+json"
	helmContentType = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"
	oidcIssuer      = "https://token.actions.githubusercontent.com"
)

var (
	digestPattern   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	notFoundPattern = regexp.MustCompile(`(?mi)(: not found\s*$|manifest[ _]unknown|name[ _]unknown)`)
)

// Registry drives the registry CLIs with an isolated credential file.
// Without Login it works anonymously, for example against localhost:5000.
type Registry struct {
	runner Runner
	work   string
	auth   string
}

// PushRequest names a package file and its destination.
type PushRequest struct {
	Format     Format
	Repository string
	Tag        string
	Package    string
}

// Published identifies the verified registry version.
type Published struct {
	Digest string
	Reused bool
}

type descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
}

type imageManifest struct {
	ArtifactType string       `json:"artifactType"`
	Config       descriptor   `json:"config"`
	Layers       []descriptor `json:"layers"`
}

type imageConfig struct {
	RootFS struct {
		DiffIDs []string `json:"diff_ids"`
	} `json:"rootfs"`
}

// NewRegistry creates an empty credential file below work. Call Close to delete it.
func NewRegistry(runner Runner, work string) (*Registry, error) {
	auth, err := os.MkdirTemp(work, "auth-")
	if err != nil {
		return nil, err
	}
	registry := &Registry{runner: runner, work: work, auth: auth}
	if err := os.WriteFile(registry.configFile(), []byte("{}"), 0o600); err != nil {
		return nil, errors.Join(err, registry.Close())
	}
	return registry, nil
}

func (r *Registry) Close() error { return os.RemoveAll(r.auth) }

func (r *Registry) configFile() string { return filepath.Join(r.auth, "config.json") }

func (r *Registry) run(ctx context.Context, command Command) ([]byte, error) {
	command.Env = append(command.Env,
		"DOCKER_CONFIG="+r.auth,
		"HELM_REGISTRY_CONFIG="+r.configFile(),
	)
	return r.runner.Run(ctx, command)
}

// Login passes the token on stdin and stores it only in the temporary config.
func (r *Registry) Login(ctx context.Context, host, username, token string) error {
	if username == "" || token == "" {
		return fmt.Errorf("REGISTRY_USERNAME and REGISTRY_TOKEN are required for %s", host)
	}
	_, err := r.run(ctx, Command{
		Name: "oras",
		Args: []string{
			"login", "--registry-config", r.configFile(),
			"--username", username, "--password-stdin", host,
		},
		Stdin: token,
	})
	return err
}

// PushPackage publishes a version once. An existing version is reused when its
// payload is identical and is an error otherwise.
func (r *Registry) PushPackage(ctx context.Context, request PushRequest) (Published, error) {
	want, err := localPayload(request.Format, request.Package)
	if err != nil {
		return Published{}, fmt.Errorf("read package: %w", err)
	}
	ref := request.Repository + ":" + registryTag(request.Format, request.Tag)
	digest, found, err := r.resolve(ctx, ref)
	if err != nil {
		return Published{}, err
	}
	if !found {
		if err := r.push(ctx, request, ref); err != nil {
			return Published{}, err
		}
		if digest, _, err = r.resolve(ctx, ref); err != nil {
			return Published{}, err
		}
		if digest == "" {
			return Published{}, fmt.Errorf("%s is missing after push", ref)
		}
	}
	got, err := r.remotePayload(ctx, request.Format, request.Repository, digest)
	if err != nil {
		return Published{}, fmt.Errorf("verify %s@%s: %w", ref, digest, err)
	}
	if !slices.Equal(got, want) {
		return Published{}, fmt.Errorf("%s already holds different content (%s): registry payload %v, local payload %v",
			ref, digest, got, want)
	}
	return Published{Digest: digest, Reused: found}, nil
}

func (r *Registry) push(ctx context.Context, request PushRequest, ref string) error {
	var command Command
	switch request.Format {
	case FormatHelm:
		command = Command{Name: "helm", Args: []string{
			"push", request.Package, "oci://" + path.Dir(request.Repository),
		}}
	case FormatOCI, FormatRaw:
		command = Command{
			Name: "oras",
			Dir:  filepath.Dir(request.Package),
			Args: []string{
				"push", "--registry-config", r.configFile(),
				"--artifact-type", artifactType,
				// A fixed creation time keeps the manifest digest reproducible.
				"--annotation", "org.opencontainers.image.created=1970-01-01T00:00:00Z",
				ref, filepath.Base(request.Package) + ":" + layerMediaType,
			},
		}
	case FormatXpkg:
		command = Command{Name: "crossplane", Args: []string{
			"xpkg", "push", "--package-files", request.Package, ref,
		}}
	default:
		return fmt.Errorf("unsupported format %q", request.Format)
	}
	_, err := r.run(ctx, command)
	return err
}

// resolve reports a missing version only on an explicit registry answer, so
// that an authentication or network failure never leads to a push.
func (r *Registry) resolve(ctx context.Context, ref string) (string, bool, error) {
	output, err := r.run(ctx, Command{Name: "oras", Args: []string{
		"resolve", "--registry-config", r.configFile(), ref,
	}})
	if err != nil {
		var failure *CommandError
		if errors.As(err, &failure) && notFoundPattern.MatchString(failure.Stderr) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("resolve %s: %w", ref, err)
	}
	digest := strings.TrimSpace(string(output))
	if !digestPattern.MatchString(digest) {
		return "", false, fmt.Errorf("resolve %s: unexpected digest %q", ref, digest)
	}
	return digest, true, nil
}

// fetch downloads content by digest and verifies what was received.
func (r *Registry) fetch(ctx context.Context, kind, repository, digest string) ([]byte, error) {
	if !digestPattern.MatchString(digest) {
		return nil, fmt.Errorf("invalid %s digest %q", kind, digest)
	}
	dir, err := os.MkdirTemp(r.work, "download-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	file := filepath.Join(dir, "content")
	if _, err := r.run(ctx, Command{Name: "oras", Args: []string{
		kind, "fetch", "--registry-config", r.configFile(),
		"--output", file, repository + "@" + digest,
	}}); err != nil {
		return nil, err
	}
	data, err := readRegular(file)
	if err != nil {
		return nil, err
	}
	if actual := digestOf(data); actual != digest {
		return nil, fmt.Errorf("downloaded %s has digest %s, want %s", kind, actual, digest)
	}
	return data, nil
}

// remotePayload downloads a version and returns the digests that localPayload
// yields for the same package.
func (r *Registry) remotePayload(ctx context.Context, format Format, repository, digest string) ([]string, error) {
	data, err := r.fetch(ctx, "manifest", repository, digest)
	if err != nil {
		return nil, err
	}
	var manifest imageManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	if len(manifest.Layers) == 0 {
		return nil, errors.New("manifest has no layers")
	}
	if format == FormatXpkg {
		return r.remoteDiffIDs(ctx, repository, manifest)
	}

	wantLayer, actualType, wantType := layerMediaType, manifest.ArtifactType, artifactType
	if format == FormatHelm {
		wantLayer, actualType, wantType = helmContentType, manifest.Config.MediaType, helmConfigType
	}
	if actualType != wantType || len(manifest.Layers) != 1 || manifest.Layers[0].MediaType != wantLayer {
		return nil, fmt.Errorf("registry version is not a single layer %s artifact", format)
	}
	layer, err := r.fetch(ctx, "blob", repository, manifest.Layers[0].Digest)
	if err != nil {
		return nil, err
	}
	return []string{digestOf(layer)}, nil
}

func (r *Registry) remoteDiffIDs(ctx context.Context, repository string, manifest imageManifest) ([]string, error) {
	config, err := r.fetch(ctx, "blob", repository, manifest.Config.Digest)
	if err != nil {
		return nil, err
	}
	var layers [][]byte
	for _, layer := range manifest.Layers {
		data, err := r.fetch(ctx, "blob", repository, layer.Digest)
		if err != nil {
			return nil, err
		}
		layers = append(layers, data)
	}
	return verifiedDiffIDs(config, layers)
}

// localPayload identifies package content. Pushing an xpkg rewrites its manifest
// and may recompress layers, so xpkg content is compared by uncompressed layer.
func localPayload(format Format, file string) ([]string, error) {
	data, err := readRegular(file)
	if err != nil {
		return nil, err
	}
	if format != FormatXpkg {
		return []string{digestOf(data)}, nil
	}
	entries := map[string][]byte{}
	archive := tar.NewReader(bytes.NewReader(data))
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if entries[header.Name], err = io.ReadAll(archive); err != nil {
			return nil, err
		}
	}
	var images []struct {
		Config string   `json:"Config"`
		Layers []string `json:"Layers"`
	}
	if err := json.Unmarshal(entries["manifest.json"], &images); err != nil {
		return nil, fmt.Errorf("xpkg manifest.json: %w", err)
	}
	if len(images) != 1 || len(images[0].Layers) == 0 {
		return nil, errors.New("xpkg must contain exactly one image with layers")
	}
	var layers [][]byte
	for _, name := range images[0].Layers {
		layer, found := entries[name]
		if !found {
			return nil, fmt.Errorf("xpkg layer %q is missing", name)
		}
		layers = append(layers, layer)
	}
	return verifiedDiffIDs(entries[images[0].Config], layers)
}

func verifiedDiffIDs(config []byte, layers [][]byte) ([]string, error) {
	var parsed imageConfig
	if err := json.Unmarshal(config, &parsed); err != nil {
		return nil, fmt.Errorf("image config: %w", err)
	}
	var actual []string
	for _, layer := range layers {
		if bytes.HasPrefix(layer, []byte{0x1f, 0x8b}) {
			reader, err := gzip.NewReader(bytes.NewReader(layer))
			if err != nil {
				return nil, err
			}
			if layer, err = io.ReadAll(reader); err != nil {
				return nil, err
			}
		}
		actual = append(actual, digestOf(layer))
	}
	if !slices.Equal(actual, parsed.RootFS.DiffIDs) {
		return nil, fmt.Errorf("layers %v do not match image config %v", actual, parsed.RootFS.DiffIDs)
	}
	return actual, nil
}

func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// SignAndVerify signs a digest reference keylessly and verifies the signer. A
// reused version that already carries a valid signature is not signed again.
func (r *Registry) SignAndVerify(ctx context.Context, ref, identity, sourceRepo, sourceRef string, reused bool) error {
	verify := Command{Name: "cosign", Args: []string{
		"verify",
		"--certificate-identity", identity,
		"--certificate-oidc-issuer", oidcIssuer,
		"--certificate-github-workflow-repository", sourceRepo,
		"--certificate-github-workflow-ref", sourceRef,
		ref,
	}}
	if reused {
		if _, err := r.run(ctx, verify); err == nil {
			return nil
		}
	}
	if _, err := r.run(ctx, Command{Name: "cosign", Args: []string{"sign", "--yes", ref}}); err != nil {
		return err
	}
	_, err := r.run(ctx, verify)
	return err
}
