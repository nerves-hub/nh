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

// deviceListCmd implements `nh device list`: show the devices in a product.
var deviceListCmd = &cobra.Command{
	Use:   "list",
	Short: "List devices in a product",
	Long: `List the devices within a product.

The org and product are taken from --org/--product, the NERVES_HUB_ORG/
NERVES_HUB_PRODUCT environment variables, or your saved settings.

Results are paginated; use --page and --page-size to navigate. When omitted,
the server's defaults apply. NervesHub v2.6.0 and later return at most 100
devices a page, whatever --page-size asks for.

Use --sort to order the results, e.g. --sort identifier or
--sort identifier:desc. The direction is optional and defaults to asc. The
columns are identifier, connection_established_at, connection_last_seen_at
and tags.

Use --filter key:value to narrow the results; repeat it for multiple filters,
e.g. --filter connection:not_seen --filter tags:prod. The keys are:

  connection          connected, disconnected, not_seen, offline, asleep,
                      not_seen_in_seven_days, not_seen_in_fourteen_days
  connection_type     cellular, ethernet, wifi, unknown
  health_status       healthy, warning, unhealthy, unknown
  updates             enabled, disabled, updating, automatic, device-managed,
                      penalty-box, failed-updates
  firmware_validation_status
                      validated, not_validated, unknown
  alarm_status        with, without
  alarm, firmware_version
                      any text
  state               attention, online, updating, offline
  reason              unhealthy, failing, anomaly, peers, not_seen (anomaly and
                      peers need a release newer than v2.6.1, which no longer
                      takes not_seen)
  display_deleted     exclude (default), include, only
  has_no_tags         true, false (the same as leaving it out)
  only_updating       true, false; true lists only devices installing an update
                      now (needs v2.6.0 or later: older servers ignore it)
  tags                tags, comma-separated; a device needs all of them, each
                      matched as part of a tag (prod matches production)
  identifier, search  text to look for in the identifier, or in any text field
  platform, signer_ca exact values
  deployment_id       a deployment group's numeric ID, or -1 for devices in no
                      group (-1 needs v2.6.0 or later)
  metrics_key, metrics_value, metrics_operator
                      a custom metric's latest reading compared with a number;
                      the operator is gt (default) or lt
  advanced_query      the same as --query

connection:asleep matches devices that said they were going to sleep when
they last disconnected, including ones now overdue. The keys from connection
down to alarm take several comma-separated values and match any of them. nh
rejects keys and values it doesn't know, since an older server would ignore
them and list every device as if they all matched.

Use --query for the advanced query language from the web UI's search bar.
Values are quoted strings, except metric:<key> values, which are bare
numbers (metric:cpu_temp > 70). Comparisons combine with and/or/not and
parentheses.
Each column takes its own operators:

  like, not like          identifier, search (SQL LIKE patterns, e.g. "%kit%")
  =, !=                   platform, firmware, architecture, connection,
                          connection_type, health_status, updates,
                          alarm_status, deleted, deployment_group,
                          firmware_validation_status, signer_ca
  contains, not_contains  tags, alarm
  is, is not              update_status
  >, <                    last_seen (e.g. "7 days ago")
  >, >=, <, <=            metric:<key>, the device's latest reading of a
                          custom health metric

connection is "connected", "disconnected", "not_seen" or "asleep", so
connection = "asleep" finds sleeping devices.

Input that doesn't look like a query expression is treated as a free-text
search across the device's textual fields; a query expression with a typo
is rejected by the server with the parse error. --query combines with any
--filter flags (results must match both).

--query needs NervesHub v2.5.0 or later. Older servers ignore it and would
list every device, so nh checks first and refuses. The check is one extra
request, and a server that passes it isn't checked again for a day.`,
	Example: `  # Devices whose latest cpu_temp reading is over 70
  nh device list --query 'metric:cpu_temp > 70'

  # Connected production devices
  nh device list --query 'connection = "connected" and tags contains "prod"'

  # Devices that need attention
  nh device list --query 'health_status != "healthy" or alarm_status = "with"'

  # Low battery on devices that would accept an update
  nh device list --query 'metric:battery_soc < 20 and updates = "enabled"'

  # Free text: anything that isn't a query expression searches identifier,
  # firmware version, platform, and tags
  nh device list --query 'kitchen'`,
	Args: cobra.NoArgs,
	RunE: runDeviceList,
}

func init() {
	deviceListCmd.Flags().Int("page", 0, "page number to fetch")
	deviceListCmd.Flags().Int("page-size", 0, "number of devices per page (at most 100)")
	deviceListCmd.Flags().String("sort", "", "sort by column, e.g. identifier or identifier:desc (see --help for the columns)")
	deviceListCmd.Flags().StringArray("filter", nil, "filter results as key:value; repeatable, e.g. --filter tags:prod (see --help for the keys)")
	deviceListCmd.Flags().StringP("query", "q", "", `advanced query expression, e.g. 'metric:cpu_temp > 70'`)
	deviceCmd.AddCommand(deviceListCmd)
}

// parseFilters turns repeated "key:value" flag values into a map, checked
// against the filters the server applies.
func parseFilters(raw []string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	filters := make(map[string]string, len(raw))
	for _, f := range raw {
		key, value, found := strings.Cut(f, ":")
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		switch {
		case !found:
			return nil, fmt.Errorf("invalid --filter %q: expected key:value", f)
		case key == "":
			return nil, fmt.Errorf("invalid --filter %q: missing key", f)
		case value == "":
			return nil, fmt.Errorf("invalid --filter %q: missing value", f)
		}
		if _, dup := filters[key]; dup {
			return nil, fmt.Errorf("--filter %s is given more than once: only one value per key is sent; give several as one comma-separated value, e.g. --filter %s:a,b", key, key)
		}
		filters[key] = value
	}
	return api.PrepareDeviceFilters(filters)
}

// parseSort splits a --sort value of the form "column" or "column:direction".
// The column must be one the server sorts by. The direction is optional and
// defaults to "asc"; it must be "asc" or "desc".
func parseSort(s string) (column, direction string, err error) {
	column, direction, hasDir := strings.Cut(s, ":")
	column = strings.TrimSpace(column)
	if column == "" {
		return "", "", errors.New("--sort requires a column name, e.g. --sort identifier")
	}
	if err := api.ValidateDeviceSort(column); err != nil {
		return "", "", err
	}
	if !hasDir || strings.TrimSpace(direction) == "" {
		return column, "asc", nil
	}
	switch direction = strings.ToLower(strings.TrimSpace(direction)); direction {
	case "asc", "desc":
		return column, direction, nil
	default:
		return "", "", fmt.Errorf("invalid sort direction %q: use asc or desc", direction)
	}
}

func runDeviceList(cmd *cobra.Command, _ []string) error {
	cfg := config.From(cmd.Context())
	org, err := requireOrg(cfg)
	if err != nil {
		return err
	}
	product, err := requireProduct(cfg)
	if err != nil {
		return err
	}

	page, _ := cmd.Flags().GetInt("page")
	pageSize, _ := cmd.Flags().GetInt("page-size")
	if page < 0 || pageSize < 0 {
		return errors.New("--page and --page-size must not be negative")
	}

	var sortColumn, sortDirection string
	if s, _ := cmd.Flags().GetString("sort"); s != "" {
		sortColumn, sortDirection, err = parseSort(s)
		if err != nil {
			return err
		}
	}

	rawFilters, _ := cmd.Flags().GetStringArray("filter")
	filters, err := parseFilters(rawFilters)
	if err != nil {
		return err
	}

	advancedQuery, _ := cmd.Flags().GetString("query")
	advancedQuery = strings.TrimSpace(advancedQuery)
	if cmd.Flags().Changed("query") && advancedQuery == "" {
		return errors.New("--query is empty: give a query expression, or leave out --query to list every device")
	}
	if advancedQuery != "" && filters["advanced_query"] != "" {
		return errors.New("--query and --filter advanced_query:... are the same filter; use one")
	}

	client, err := newAuthedClient(cfg)
	if err != nil {
		return err
	}

	// A server that doesn't know the advanced query would answer with every
	// device, as if they all matched.
	if advancedQuery != "" || filters["advanced_query"] != "" {
		if err := requireAdvancedQuery(cmd.Context(), cfg, client, org, product); err != nil {
			return err
		}
	}

	result, err := client.ListDevices(cmd.Context(), org, product, api.ListDevicesOptions{
		Page:          page,
		PageSize:      pageSize,
		Sort:          sortColumn,
		SortDirection: sortDirection,
		Query:         advancedQuery,
		Filters:       filters,
	})
	if err != nil {
		return err
	}

	w := cmd.OutOrStdout()
	if cfg.Output == config.OutputJSON {
		return printJSON(w, result)
	}

	if p := result.Pagination; p != nil && p.HasInfo() {
		fmt.Fprintf(w, "Page %d of %d — %d device(s) total\n\n", p.Page, p.TotalPages, p.TotalCount)
	}

	if len(result.Devices) == 0 {
		if advancedQuery != "" || len(filters) > 0 {
			fmt.Fprintf(w, "No devices in %s/%s match the given --query/--filter.\n", org, product)
		} else {
			fmt.Fprintf(w, "No devices found in %s/%s.\n", org, product)
		}
		return nil
	}

	tw := newTableWriter(w)
	fmt.Fprintln(tw, "IDENTIFIER\tSTATUS\tVERSION")
	for _, d := range result.Devices {
		version := d.Version
		if version == "" {
			version = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", d.Identifier, d.ConnectionStatus, version)
	}
	return tw.Flush()
}
