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
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
)

// ErrDeviceExportUnsupported is returned when the server has no device
// export endpoint. NervesHub v2.5.4 and earlier route
// GET .../devices/export to the device named "export" instead, answering 404
// (or that device's JSON, if there is one). The CSV import shipped with the
// export, so such a server can't import the export either.
var ErrDeviceExportUnsupported = errors.New("this NervesHub server doesn't support device export (it needs a release newer than v2.5.4)")

// deviceExportAccept is the Accept header an export request sends. JSON is
// offered too: NervesHub answers it with JSON errors, and a server without
// the export, which only answers JSON, would refuse a request accepting CSV
// alone with 406 instead of saying it has no such route.
const deviceExportAccept = "text/csv, application/json;q=0.9"

// deviceExportProbeFilter is the filter key SupportsDeviceExport sends. No
// NervesHub has it, so a server with the export can only refuse it with 422,
// before it starts streaming anything.
const deviceExportProbeFilter = "nh_support_probe"

// ExportDevicesOptions selects the devices an export holds and what it says
// about them. The sort, filters and advanced query work as they do for
// ListDevices; check filters with PrepareDeviceFilters first.
type ExportDevicesOptions struct {
	Sort          string
	SortDirection string
	Query         string
	Filters       map[string]string
	// IncludeCertificates adds a certificates column holding each device's
	// certificates as PEM, which an import registers to the new devices.
	IncludeCertificates bool
}

// ExportDevices streams every device in a product that opts selects, as
// CSV, to dst via GET /orgs/{org}/products/{product}/devices/export. The CSV
// is written as the server sends it: a header row of identifier,
// description, tags, product and org, then certificates when
// opts.IncludeCertificates is set, and one row per device. It is the format
// ImportDevices takes as DeviceImportFormatCSV.
//
// The export is not paginated, so a large product takes a while: use a
// client without a request timeout (WithHTTPClient(&http.Client{})).
//
// When progress is non-nil it is called with the bytes streamed so far; the
// total is 0, since the server doesn't know the size up front.
//
// A server without the export returns ErrDeviceExportUnsupported. A 404 is
// only taken to mean that once the product itself is found, so a mistyped
// product is still reported as not found.
func (c *Client) ExportDevices(ctx context.Context, org, product string, opts ExportDevicesOptions, dst io.Writer, progress func(read, total int64)) error {
	if org == "" {
		return errors.New("api: org is required to export devices")
	}
	if product == "" {
		return errors.New("api: product is required to export devices")
	}

	query := url.Values{}
	setDeviceQuery(query, opts.Sort, opts.SortDirection, opts.Query, opts.Filters)
	if opts.IncludeCertificates {
		query.Set("include_certificates", "true")
	}

	err := c.getStream(ctx, devicesPath(org, product)+"/export", query, deviceExportAccept, func(resp *http.Response) error {
		if !isCSV(resp) {
			return notCSVError(resp)
		}
		return copyBody(resp, dst, progress)
	})
	return c.checkExportNotFound(ctx, org, product, err)
}

// SupportsDeviceExport reports whether the server has the device export,
// and with it the CSV import (DeviceImportFormatCSV). A server that has it
// answers a filter it doesn't know with 422, without streaming the export.
// Errors that say nothing about the server's version, such as a 401 or a
// proxy's 502, are returned. It costs one request, two when the server
// answers 404.
func (c *Client) SupportsDeviceExport(ctx context.Context, org, product string) (bool, error) {
	query := url.Values{}
	query.Set("filters["+deviceExportProbeFilter+"]", "x")

	supported := false
	err := c.getStream(ctx, devicesPath(org, product)+"/export", query, deviceExportAccept, func(resp *http.Response) error {
		// A server that took the probe and streamed the export anyway still
		// has it. Anything else is the device named "export".
		supported = isCSV(resp)
		return nil
	})
	if err == nil {
		return supported, nil
	}

	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnprocessableEntity {
		return true, nil
	}
	if err = c.checkExportNotFound(ctx, org, product, err); errors.Is(err, ErrDeviceExportUnsupported) {
		return false, nil
	}
	return false, fmt.Errorf("checking device export support: %w", err)
}

// checkExportNotFound turns the 404 an old server gives for
// GET .../devices/export into ErrDeviceExportUnsupported, once the product
// is known to exist: the same 404 also means the org or product isn't there,
// or the caller can't see it. Any other err is returned unchanged.
func (c *Client) checkExportNotFound(ctx context.Context, org, product string, err error) error {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
		return err
	}
	if _, perr := c.GetProduct(ctx, org, product); perr != nil {
		return err
	}
	return ErrDeviceExportUnsupported
}

// isCSV reports whether resp's body is CSV, by its Content-Type.
func isCSV(resp *http.Response) bool {
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return err == nil && mediaType == "text/csv"
}

func notCSVError(resp *http.Response) error {
	got := resp.Header.Get("Content-Type")
	if mediaType, _, err := mime.ParseMediaType(got); err == nil {
		got = mediaType
	}
	if got == "" {
		got = "no content type"
	}
	return fmt.Errorf("%w: it answered with %s rather than CSV", ErrDeviceExportUnsupported, got)
}
