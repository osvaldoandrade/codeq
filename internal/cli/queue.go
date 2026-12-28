package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/briandowns/spinner"
	"github.com/spf13/cobra"
)

type queueStats struct {
	Command    string `json:"command"`
	Ready      int64  `json:"ready"`
	Delayed    int64  `json:"delayed"`
	InProgress int64  `json:"inProgress"`
	DLQ        int64  `json:"dlq"`
}

func queueCmd(baseURL, producerToken, workerToken *string, admin *bool, security *tlsSettings, ui *ui) *cobra.Command {
	inspect := &cobra.Command{
		Use:     "inspect <event>",
		Short:   "Inspect queue depth",
		Example: "codeq queue inspect render_video",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			event := args[0]
			token := producerAuthToken(*producerToken, *workerToken)
			if token == "" {
				return errors.New("token is required (run `codeq auth login` or set token)")
			}
			c, err := newClient(*baseURL, *producerToken, *workerToken, *admin, security)
			if err != nil {
				return err
			}
			spin := spinner.New(spinner.CharSets[14], 120*time.Millisecond)
			spin.Suffix = " Inspecting queue..."
			spin.Start()
			status, resp, err := c.request("GET", "/v1/codeq/admin/queues/"+url.PathEscape(event), token, nil)
			spin.Stop()
			if err != nil {
				return err
			}
			if status >= 300 {
				return fmt.Errorf("error (%d): %s", status, string(resp))
			}
			var out queueStats
			if err := json.Unmarshal(resp, &out); err != nil {
				fmt.Println(string(resp))
				return nil //nolint:nilerr // a reply that is not the expected JSON is still shown to the operator
			}
			fmt.Printf("%s: %d | %s: %d | %s: %d | %s: %d\n",
				ui.ok("READY"), out.Ready,
				ui.warn("DELAYED"), out.Delayed,
				ui.info("IN_PROGRESS"), out.InProgress,
				ui.err("DLQ"), out.DLQ,
			)
			return nil
		},
	}

	cmd := &cobra.Command{
		Use:   "queue",
		Short: "Queue operations",
	}
	cmd.AddCommand(inspect)
	return cmd
}
