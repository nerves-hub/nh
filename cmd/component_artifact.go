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

package cmd

import (
	"errors"
	"fmt"
	"strings"

	"github.com/nerves-hub/nh/internal/api"
	"github.com/nerves-hub/nh/internal/config"
	"github.com/spf13/cobra"
)

// componentArtifactCmd groups the commands for a product's component
// artifacts.
var componentArtifactCmd = &cobra.Command{
	Use:     "component-artifact",
	Aliases: []string{"component-artifacts"},
	Short:   "Manage updates for the components attached to devices",
	Long: `Commands for a product's component artifacts: the versions the components
attached to its devices, such as a Zigbee sensor or a container, can be updated
to. Each is a file NervesHub hosts, or a container image devices pull from its
registry.

A deployment group release can carry them along with its firmware: see
"nh deployment release create --component-artifact".

Files are uploaded in the web interface, since NervesHub's API has no endpoint
for it. These commands need NervesHub v2.6.0 or later.`,
}

func init() {
	rootCmd.AddCommand(componentArtifactCmd)
}

// ── list ────────────────────────────────────────────────────────────────────

var componentArtifactListCmd = &cobra.Command{
	Use:   "list",
	Short: "List the component artifacts in a product",
	Long: `List the component artifacts in a product, by component model and the
version key they fill, newest first within each.

The table shortens a container image's digest. Use -o json for all of it, along
with each artifact's notes, file name, checksum and image reference.`,
	Args: cobra.NoArgs,
	RunE: runComponentArtifactList,
}

func init() {
	componentArtifactCmd.AddCommand(componentArtifactListCmd)
}

func runComponentArtifactList(cmd *cobra.Command, _ []string) error {
	cfg := config.From(cmd.Context())
	org, product, err := requireOrgProduct(cfg)
	if err != nil {
		return err
	}
	client, err := newAuthedClient(cfg)
	if err != nil {
		return err
	}

	artifacts, err := client.ListComponentArtifacts(cmd.Context(), org, product)
	if err != nil {
		return err
	}

	w := cmd.OutOrStdout()
	if cfg.Output == config.OutputJSON {
		return printJSON(w, artifacts)
	}
	if len(artifacts) == 0 {
		fmt.Fprintf(w, "No component artifacts found in %s/%s.\n", org, product)
		return nil
	}

	tw := newTableWriter(w)
	fmt.Fprintln(tw, "NAMESPACE\tVENDOR\tMODEL\tKEY\tVERSION\tLABEL\tFORMAT\tSIZE\tADDED\tUUID")
	for _, a := range artifacts {
		size := "-"
		if a.Size != nil {
			size = archiveSize(*a.Size)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			orDash(a.Namespace), orDash(a.Vendor), orDash(a.Model), orDash(a.Key), orDash(shortDigest(a.Version)),
			orDash(a.Label), orDash(a.Format), size, createdAt(a.InsertedAt), a.UUID)
	}
	return tw.Flush()
}

// shortDigest cuts a sha256 digest to its first 12 hex digits, as Docker
// does. Any other version is returned whole.
func shortDigest(version string) string {
	if hex, ok := strings.CutPrefix(version, "sha256:"); ok && len(hex) == 64 {
		return "sha256:" + hex[:12]
	}
	return version
}

// ── add-image ───────────────────────────────────────────────────────────────

var componentArtifactAddImageCmd = &cobra.Command{
	Use:   "add-image <image>",
	Short: "Add a container image version from its index",
	Long: `Add a version of a container image from the image's index. NervesHub doesn't
read the registry, so this works for a private image, such as one CI has just
pushed. Devices pull the image from its registry themselves.

<image> is the image's reference, such as ghcr.io/acme/web:1.4.0. An image with
no registry host is on Docker Hub. A device in the product must already report a
container running that repository.

--index is a file holding the index exactly as the registry serves it (- for
stdin), which this writes:

  docker buildx imagetools inspect ghcr.io/acme/web:1.4.0 --raw

The image's digest is worked out from those bytes, so a file that was
reformatted, or had a newline added, gets a digest no registry serves. Pass
--digest, or an <image> ending in @sha256:..., to have that refused. In CI the
digest is the containerimage.digest that "docker buildx build --metadata-file"
writes.

Only an index is taken. An image pushed for one platform may have a single
manifest instead, which NervesHub refuses: push it as an index.

--label is shown in place of the digest and defaults to the image's tag. Pass
--label "" for none. This needs a NervesHub release newer than v2.6.1.`,
	Example: `  # Add an image straight from its registry
  docker buildx imagetools inspect ghcr.io/acme/web:1.4.0 --raw |
    nh component-artifact add-image ghcr.io/acme/web:1.4.0 --index -

  # Check the index against the digest the build reported
  nh component-artifact add-image ghcr.io/acme/web:1.4.0 \
    --index index.json --digest sha256:9f2c...`,
	Args: exactlyOneArg(
		"image missing",
		"too many arguments: provide a single image",
	),
	RunE: runComponentArtifactAddImage,
}

func init() {
	f := componentArtifactAddImageCmd.Flags()
	f.String("index", "", "file holding the image's index as the registry serves it; - for stdin (required)")
	f.String("digest", "", "the image's digest, which the index must match")
	f.String("label", "", "shown in place of the digest (default: the image's tag)")
	f.String("notes", "", "notes about the version")
	componentArtifactCmd.AddCommand(componentArtifactAddImageCmd)
}

func runComponentArtifactAddImage(cmd *cobra.Command, args []string) error {
	image, err := api.ParseImageReference(args[0])
	if err != nil {
		return err
	}
	flags := cmd.Flags()
	if flags.Changed("digest") {
		digest := mustString(cmd, "digest")
		if image.Digest != "" && image.Digest != digest {
			return errors.New("--digest and the image's own digest differ: pass only one")
		}
		withDigest, err := api.ParseImageReference(image.Host + "/" + image.Repository + "@" + digest)
		if err != nil {
			return fmt.Errorf("invalid --digest %q: use sha256: and 64 lowercase hex digits", digest)
		}
		image.Digest = withDigest.Digest
	}
	path := mustString(cmd, "index")
	if path == "" {
		return errors.New("--index is required: a file holding the image's index, or - for stdin")
	}

	cfg := config.From(cmd.Context())
	org, product, err := requireOrgProduct(cfg)
	if err != nil {
		return err
	}
	client, err := newAuthedClient(cfg)
	if err != nil {
		return err
	}

	index, err := readFileOrStdin(cmd, path)
	if err != nil {
		return fmt.Errorf("reading the image index: %w", err)
	}
	in := api.ImageInput{Image: image, Index: index, Notes: mustString(cmd, "notes")}
	if flags.Changed("label") {
		label := mustString(cmd, "label")
		in.Label = &label
	}

	a, err := client.AddComponentImage(cmd.Context(), org, product, in)
	if err != nil {
		return err
	}

	w := cmd.OutOrStdout()
	if cfg.Output == config.OutputJSON {
		return printJSON(w, a)
	}
	label := ""
	if a.Label != "" {
		label = fmt.Sprintf(" as %q", a.Label)
	}
	fmt.Fprintf(w, "Added %s%s to %s/%s\nUUID: %s\n", a.Reference, label, org, product, a.UUID)
	return nil
}
