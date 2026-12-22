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
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/nerves-hub/nh/internal/api"
	"github.com/nerves-hub/nh/internal/config"
	"github.com/spf13/cobra"
)

// errorCmd groups the commands for the errors a product's devices report.
var errorCmd = &cobra.Command{
	Use:     "error",
	Aliases: []string{"errors"},
	Short:   "Read the errors a product's devices report",
	Long: `Commands for reading the errors a product's devices report, grouped into one
entry per distinct error. Errors are resolved and muted in the web interface.

These commands need a NervesHub server release newer than v2.6.1. An older
server says so rather than answering.`,
}

func init() {
	rootCmd.AddCommand(errorCmd)
}

// errorIDArgs requires exactly one error id, with friendly messages.
var errorIDArgs = exactlyOneArg(
	"error id missing",
	"too many arguments: provide a single error id",
)

// parseErrorID parses an error id argument.
func parseErrorID(arg string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(arg), 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("invalid error id %q: ids are positive integers (see `nh error list`)", arg)
	}
	return id, nil
}

// ── list ────────────────────────────────────────────────────────────────────

var errorListCmd = &cobra.Command{
	Use:   "list",
	Short: "List the errors in a product",
	Long: `List the distinct errors a product's devices have reported, most recently
seen first.

--search looks for text in an error's reason and top frame. --firmware keeps
errors last seen on that firmware version. --sort is always descending.

An unresolved error that had been resolved before is marked as regressed.`,
	Example: `  nh error list --status unresolved
  nh error list --sort count --page-size 10
  nh error list --firmware 1.2.0 --search MyApp.Worker
  nh error list -o json`,
	Args: cobra.NoArgs,
	RunE: runErrorList,
}

func init() {
	f := errorListCmd.Flags()
	f.String("status", "", "only errors in this status: unresolved, resolved, muted or all (default all)")
	f.String("search", "", "only errors with this text in the reason or top frame")
	f.String("firmware", "", "only errors last seen on this firmware version")
	f.String("sort", "", "order by last_seen, first_seen or count (default last_seen)")
	f.Int("page", 0, "page number to fetch")
	f.Int("page-size", 0, "number of errors per page (at most 100)")
	errorCmd.AddCommand(errorListCmd)
}

func runErrorList(cmd *cobra.Command, _ []string) error {
	cfg := config.From(cmd.Context())
	org, product, err := requireOrgProduct(cfg)
	if err != nil {
		return err
	}

	opts := api.ListErrorGroupsOptions{
		Status:   mustString(cmd, "status"),
		Search:   mustString(cmd, "search"),
		Firmware: mustString(cmd, "firmware"),
		Sort:     mustString(cmd, "sort"),
	}
	if opts.Status != "" && !slices.Contains(api.ErrorStatuses, opts.Status) {
		return fmt.Errorf("invalid --status %q: must be one of %s", opts.Status, strings.Join(api.ErrorStatuses, ", "))
	}
	if opts.Sort != "" && !slices.Contains(api.ErrorSorts, opts.Sort) {
		return fmt.Errorf("invalid --sort %q: must be one of %s", opts.Sort, strings.Join(api.ErrorSorts, ", "))
	}
	opts.Page, _ = cmd.Flags().GetInt("page")
	opts.PageSize, _ = cmd.Flags().GetInt("page-size")
	if opts.Page < 0 || opts.PageSize < 0 {
		return errors.New("--page and --page-size must not be negative")
	}

	client, err := newAuthedClient(cfg)
	if err != nil {
		return err
	}

	result, err := client.ListErrorGroups(cmd.Context(), org, product, opts)
	if err != nil {
		return err
	}

	w := cmd.OutOrStdout()
	if cfg.Output == config.OutputJSON {
		return printJSON(w, result)
	}

	if p := result.Pagination; p != nil && p.HasInfo() {
		fmt.Fprintf(w, "Page %d of %d — %d error(s) total\n\n", p.Page, p.TotalPages, p.TotalCount)
	}

	if len(result.Errors) == 0 {
		fmt.Fprintf(w, "No errors found in %s/%s.\n", org, product)
		return nil
	}

	tw := newTableWriter(w)
	fmt.Fprintln(tw, "ID\tSTATUS\tCOUNT\tLAST SEEN\tFIRMWARE\tREASON\tTOP FRAME")
	for _, e := range result.Errors {
		fmt.Fprintf(tw, "%d\t%s\t%d\t%s\t%s\t%s\t%s\n",
			e.ID, errorStatusLabel(&e), e.OccurrenceCount, errorTime(e.LastSeenAt),
			errorVersionLabel(e.LastSeenFirmware), summaryLine(e.Reason), summaryLine(errorFrameLabel(e.TopFrame)))
	}
	return tw.Flush()
}

// ── show ────────────────────────────────────────────────────────────────────

var errorShowCmd = &cobra.Command{
	Use:   "show <id>",
	Short: "Show an error, the devices it was seen on and its latest occurrence",
	Long: `Show an error by its id, with the devices it was seen on and its most recent
occurrence, including the stacktrace.

The devices and the occurrence come from the server's analytics database, which
keeps occurrences for a limited time (30 days by default). An older error has
none left, and a server without that database can't show errors at all.`,
	Args: errorIDArgs,
	RunE: runErrorShow,
}

func init() {
	errorCmd.AddCommand(errorShowCmd)
}

func runErrorShow(cmd *cobra.Command, args []string) error {
	id, err := parseErrorID(args[0])
	if err != nil {
		return err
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

	e, err := client.GetErrorGroup(cmd.Context(), org, product, id)
	if err != nil {
		return err
	}

	w := cmd.OutOrStdout()
	if cfg.Output == config.OutputJSON {
		return printJSON(w, e)
	}
	return printErrorDetail(w, e)
}

// printErrorDetail writes an error's fields, its affected devices and its
// latest occurrence.
func printErrorDetail(w io.Writer, e *api.ErrorGroupDetail) error {
	tw := newTableWriter(w)
	fmt.Fprintf(tw, "ID:\t%d\n", e.ID)
	fmt.Fprintf(tw, "Status:\t%s\n", errorStatusLabel(&e.ErrorGroup))
	fmt.Fprintf(tw, "Kind:\t%s\n", orDash(e.Kind))
	fmt.Fprintf(tw, "Source:\t%s\n", orDash(e.Source))
	writeMultiline(tw, "Reason:", e.Reason)
	fmt.Fprintf(tw, "Top frame:\t%s\n", errorFrameLabel(e.TopFrame))
	fmt.Fprintf(tw, "Occurrences:\t%d\n", e.OccurrenceCount)
	fmt.Fprintf(tw, "First seen:\t%s\n", errorSeenLabel(e.FirstSeenAt, e.FirstSeenFirmware))
	fmt.Fprintf(tw, "Last seen:\t%s\n", errorSeenLabel(e.LastSeenAt, e.LastSeenFirmware))
	if e.ResolvedAt != nil {
		fmt.Fprintf(tw, "Resolved:\t%s\n", errorSeenLabel(e.ResolvedAt, e.ResolvedInFirmware))
	}
	if e.RegressedAt != nil {
		fmt.Fprintf(tw, "Regressed:\t%s\n", errorTime(e.RegressedAt))
	}
	if e.MutedAt != nil {
		fmt.Fprintf(tw, "Muted:\t%s\n", errorTime(e.MutedAt))
	}
	fmt.Fprintf(tw, "Affected devices:\t%d\n", e.AffectedDeviceCount)
	if err := tw.Flush(); err != nil {
		return err
	}

	if len(e.AffectedDevices) > 0 {
		fmt.Fprintln(w)
		tw = newTableWriter(w)
		fmt.Fprintln(tw, "DEVICE\tCOUNT\tLAST SEEN")
		for _, d := range e.AffectedDevices {
			fmt.Fprintf(tw, "%s\t%d\t%s\n", d.Identifier, d.OccurrenceCount, errorTime(d.LastSeenAt))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	if e.LatestOccurrence == nil {
		fmt.Fprintln(w, "\nThe server no longer keeps any occurrences of this error.")
		return nil
	}
	fmt.Fprintln(w, "\nLatest occurrence:")
	return printErrorOccurrence(w, e.LatestOccurrence)
}

// printErrorOccurrence writes one occurrence, with its stacktrace and context.
func printErrorOccurrence(w io.Writer, o *api.ErrorOccurrence) error {
	tw := newTableWriter(w)
	fmt.Fprintf(tw, "Time:\t%s\n", errorTime(o.Timestamp))
	fmt.Fprintf(tw, "Device:\t%s\n", derefOrDash(o.DeviceIdentifier))
	fmt.Fprintf(tw, "Firmware:\t%s\n", errorFirmwareLabel(o.Firmware))
	writeMultiline(tw, "Reason:", o.Reason)
	writeMultiline(tw, "Message:", o.Message)
	if o.Truncated {
		fmt.Fprintf(tw, "Truncated:\t%s\n", "yes (the server kept only part of the report)")
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	if len(o.Frames) > 0 {
		fmt.Fprintln(w, "\nStacktrace:")
		for _, f := range o.Frames {
			fmt.Fprintf(w, "  %s\n", errorFrameLabel(f))
		}
	}

	if len(o.Context) > 0 {
		keys := make([]string, 0, len(o.Context))
		for k := range o.Context {
			keys = append(keys, k)
		}
		slices.Sort(keys)

		fmt.Fprintln(w, "\nContext:")
		tw = newTableWriter(w)
		for _, k := range keys {
			writeMultiline(tw, "  "+k+":", o.Context[k])
		}
		return tw.Flush()
	}
	return nil
}

// ── occurrences ─────────────────────────────────────────────────────────────

var errorOccurrencesCmd = &cobra.Command{
	Use:   "occurrences <id>",
	Short: "List the occurrences of an error",
	Long: `List the occurrences of an error, newest first, as far back as the server
keeps them (30 days by default). Use -o json for their stacktraces, messages
and context.

To page back, pass how many occurrences you have seen so far as --offset.
Several can share a timestamp, so --before only narrows the window. It takes an
ISO 8601 timestamp (2026-08-16T09:14:00Z) or an offset from now (30m, 2h, 3d).

A server without an analytics database keeps no occurrences and says so.`,
	Example: `  nh error occurrences 12
  nh error occurrences 12 --limit 50 --offset 50
  nh error occurrences 12 --before 2d -o json`,
	Args: errorIDArgs,
	RunE: runErrorOccurrences,
}

func init() {
	f := errorOccurrencesCmd.Flags()
	f.Int("limit", 0, fmt.Sprintf("maximum occurrences to return, 1-%d (default 20)", api.MaxErrorOccurrences))
	f.Int("offset", 0, "how many of the newest occurrences to skip")
	f.String("before", "", "only occurrences before this time (ISO 8601, or an offset like 2h)")
	errorCmd.AddCommand(errorOccurrencesCmd)
}

func runErrorOccurrences(cmd *cobra.Command, args []string) error {
	id, err := parseErrorID(args[0])
	if err != nil {
		return err
	}

	cfg := config.From(cmd.Context())
	org, product, err := requireOrgProduct(cfg)
	if err != nil {
		return err
	}

	var opts api.ListErrorOccurrencesOptions
	opts.Limit, _ = cmd.Flags().GetInt("limit")
	if cmd.Flags().Changed("limit") && (opts.Limit < 1 || opts.Limit > api.MaxErrorOccurrences) {
		return fmt.Errorf("invalid --limit %d: must be between 1 and %d", opts.Limit, api.MaxErrorOccurrences)
	}
	opts.Offset, _ = cmd.Flags().GetInt("offset")
	if opts.Offset < 0 {
		return errors.New("--offset must not be negative")
	}
	if opts.Before, err = resolveLogTime(mustString(cmd, "before")); err != nil {
		return fmt.Errorf("invalid --before: %w", err)
	}

	client, err := newAuthedClient(cfg)
	if err != nil {
		return err
	}

	occurrences, err := client.ListErrorOccurrences(cmd.Context(), org, product, id, opts)
	if err != nil {
		return err
	}

	w := cmd.OutOrStdout()
	if cfg.Output == config.OutputJSON {
		return printJSON(w, occurrences)
	}

	if len(occurrences) == 0 {
		fmt.Fprintf(w, "No occurrences found for error %d.\n", id)
		return nil
	}

	tw := newTableWriter(w)
	fmt.Fprintln(tw, "TIMESTAMP\tDEVICE\tFIRMWARE\tREASON")
	for _, o := range occurrences {
		ts := "-"
		if o.Timestamp != nil {
			ts = formatLogTime(*o.Timestamp)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n",
			ts, derefOrDash(o.DeviceIdentifier), errorVersionLabel(o.Firmware), summaryLine(o.Reason))
	}
	return tw.Flush()
}

// ── formatting ──────────────────────────────────────────────────────────────

// maxSummaryLength is how many characters of a reason or frame a table row
// shows.
const maxSummaryLength = 80

// summaryLine reduces device-supplied text to its first line, shortened, so
// it fits a table row.
func summaryLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	line = strings.Join(strings.Fields(line), " ")
	if r := []rune(line); len(r) > maxSummaryLength {
		line = string(r[:maxSummaryLength-1]) + "…"
	}
	return orDash(line)
}

// errorStatusLabel is an error's status, saying when it has come back since
// it was resolved.
func errorStatusLabel(e *api.ErrorGroup) string {
	if e.Status == "unresolved" && e.RegressedAt != nil {
		return "unresolved (regressed)"
	}
	return orDash(e.Status)
}

// errorTime renders a nullable time, using "-" when there is none.
func errorTime(ts *api.Timestamp) string {
	if ts == nil {
		return "-"
	}
	return createdAt(*ts)
}

// errorVersionLabel names a firmware by version, or by UUID when the product
// no longer has it.
func errorVersionLabel(f *api.ErrorFirmware) string {
	switch {
	case f == nil:
		return "-"
	case f.Version != nil && *f.Version != "":
		return *f.Version
	default:
		return orDash(f.UUID)
	}
}

// errorFirmwareLabel names a firmware by version and UUID.
func errorFirmwareLabel(f *api.ErrorFirmware) string {
	if f == nil || f.Version == nil || *f.Version == "" {
		return errorVersionLabel(f)
	}
	return *f.Version + " (" + f.UUID + ")"
}

// errorSeenLabel is a time and the firmware it happened on.
func errorSeenLabel(ts *api.Timestamp, f *api.ErrorFirmware) string {
	if f == nil {
		return errorTime(ts)
	}
	return errorTime(ts) + " on " + errorFirmwareLabel(f)
}

// errorFrameLabel renders a stack frame as "Module.function (file:line)",
// leaving out what the device didn't send.
func errorFrameLabel(f api.ErrorFrame) string {
	var name []string
	for _, s := range []*string{f.Module, f.Function} {
		if s != nil && *s != "" {
			name = append(name, *s)
		}
	}
	label := strings.Join(name, ".")

	var location string
	if f.File != nil {
		location = *f.File
	}
	if f.Line != nil && location != "" {
		location += ":" + strconv.FormatInt(*f.Line, 10)
	}
	switch {
	case location == "":
		return orDash(label)
	case label == "":
		return location
	default:
		return label + " (" + location + ")"
	}
}

// derefOrDash returns the string s points to, or "-" when nil or empty.
func derefOrDash(s *string) string {
	if s == nil {
		return "-"
	}
	return orDash(*s)
}
