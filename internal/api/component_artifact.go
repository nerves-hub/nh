/*
Copyright © 2026 NervesHub

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in
all copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
THE SOFTWARE.
*/

package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

// ComponentArtifact is one version a product's components can be updated to,
// as rendered by NervesHubWeb.API.ComponentArtifactJSON: a file NervesHub
// hosts, or a container image devices pull from its registry. A release
// carries one by its UUID.
type ComponentArtifact struct {
	UUID string `json:"uuid"`
	// Namespace, Vendor and Model name the component model, as its components
	// report it. Key is the versions key the artifact fills, such as
	// "firmware".
	Namespace string `json:"namespace"`
	Vendor    string `json:"vendor"`
	Model     string `json:"model"`
	Key       string `json:"key"`
	// Version is what a component reports under Key once it runs the
	// artifact. AlternateVersions are others that count as running it.
	Version           string   `json:"version"`
	AlternateVersions []string `json:"alternate_versions"`
	Label             string   `json:"label"`
	Notes             string   `json:"notes"`
	// Format is "uf2", "zigbee_ota", "binary", "docker_archive" or
	// "image_reference".
	Format string `json:"format"`
	// Reference is the image pinned by digest, for an image_reference, which
	// has no Filename or SHA256.
	Reference string `json:"reference"`
	Filename  string `json:"filename"`
	// Size is nil when the server doesn't know it.
	Size       *int64    `json:"size"`
	SHA256     string    `json:"sha256"`
	InsertedAt Timestamp `json:"inserted_at"`
}

var (
	// ErrComponentArtifactsUnsupported is returned when the server has no
	// component artifacts API.
	ErrComponentArtifactsUnsupported = errors.New("this NervesHub server doesn't have component artifacts, which need v2.6.0 or later; upgrade NervesHub to use them")
	// ErrAddImageUnsupported is returned when the server lists component
	// artifacts but can't add an image from its index.
	ErrAddImageUnsupported = errors.New("this NervesHub server can't add a container image from its index, which needs a release newer than v2.6.1; upgrade NervesHub to use it")
)

// ErrUploadComponentArtifactUnsupported is returned when the server lists
// component artifacts but has no endpoint to upload one.
var ErrUploadComponentArtifactUnsupported = errors.New("this NervesHub server's API can't take component artifact files, which needs a release newer than v2.6.1; upgrade NervesHub, or upload the file in the web interface")

// MaxImageIndexBytes is the largest image index NervesHub reads.
const MaxImageIndexBytes = 4 << 20

// ImageInput is a container image version to add from its index.
type ImageInput struct {
	Image ImageReference
	// Index is the image's index, byte for byte as its registry serves it:
	// the image's digest is worked out from it.
	Index []byte
	// Label is shown in place of the digest. When it is nil the server uses
	// the image's tag; a pointer to "" means no label.
	Label *string
	Notes string
}

// ListComponentArtifacts returns the component artifacts in a product, by
// model and key and newest first within each, via
// GET /orgs/{org}/products/{product}/component_artifacts.
func (c *Client) ListComponentArtifacts(ctx context.Context, org, product string) ([]ComponentArtifact, error) {
	if err := requireOrgProduct(org, product); err != nil {
		return nil, err
	}
	artifacts, err := c.listComponentArtifacts(ctx, org, product)
	if err != nil {
		return nil, c.explainComponentArtifactsNotFound(ctx, org, product, err)
	}
	return artifacts, nil
}

func (c *Client) listComponentArtifacts(ctx context.Context, org, product string) ([]ComponentArtifact, error) {
	var resp struct {
		Data []ComponentArtifact `json:"data"`
	}
	if err := c.Get(ctx, componentArtifactsPath(org, product), nil, &resp); err != nil {
		return nil, err
	}
	return resp.Data, nil
}

// AddComponentImage adds a container image version from its index, without
// NervesHub reading the registry, via
// POST /orgs/{org}/products/{product}/component_artifacts/images. A device in
// the product must already report a component running the image's repository.
func (c *Client) AddComponentImage(ctx context.Context, org, product string, in ImageInput) (*ComponentArtifact, error) {
	if err := requireOrgProduct(org, product); err != nil {
		return nil, err
	}
	if in.Image.Host == "" || in.Image.Repository == "" {
		return nil, errors.New("api: an image is required")
	}
	if err := checkImageIndex(in.Index, in.Image.Digest); err != nil {
		return nil, err
	}

	body := struct {
		Vendor    string  `json:"vendor"`
		Model     string  `json:"model"`
		Index     string  `json:"index"`
		Reference string  `json:"reference,omitempty"`
		Label     *string `json:"label,omitempty"`
		Notes     string  `json:"notes,omitempty"`
	}{Vendor: in.Image.Host, Model: in.Image.Repository, Index: string(in.Index), Label: in.Label, Notes: in.Notes}
	// The server takes a reference with neither tag nor digest as "latest"
	// and labels the version so, which nobody said it is.
	if in.Image.Tag != "" || in.Image.Digest != "" {
		body.Reference = in.Image.String()
	}

	var resp struct {
		Data ComponentArtifact `json:"data"`
	}
	err := c.Post(ctx, componentArtifactsPath(org, product)+"/images", body, &resp)
	if isNotFound(err) {
		_, listErr := c.listComponentArtifacts(ctx, org, product)
		switch {
		case listErr == nil:
			return nil, ErrAddImageUnsupported
		case !isNotFound(listErr):
			return nil, err
		}
		return nil, c.explainComponentArtifactsNotFound(ctx, org, product, err)
	}
	if err != nil {
		return nil, err
	}
	return &resp.Data, nil
}

// ComponentArtifactInput is what a file to upload is a version of. Namespace,
// Vendor and Model are required, and name the component model as a device
// reports it.
type ComponentArtifactInput struct {
	Namespace, Vendor, Model string
	// Key is the versions key the file fills; "" for the server's default,
	// "firmware".
	Key string
	// Version is what a component reports under Key once it runs the file. It
	// may be "" for a file that says its own: a Zigbee OTA file or a container
	// image archive.
	Version string
	// Label is shown in place of the version. When it is nil the server uses
	// an image archive's tag; a pointer to "" means no label.
	Label *string
	Notes string
}

// UploadComponentArtifact uploads a file as a component artifact via
// POST /orgs/{org}/products/{product}/component_artifacts as
// multipart/form-data. The file goes in the "file" field, under filename's
// base name. The body is streamed, so large files are not buffered in memory.
func (c *Client) UploadComponentArtifact(ctx context.Context, org, product, filename string, r io.Reader, in ComponentArtifactInput) (*ComponentArtifact, error) {
	if err := requireOrgProduct(org, product); err != nil {
		return nil, err
	}
	if in.Namespace == "" || in.Vendor == "" || in.Model == "" {
		return nil, errors.New("api: a component model's namespace, vendor and model are required")
	}

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	contentType := mw.FormDataContentType()
	go func() {
		// The result (nil on success) closes the pipe.
		pw.CloseWithError(writeComponentArtifactForm(mw, filename, r, in))
	}()

	var resp struct {
		Data ComponentArtifact `json:"data"`
	}
	err := c.postReader(ctx, componentArtifactsPath(org, product), contentType, pr, &resp)
	// Unblock the writer goroutine if the request ended before reading the
	// whole body (a refused connection, or an early error response).
	pr.Close()
	if err != nil {
		return nil, c.explainUploadError(ctx, org, product, err)
	}
	return &resp.Data, nil
}

func writeComponentArtifactForm(mw *multipart.Writer, filename string, r io.Reader, in ComponentArtifactInput) error {
	fields := [][2]string{
		{"namespace", in.Namespace}, {"vendor", in.Vendor}, {"model", in.Model},
		{"key", in.Key}, {"version", in.Version}, {"notes", in.Notes},
	}
	for _, f := range fields {
		if f[1] == "" {
			continue
		}
		if err := mw.WriteField(f[0], f[1]); err != nil {
			return err
		}
	}
	if in.Label != nil {
		if err := mw.WriteField("label", *in.Label); err != nil {
			return err
		}
	}
	part, err := mw.CreateFormFile("file", filepath.Base(filename))
	if err != nil {
		return err
	}
	if _, err := io.Copy(part, r); err != nil {
		return err
	}
	return mw.Close()
}

// explainUploadError says whether an upload failed because the server has no
// endpoint for it. That isn't always a 404: a server refuses a body over 1 MB
// with a 413 before it looks for the route, and may close the connection
// while the file is still being sent. So for those the endpoint is asked again
// with no file, which a server that has it refuses with a 422.
func (c *Client) explainUploadError(ctx context.Context, org, product string, err error) error {
	var apiErr *APIError
	isAPIErr := errors.As(err, &apiErr)
	tooLarge := isAPIErr && apiErr.StatusCode == http.StatusRequestEntityTooLarge
	if ctx.Err() != nil || (isAPIErr && !tooLarge && !isNotFound(err)) {
		return err
	}

	probe := err
	if !isNotFound(err) {
		probe = c.Post(ctx, componentArtifactsPath(org, product), struct{}{}, nil)
	}
	if isNotFound(probe) {
		_, listErr := c.listComponentArtifacts(ctx, org, product)
		switch {
		case listErr == nil:
			return ErrUploadComponentArtifactUnsupported
		case isNotFound(listErr):
			return c.explainComponentArtifactsNotFound(ctx, org, product, probe)
		}
		return err
	}
	if tooLarge {
		return fmt.Errorf("the file is larger than this NervesHub server accepts (its ARCHIVE_UPLOAD_MAX_SIZE setting): %w", err)
	}
	return err
}

// checkImageIndex refuses an index the server couldn't read as it is, and one
// that isn't the image digest names.
func checkImageIndex(index []byte, digest string) error {
	switch {
	case len(index) == 0:
		return errors.New("the image index is empty")
	case len(index) > MaxImageIndexBytes:
		return fmt.Errorf("the image index is %d bytes, and NervesHub reads at most %d", len(index), MaxImageIndexBytes)
	case !utf8.Valid(index):
		// JSON can't carry it unchanged, so its digest would be wrong.
		return errors.New("the image index is not UTF-8 text")
	}
	if got := ImageIndexDigest(index); digest != "" && got != digest {
		return fmt.Errorf("the image index has the digest %s, not %s: it must be exactly what the registry serves, without reformatting or an added newline", got, digest)
	}
	return nil
}

// ImageIndexDigest returns the digest a registry gives an image with this
// index: "sha256:" and 64 hex digits.
func ImageIndexDigest(index []byte) string {
	sum := sha256.Sum256(index)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// explainComponentArtifactsNotFound turns the 404 a server gives for a
// missing product and a missing route alike into the reason for it, by asking
// for the product. Any other error passes through unchanged.
func (c *Client) explainComponentArtifactsNotFound(ctx context.Context, org, product string, err error) error {
	if !isNotFound(err) {
		return err
	}
	if _, productErr := c.GetProduct(ctx, org, product); productErr != nil {
		if isNotFound(productErr) {
			return fmt.Errorf("product %s/%s not found: %w", org, product, err)
		}
		return err
	}
	return ErrComponentArtifactsUnsupported
}

func componentArtifactsPath(org, product string) string {
	return productPath(org, product) + "/component_artifacts"
}

// ImageReference is a container image's name. Host and Repository are what a
// container component reports as its vendor and model.
type ImageReference struct {
	Host       string
	Repository string
	Tag        string // "" when none was given
	Digest     string // "sha256:...", or "" when none was given
}

// String returns the whole reference, with the registry host always written.
func (r ImageReference) String() string {
	s := r.Host + "/" + r.Repository
	if r.Tag != "" {
		s += ":" + r.Tag
	}
	if r.Digest != "" {
		s += "@" + r.Digest
	}
	return s
}

// The patterns NervesHub checks a reference against
// (NervesHub.ComponentArtifacts.ImageRegistry and OCI).
const repositoryPart = `[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*`

var (
	imageHostPattern       = regexp.MustCompile(`\A[A-Za-z0-9](?:[A-Za-z0-9.-]{0,252}[A-Za-z0-9])?(?::[0-9]{1,5})?\z`)
	imageRepositoryPattern = regexp.MustCompile(`\A` + repositoryPart + `(?:/` + repositoryPart + `)*\z`)
	imageTagPattern        = regexp.MustCompile(`\A[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}\z`)
	imageDigestPattern     = regexp.MustCompile(`\Asha256:[0-9a-f]{64}\z`)
)

// ParseImageReference reads a container image reference as Docker and
// NervesHub do: "ghcr.io/acme/web:1.4.0", "acme/web@sha256:..." or
// "postgres:16". The first part is a registry host when it has a dot or a
// port, or is localhost; otherwise the image is on Docker Hub, docker.io,
// where a repository with no slash is under library/.
func ParseImageReference(s string) (ImageReference, error) {
	invalid := func(why string) (ImageReference, error) {
		return ImageReference{}, fmt.Errorf("invalid image %q: %s", s, why)
	}

	var ref ImageReference
	name, digest, hasDigest := strings.Cut(strings.TrimSpace(s), "@")
	if hasDigest && !imageDigestPattern.MatchString(digest) {
		return invalid("the digest must be sha256: and 64 lowercase hex digits")
	}
	ref.Digest = digest

	// A colon after the last slash starts the tag; one before it is a port.
	if at := strings.LastIndex(name, ":"); at > strings.LastIndex(name, "/") {
		name, ref.Tag = name[:at], name[at+1:]
		if !imageTagPattern.MatchString(ref.Tag) {
			return invalid("the tag must be up to 128 letters, digits, _, . and -")
		}
	}

	host, repository, hasSlash := strings.Cut(name, "/")
	if !hasSlash || (host != "localhost" && !strings.ContainsAny(host, ".:")) {
		host, repository = "docker.io", name
	}
	if host == "index.docker.io" || host == "registry-1.docker.io" {
		host = "docker.io"
	}
	if host == "docker.io" && !strings.Contains(repository, "/") {
		repository = "library/" + repository
	}
	if !imageHostPattern.MatchString(host) || !imageRepositoryPattern.MatchString(repository) {
		return invalid("use a reference such as ghcr.io/acme/web:1.4.0")
	}
	ref.Host, ref.Repository = host, repository
	return ref, nil
}
