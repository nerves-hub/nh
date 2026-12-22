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
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// ErrorGroup is one distinct error a product's devices reported, as returned
// by GET /orgs/{org}/products/{product}/errors (ErrorGroupJSON in
// nerves_hub_web). Errors are resolved and muted in the web interface; the API
// only reads them.
type ErrorGroup struct {
	ID int64 `json:"id"`
	// Status is "unresolved", "resolved" or "muted".
	Status string `json:"status"`
	// Kind is the class of the error, as the device named it.
	Kind string `json:"kind"`
	// Source is how the device came by the error, such as "logger".
	Source string `json:"source"`
	Reason string `json:"reason"`
	// TopFrame is the innermost frame of the first occurrence. All its fields
	// are nil when that had no frames.
	TopFrame ErrorFrame `json:"top_frame"`
	// OccurrenceCount counts every occurrence ever, including ones the server
	// no longer keeps.
	OccurrenceCount    int64          `json:"occurrence_count"`
	FirstSeenAt        *Timestamp     `json:"first_seen_at"`
	LastSeenAt         *Timestamp     `json:"last_seen_at"`
	FirstSeenFirmware  *ErrorFirmware `json:"first_seen_firmware"`
	LastSeenFirmware   *ErrorFirmware `json:"last_seen_firmware"`
	ResolvedAt         *Timestamp     `json:"resolved_at"`
	ResolvedInFirmware *ErrorFirmware `json:"resolved_in_firmware"`
	// RegressedAt is when an error that had been resolved happened again.
	RegressedAt *Timestamp `json:"regressed_at"`
	MutedAt     *Timestamp `json:"muted_at"`
}

// ErrorFrame is one frame of a stacktrace. The server sends null for whatever
// the device left out.
type ErrorFrame struct {
	Module   *string `json:"module"`
	Function *string `json:"function"`
	File     *string `json:"file"`
	Line     *int64  `json:"line"`
}

// ErrorFirmware is the firmware a report named. Version is nil when the
// product has no firmware with that UUID.
type ErrorFirmware struct {
	UUID    string  `json:"uuid"`
	Version *string `json:"version"`
}

// ErrorOccurrence is one occurrence of an error on one device.
type ErrorOccurrence struct {
	Timestamp *Timestamp `json:"timestamp"`
	// DeviceIdentifier is nil when the device is no longer in the product.
	DeviceIdentifier *string `json:"device_identifier"`
	Kind             string  `json:"kind"`
	Source           string  `json:"source"`
	Reason           string  `json:"reason"`
	Message          string  `json:"message"`
	// Frames is the stacktrace, innermost first.
	Frames []ErrorFrame `json:"frames"`
	// Context is what the device said about its own state.
	Context  map[string]string `json:"context"`
	Firmware *ErrorFirmware    `json:"firmware"`
	// Truncated says the stored report is only part of what was sent.
	Truncated bool `json:"truncated"`
}

// ErrorAffectedDevice is a device an error was seen on.
type ErrorAffectedDevice struct {
	Identifier      string     `json:"identifier"`
	OccurrenceCount int64      `json:"occurrence_count"`
	LastSeenAt      *Timestamp `json:"last_seen_at"`
}

// ErrorGroupDetail is one error, the devices it was seen on and its latest
// occurrence, as far back as the server keeps occurrences.
type ErrorGroupDetail struct {
	ErrorGroup
	// AffectedDeviceCount can be more than len(AffectedDevices), which holds
	// only the most recently seen.
	AffectedDeviceCount int64                 `json:"affected_device_count"`
	AffectedDevices     []ErrorAffectedDevice `json:"affected_devices"`
	// LatestOccurrence is nil once every occurrence has aged out.
	LatestOccurrence *ErrorOccurrence `json:"latest_occurrence"`
}

// ErrorGroupList is a page of errors plus pagination metadata.
type ErrorGroupList struct {
	Errors     []ErrorGroup `json:"data"`
	Pagination *Pagination  `json:"pagination,omitempty"`
}

// ErrorStatuses and ErrorSorts are the values the error list's status and
// sort parameters take. The server defaults to "all" and "last_seen".
var (
	ErrorStatuses = []string{"unresolved", "resolved", "muted", "all"}
	ErrorSorts    = []string{"last_seen", "first_seen", "count"}
)

// MaxErrorOccurrences is the most occurrences one request returns.
const MaxErrorOccurrences = 100

// ListErrorGroupsOptions narrows and orders the error list. Zero values are
// left out of the request, so the server applies its own defaults.
type ListErrorGroupsOptions struct {
	Status string // one of ErrorStatuses
	Search string // text in the reason or the top frame
	// Firmware is the version an error was last seen on.
	Firmware string
	Sort     string // one of ErrorSorts, always descending
	Page     int
	PageSize int // the server lowers more than 100 to 100
}

// ListErrorOccurrencesOptions pages through an error's occurrences. Zero
// values are left out of the request.
type ListErrorOccurrencesOptions struct {
	// Limit is 1 to MaxErrorOccurrences; the server defaults to 20.
	Limit int
	// Offset is how many of the newest occurrences to skip. It is the way to
	// page: several occurrences can share a timestamp, so Before can't.
	Offset int
	// Before is an exclusive ISO 8601 bound.
	Before string
}

// ErrErrorsUnsupported is returned by the error methods when the server has
// no errors endpoints. Those servers answer the routes with 404, which the
// methods tell apart from a missing product or error by asking for the
// product itself.
var ErrErrorsUnsupported = errors.New("this NervesHub server doesn't have the errors API, which needs a release newer than v2.6.1; upgrade NervesHub to use it")

// ListErrorGroups returns a page of a product's errors via
// GET /orgs/{org}/products/{product}/errors.
func (c *Client) ListErrorGroups(ctx context.Context, org, product string, opts ListErrorGroupsOptions) (*ErrorGroupList, error) {
	if err := requireOrgProduct(org, product); err != nil {
		return nil, err
	}
	if opts.Status != "" && !slices.Contains(ErrorStatuses, opts.Status) {
		return nil, fmt.Errorf("api: invalid error status %q (use %s)", opts.Status, strings.Join(ErrorStatuses, ", "))
	}
	if opts.Sort != "" && !slices.Contains(ErrorSorts, opts.Sort) {
		return nil, fmt.Errorf("api: invalid error sort %q (use %s)", opts.Sort, strings.Join(ErrorSorts, ", "))
	}

	result, err := c.listErrorGroups(ctx, org, product, opts)
	if err != nil {
		return nil, c.explainErrorNotFound(ctx, org, product, 0, err)
	}
	return result, nil
}

// GetErrorGroup returns one error by id via
// GET /orgs/{org}/products/{product}/errors/{id}. A server without an
// analytics database answers 501.
func (c *Client) GetErrorGroup(ctx context.Context, org, product string, id int64) (*ErrorGroupDetail, error) {
	if err := requireErrorID(org, product, id); err != nil {
		return nil, err
	}

	var resp struct {
		Data ErrorGroupDetail `json:"data"`
	}
	if err := c.Get(ctx, errorGroupPath(org, product, id), nil, &resp); err != nil {
		return nil, c.explainErrorNotFound(ctx, org, product, id, err)
	}
	return &resp.Data, nil
}

// ListErrorOccurrences returns an error's occurrences, newest first, via
// GET /orgs/{org}/products/{product}/errors/{id}/occurrences. A server without
// an analytics database answers 501.
func (c *Client) ListErrorOccurrences(ctx context.Context, org, product string, id int64, opts ListErrorOccurrencesOptions) ([]ErrorOccurrence, error) {
	if err := requireErrorID(org, product, id); err != nil {
		return nil, err
	}

	query := url.Values{}
	if opts.Limit != 0 {
		query.Set("limit", strconv.Itoa(opts.Limit))
	}
	if opts.Offset != 0 {
		query.Set("offset", strconv.Itoa(opts.Offset))
	}
	if opts.Before != "" {
		query.Set("before", opts.Before)
	}

	var resp struct {
		Data []ErrorOccurrence `json:"data"`
	}
	if err := c.Get(ctx, errorGroupPath(org, product, id)+"/occurrences", query, &resp); err != nil {
		return nil, c.explainErrorNotFound(ctx, org, product, id, err)
	}
	return resp.Data, nil
}

func (c *Client) listErrorGroups(ctx context.Context, org, product string, opts ListErrorGroupsOptions) (*ErrorGroupList, error) {
	query := url.Values{}
	if opts.Status != "" {
		query.Set("status", opts.Status)
	}
	if search := strings.TrimSpace(opts.Search); search != "" {
		query.Set("search", search)
	}
	if firmware := strings.TrimSpace(opts.Firmware); firmware != "" {
		query.Set("firmware", firmware)
	}
	if opts.Sort != "" {
		query.Set("sort", opts.Sort)
	}
	if opts.Page > 0 {
		query.Set("pagination[page]", strconv.Itoa(opts.Page))
	}
	if opts.PageSize > 0 {
		query.Set("pagination[page_size]", strconv.Itoa(opts.PageSize))
	}

	var result ErrorGroupList
	if err := c.Get(ctx, errorGroupsPath(org, product), query, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// explainErrorNotFound turns the 404 an errors endpoint answered into the
// reason for it. The server's 404 is the same for a missing error, a missing
// product and a route it doesn't have, so, as explainReleaseNotFound does, it
// asks for things whose answer differs:
//
//   - for one error (id > 0), the product's error list: if that succeeds, the
//     product exists and has no such error;
//   - then the product itself: if that succeeds, the server has no errors
//     endpoints; if it is a 404 too, the product doesn't exist (or isn't
//     visible).
//
// A member who may only see some of the product's devices is refused with a
// 401, so is never told the server lacks the endpoints. Any other error passes
// through unchanged, as does a 404 that a check can't explain.
func (c *Client) explainErrorNotFound(ctx context.Context, org, product string, id int64, err error) error {
	if !isNotFound(err) {
		return err
	}
	if id > 0 {
		_, listErr := c.listErrorGroups(ctx, org, product, ListErrorGroupsOptions{PageSize: 1})
		switch {
		case listErr == nil:
			return fmt.Errorf("error %d not found in %s/%s: %w", id, org, product, err)
		case !isNotFound(listErr):
			return err
		}
	}
	if _, productErr := c.GetProduct(ctx, org, product); productErr != nil {
		if isNotFound(productErr) {
			return fmt.Errorf("product %s/%s not found: %w", org, product, err)
		}
		return err
	}
	return ErrErrorsUnsupported
}

func requireErrorID(org, product string, id int64) error {
	if err := requireOrgProduct(org, product); err != nil {
		return err
	}
	if id <= 0 {
		return errors.New("api: error id must be 1 or more")
	}
	return nil
}

func errorGroupsPath(org, product string) string {
	return productPath(org, product) + "/errors"
}

func errorGroupPath(org, product string, id int64) string {
	return errorGroupsPath(org, product) + "/" + strconv.FormatInt(id, 10)
}
