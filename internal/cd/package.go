package cd

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// PackageRequest describes one package build. Work must be an existing, empty directory.
type PackageRequest struct {
	Format Format
	Name   string
	Tag    string
	Source string
	Bundle string
	Work   string
}

type archiveFile struct {
	name string
	mode int64
	data []byte
}

// PackageBundle snapshots the bundle into Work and builds the package there.
// It needs no credentials and no network access of its own.
func PackageBundle(ctx context.Context, runner Runner, request PackageRequest) (string, error) {
	install, err := readRegular(filepath.Join(request.Bundle, installFile))
	if err != nil {
		return "", fmt.Errorf("bundle: %w", err)
	}
	documents, err := decodeDocuments(install)
	if err != nil {
		return "", fmt.Errorf("bundle %s: %w", installFile, err)
	}
	if len(documents) == 0 {
		return "", fmt.Errorf("bundle %s contains no manifests", installFile)
	}
	docs, err := zipDirectory(filepath.Join(request.Bundle, "docs"))
	if err != nil {
		return "", fmt.Errorf("bundle docs: %w", err)
	}
	if err := os.WriteFile(filepath.Join(request.Work, installFile), install, 0o644); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(request.Work, docsArchive), docs, 0o644); err != nil {
		return "", err
	}
	output := packagePath(request.Work, request.Format, request.Name, request.Tag)
	if err := os.Mkdir(filepath.Dir(output), 0o755); err != nil {
		return "", err
	}

	switch request.Format {
	case FormatHelm:
		err = packageHelm(ctx, runner, request, install, output)
	case FormatOCI, FormatRaw:
		err = packageLayer(install, output)
	case FormatXpkg:
		err = packageXpkg(ctx, runner, request, documents, output)
	default:
		err = fmt.Errorf("unsupported format %q", request.Format)
	}
	if err != nil {
		return "", err
	}
	if _, err := readRegular(output); err != nil {
		return "", fmt.Errorf("package was not produced: %w", err)
	}
	return output, nil
}

func packagePath(work string, format Format, name, tag string) string {
	file := name + "-" + tag + ".tar.gz"
	switch format {
	case FormatHelm:
		file = name + "-" + registryTag(format, tag) + ".tgz"
	case FormatXpkg:
		file = name + "-" + tag + ".xpkg"
	}
	return filepath.Join(work, "package", file)
}

// registryTag drops the v prefix for Helm, which tags charts with their version.
func registryTag(format Format, tag string) string {
	if format == FormatHelm {
		return strings.TrimPrefix(tag, "v")
	}
	return tag
}

func packageLayer(install []byte, output string) error {
	data, err := writeTarGz([]archiveFile{{name: installFile, mode: 0o644, data: install}})
	if err != nil {
		return err
	}
	return os.WriteFile(output, data, 0o644)
}

func packageHelm(ctx context.Context, runner Runner, request PackageRequest, install []byte, output string) error {
	data, err := readRegular(filepath.Join(request.Source, "Chart.yaml"))
	if err != nil {
		return fmt.Errorf("helm source: %w", err)
	}
	var chart struct {
		Name string `yaml:"name"`
	}
	if err := yaml.Unmarshal(data, &chart); err != nil {
		return fmt.Errorf("chart metadata: %w", err)
	}
	if chart.Name != request.Name {
		return fmt.Errorf("chart name %q does not match repository name %q", chart.Name, request.Name)
	}
	if _, err := runner.Run(ctx, Command{Name: "helm", Args: []string{
		"package", request.Source,
		"--version", registryTag(FormatHelm, request.Tag),
		"--destination", filepath.Dir(output),
	}}); err != nil {
		return err
	}
	// Helm stamps entries with the current time; without this a rerun of the
	// same release would look like a conflicting version.
	if err := normalizeTarGz(output); err != nil {
		return fmt.Errorf("normalize chart: %w", err)
	}
	rendered, err := runner.Run(ctx, Command{Name: "helm", Args: []string{
		"template", chart.Name, output, "--include-crds",
	}})
	if err != nil {
		return err
	}
	if err := compareManifests(rendered, install); err != nil {
		return fmt.Errorf("chart does not render the bundle: %w", err)
	}
	return nil
}

func packageXpkg(ctx context.Context, runner Runner, request PackageRequest, documents []*yaml.Node, output string) error {
	metadata, err := readRegular(filepath.Join(request.Source, "crossplane.yaml"))
	if err != nil {
		return fmt.Errorf("xpkg source: %w", err)
	}
	dependencies, err := configurationFunctions(metadata)
	if err != nil {
		return fmt.Errorf("crossplane.yaml: %w", err)
	}
	manifests, err := withoutFunctions(documents, dependencies)
	if err != nil {
		return err
	}
	root := filepath.Join(request.Work, "xpkg", "root")
	examples := filepath.Join(request.Work, "xpkg", "examples")
	for _, dir := range []string{root, examples} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(root, "crossplane.yaml"), metadata, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, installFile), manifests, 0o644); err != nil {
		return err
	}
	_, err = runner.Run(ctx, Command{Name: "crossplane", Args: []string{
		"xpkg", "build",
		"--package-root=" + root,
		"--package-file=" + output,
		"--examples-root=" + examples,
	}})
	return err
}

// configurationFunctions validates Configuration metadata and returns the
// repositories of the Functions it depends on.
func configurationFunctions(data []byte) ([]string, error) {
	documents, err := decodeDocuments(data)
	if err != nil {
		return nil, err
	}
	if len(documents) != 1 {
		return nil, fmt.Errorf("want exactly one document, got %d", len(documents))
	}
	var metadata struct {
		APIVersion string `yaml:"apiVersion"`
		Kind       string `yaml:"kind"`
		Metadata   struct {
			Name string `yaml:"name"`
		} `yaml:"metadata"`
		Spec struct {
			DependsOn []struct {
				Kind     string `yaml:"kind"`
				Package  string `yaml:"package"`
				Function string `yaml:"function"`
			} `yaml:"dependsOn"`
		} `yaml:"spec"`
	}
	if err := documents[0].Decode(&metadata); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(metadata.APIVersion, "meta.pkg.crossplane.io/") ||
		metadata.Kind != "Configuration" || metadata.Metadata.Name == "" {
		return nil, errors.New("want a named meta.pkg.crossplane.io Configuration")
	}
	var functions []string
	for _, dependency := range metadata.Spec.DependsOn {
		if dependency.Function != "" {
			functions = append(functions, packageRepository(dependency.Function))
		} else if dependency.Kind == "Function" {
			functions = append(functions, packageRepository(dependency.Package))
		}
	}
	return functions, nil
}

// withoutFunctions drops Function installs, each of which must be a declared dependency.
func withoutFunctions(documents []*yaml.Node, dependencies []string) ([]byte, error) {
	var output bytes.Buffer
	encoder := yaml.NewEncoder(&output)
	encoder.SetIndent(2)
	kept := 0
	for _, document := range documents {
		var resource struct {
			APIVersion string `yaml:"apiVersion"`
			Kind       string `yaml:"kind"`
			Spec       struct {
				Package string `yaml:"package"`
			} `yaml:"spec"`
		}
		// Unrelated kinds may use another type for spec.package.
		var header struct {
			APIVersion string `yaml:"apiVersion"`
			Kind       string `yaml:"kind"`
		}
		if err := document.Decode(&header); err != nil {
			return nil, err
		}
		if strings.HasPrefix(header.APIVersion, "pkg.crossplane.io/") && header.Kind == "Function" {
			if err := document.Decode(&resource); err != nil {
				return nil, err
			}
			if !slices.Contains(dependencies, packageRepository(resource.Spec.Package)) {
				return nil, fmt.Errorf("function package %q is not in spec.dependsOn of crossplane.yaml", resource.Spec.Package)
			}
			continue
		}
		if err := encoder.Encode(document); err != nil {
			return nil, err
		}
		kept++
	}
	if err := encoder.Close(); err != nil {
		return nil, err
	}
	if kept == 0 {
		return nil, errors.New("no manifests remain after excluding Functions")
	}
	return output.Bytes(), nil
}

func packageRepository(reference string) string {
	reference, _, _ = strings.Cut(reference, "@")
	if colon := strings.LastIndex(reference, ":"); colon > strings.LastIndex(reference, "/") {
		reference = reference[:colon]
	}
	return reference
}

func decodeDocuments(data []byte) ([]*yaml.Node, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var documents []*yaml.Node
	for {
		document := new(yaml.Node)
		err := decoder.Decode(document)
		if errors.Is(err, io.EOF) {
			return documents, nil
		}
		if err != nil {
			return nil, err
		}
		if len(document.Content) == 0 || document.Content[0].ShortTag() == "!!null" {
			continue
		}
		if document.Content[0].Kind != yaml.MappingNode {
			return nil, fmt.Errorf("line %d: document is not a mapping", document.Content[0].Line)
		}
		documents = append(documents, document)
	}
}

// compareManifests ignores comments, key order, formatting and document order.
func compareManifests(got, want []byte) error {
	gotDocuments, err := canonicalDocuments(got)
	if err != nil {
		return err
	}
	wantDocuments, err := canonicalDocuments(want)
	if err != nil {
		return err
	}
	if len(gotDocuments) != len(wantDocuments) {
		return fmt.Errorf("got %d manifests, want %d", len(gotDocuments), len(wantDocuments))
	}
	for i := range gotDocuments {
		if gotDocuments[i] != wantDocuments[i] {
			return fmt.Errorf("manifests differ:\ngot  %.300s\nwant %.300s", gotDocuments[i], wantDocuments[i])
		}
	}
	return nil
}

func canonicalDocuments(data []byte) ([]string, error) {
	documents, err := decodeDocuments(data)
	if err != nil {
		return nil, err
	}
	var canonical []string
	for _, document := range documents {
		var value any
		if err := document.Decode(&value); err != nil {
			return nil, err
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		canonical = append(canonical, string(encoded))
	}
	slices.Sort(canonical)
	return canonical, nil
}

// writeTarGz produces identical bytes for identical input.
func writeTarGz(files []archiveFile) ([]byte, error) {
	var output bytes.Buffer
	compressed := gzip.NewWriter(&output)
	archive := tar.NewWriter(compressed)
	for _, file := range files {
		if err := archive.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg,
			Name:     file.name,
			Mode:     file.mode,
			Size:     int64(len(file.data)),
			ModTime:  time.Unix(0, 0),
		}); err != nil {
			return nil, err
		}
		if _, err := archive.Write(file.data); err != nil {
			return nil, err
		}
	}
	if err := archive.Close(); err != nil {
		return nil, err
	}
	if err := compressed.Close(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func normalizeTarGz(file string) error {
	data, err := readRegular(file)
	if err != nil {
		return err
	}
	compressed, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return err
	}
	archive := tar.NewReader(compressed)
	var files []archiveFile
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if header.Typeflag != tar.TypeReg || !filepath.IsLocal(header.Name) {
			return fmt.Errorf("unexpected archive entry %q", header.Name)
		}
		content, err := io.ReadAll(archive)
		if err != nil {
			return err
		}
		files = append(files, archiveFile{name: header.Name, mode: 0o644, data: content})
	}
	normalized, err := writeTarGz(files)
	if err != nil {
		return err
	}
	return os.WriteFile(file, normalized, 0o644)
}

func zipDirectory(dir string) ([]byte, error) {
	if err := requireDir("docs", dir); err != nil {
		return nil, err
	}
	var output bytes.Buffer
	archive := zip.NewWriter(&output)
	err := filepath.WalkDir(dir, func(file string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := readRegular(file)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(dir, file)
		if err != nil {
			return err
		}
		header := &zip.FileHeader{
			Name:     filepath.ToSlash(relative),
			Method:   zip.Deflate,
			Modified: time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC),
		}
		header.SetMode(0o644)
		writer, err := archive.CreateHeader(header)
		if err != nil {
			return err
		}
		_, err = writer.Write(data)
		return err
	})
	if err != nil {
		return nil, err
	}
	if err := archive.Close(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}
