package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/briandowns/spinner"
	"github.com/spf13/cobra"
)

type taskResp struct {
	ID      string `json:"id"`
	Command string `json:"command"`
	Payload string `json:"payload"`
	Status  string `json:"status"`
}

func taskCmd(baseURL, producerToken, workerToken *string, admin *bool, security *tlsSettings, ui *ui) *cobra.Command {
	task := &cobra.Command{
		Use:   "task",
		Short: "Task operations",
	}

	var (
		event            string
		payload          string
		priority         int
		webhook          string
		maxAttempts      int
		idempotencyKey   string
		runAt            string
		delaySeconds     int
		concurrencyKey   string
		concurrencyLimit int
	)

	create := &cobra.Command{
		Use:     "create",
		Short:   "Create a task",
		Example: "codeq task create --event render_video --priority 5 --payload '{\"jobId\":500}'",
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(event) == "" {
				return errors.New("event is required")
			}
			if strings.TrimSpace(payload) == "" {
				return errors.New("payload is required")
			}
			var payloadJSON json.RawMessage // as it was typed, with every digit of its numbers
			if err := json.Unmarshal([]byte(payload), &payloadJSON); err != nil {
				return fmt.Errorf("invalid payload JSON: %w", err)
			}

			token := producerAuthToken(*producerToken, *workerToken)
			if token == "" {
				return errors.New("token is required (run `codeq auth login` or set token)")
			}
			c, err := newClient(*baseURL, *producerToken, *workerToken, *admin, security)
			if err != nil {
				return err
			}
			body := map[string]any{
				"command":  event,
				"payload":  payloadJSON,
				"priority": priority,
			}
			if webhook != "" {
				body["webhook"] = webhook
			}
			if maxAttempts > 0 {
				body["maxAttempts"] = maxAttempts
			}
			if idempotencyKey != "" {
				body["idempotencyKey"] = idempotencyKey
			}
			if runAt != "" {
				body["runAt"] = runAt
			}
			if delaySeconds > 0 {
				body["delaySeconds"] = delaySeconds
			}
			if concurrencyKey != "" {
				body["concurrencyKey"] = concurrencyKey
			}
			if concurrencyLimit != 0 {
				body["concurrencyLimit"] = concurrencyLimit
			}

			spin := spinner.New(spinner.CharSets[14], 120*time.Millisecond)
			spin.Suffix = " Enqueueing task..."
			spin.Start()
			status, resp, err := c.request("POST", "/v1/codeq/tasks", token, body)
			spin.Stop()
			if err != nil {
				return err
			}
			if status >= 300 {
				return fmt.Errorf("error (%d): %s", status, string(resp))
			}
			var out taskResp
			if err := json.Unmarshal(resp, &out); err != nil {
				fmt.Println(string(resp))
				return nil //nolint:nilerr // a reply that is not the expected JSON is still shown to the operator
			}
			fmt.Printf("%s Task created: %s\n", ui.ok("[OK]"), out.ID)
			return nil
		},
	}
	create.Flags().StringVar(&event, "event", "", "Event/command name")
	create.Flags().StringVar(&payload, "payload", "", "JSON payload")
	create.Flags().IntVar(&priority, "priority", 0, "Priority (0-9)")
	create.Flags().StringVar(&webhook, "webhook", "", "Result webhook URL")
	create.Flags().IntVar(&maxAttempts, "max-attempts", 0, "Max attempts")
	create.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "Idempotency key")
	create.Flags().StringVar(&runAt, "run-at", "", "RFC3339 timestamp when the task becomes visible to workers")
	create.Flags().IntVar(&delaySeconds, "delay-seconds", 0, "Delay in seconds before the task becomes visible to workers")
	create.Flags().StringVar(&concurrencyKey, "concurrency-key", "", "Key of tasks of which only so many run at once, for example a customer")
	create.Flags().IntVar(&concurrencyLimit, "concurrency-limit", 0, "How many tasks of the concurrency key run at once (1-10000, default: what the topic says, or 1)")

	get := &cobra.Command{
		Use:   "get <id>",
		Short: "Get a task",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := args[0]
			token := producerAuthToken(*producerToken, *workerToken)
			if token == "" {
				return errors.New("token is required (run `codeq auth login` or set token)")
			}
			c, err := newClient(*baseURL, *producerToken, *workerToken, *admin, security)
			if err != nil {
				return err
			}
			spin := spinner.New(spinner.CharSets[14], 120*time.Millisecond)
			spin.Suffix = " Fetching task..."
			spin.Start()
			status, resp, err := c.request("GET", "/v1/codeq/tasks/"+url.PathEscape(id), token, nil)
			spin.Stop()
			if err != nil {
				return err
			}
			if status >= 300 {
				return fmt.Errorf("error (%d): %s", status, string(resp))
			}
			fmt.Println(string(resp))
			return nil
		},
	}

	result := &cobra.Command{
		Use:   "result <id>",
		Short: "Get a task result",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := args[0]
			token := producerAuthToken(*producerToken, *workerToken)
			if token == "" {
				return errors.New("token is required (run `codeq auth login` or set token)")
			}
			c, err := newClient(*baseURL, *producerToken, *workerToken, *admin, security)
			if err != nil {
				return err
			}
			spin := spinner.New(spinner.CharSets[14], 120*time.Millisecond)
			spin.Suffix = " Fetching result..."
			spin.Start()
			status, resp, err := c.request("GET", "/v1/codeq/tasks/"+url.PathEscape(id)+"/result", token, nil)
			spin.Stop()
			if err != nil {
				return err
			}
			if status >= 300 {
				return fmt.Errorf("error (%d): %s", status, string(resp))
			}
			fmt.Println(string(resp))
			return nil
		},
	}

	task.AddCommand(create, get, result)
	return task
}
