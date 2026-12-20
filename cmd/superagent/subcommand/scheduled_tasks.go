package subcommand

import (
	"net/http"
	"net/url"
	"strconv"

	"github.com/spf13/cobra"

	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
)

func newScheduledTasks() *cobra.Command {
	const collection = coreserver.APIPrefix + "/scheduled-tasks"
	var operator operatorTarget
	var operationID, issue string
	var limit int
	var cursor string
	var newest bool
	cmd := &cobra.Command{Use: "scheduled-tasks", Short: "Read and trigger Core scheduled tasks"}
	operator.addFlags(cmd.PersistentFlags())
	list := &cobra.Command{
		Use: "list", Short: "List scheduled tasks", Args: cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			q := url.Values{}
			if issue != "" {
				q.Set("ownerType", "issue")
				q.Set("ownerId", issue)
			}
			return operator.request(command, http.MethodGet, collection+encodeRecordPage(command, q, limit, cursor, newest), nil)
		},
	}
	list.Flags().StringVar(&issue, "issue-id", "", "Filter by owning Issue ID")
	get := &cobra.Command{
		Use: "get TASK_ID", Short: "Read a scheduled task", Args: cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			return operator.request(command, http.MethodGet, collection+"/"+url.PathEscape(args[0]), nil)
		},
	}
	history := &cobra.Command{
		Use: "trigger-messages TASK_ID", Short: "List Trigger Messages produced by a scheduled task", Args: cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			path := collection + "/" + url.PathEscape(args[0]) + "/trigger-messages" + encodeRecordPage(command, url.Values{}, limit, cursor, newest)
			return operator.request(command, http.MethodGet, path, nil)
		},
	}
	for _, command := range []*cobra.Command{list, history} {
		command.Flags().IntVar(&limit, "limit", 50, "Page size (1–200)")
		command.Flags().StringVar(&cursor, "cursor", "", "Opaque continuation cursor")
		command.Flags().BoolVar(&newest, "newest", false, "List newest records first")
	}
	trigger := &cobra.Command{
		Use: "trigger TASK_ID", Short: "Trigger a scheduled task immediately", Args: cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			input := struct {
				OperationID string `json:"operationId"`
			}{OperationID: operationID}
			return operator.request(command, http.MethodPost, collection+"/"+url.PathEscape(args[0])+"/trigger", input)
		},
	}
	trigger.Flags().StringVar(&operationID, "operation-id", "", "Stable ID for this trigger request")
	_ = trigger.MarkFlagRequired("operation-id")
	cmd.AddCommand(list, get, history, trigger)
	return cmd
}

func encodeRecordPage(command *cobra.Command, q url.Values, limit int, cursor string, newest bool) string {
	if command.Flags().Changed("limit") {
		q.Set("limit", strconv.Itoa(limit))
	}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	if newest {
		q.Set("order", "newest")
	}
	if len(q) == 0 {
		return ""
	}
	return "?" + q.Encode()
}
