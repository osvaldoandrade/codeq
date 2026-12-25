package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/schollz/progressbar/v3"
	"github.com/spf13/cobra"
)

func workerCmd(baseURL, producerToken, workerToken *string, admin *bool, security *tlsSettings, ui *ui) *cobra.Command {
	var (
		events      string
		concurrency int
		leaseSec    int
		waitSec     int
		ackMode     string
		nackDelay   int
	)

	start := &cobra.Command{
		Use:     "start",
		Short:   "Start a worker (polling)",
		Example: "codeq worker start --events render_video --concurrency 5",
		RunE: func(cmd *cobra.Command, args []string) error {
			tokenSource := "worker"
			token := strings.TrimSpace(*workerToken)
			if token == "" && strings.TrimSpace(*producerToken) != "" {
				tokenSource = "producer"
				token = strings.TrimSpace(*producerToken)
			}
			if token == "" {
				return errors.New("token is required (run `codeq auth login` or set token)")
			}
			ev := splitEvents(events)
			if len(ev) == 0 {
				return errors.New("events are required")
			}
			if concurrency <= 0 {
				concurrency = 1
			}
			if leaseSec <= 0 {
				leaseSec = 60
			}
			if waitSec < 0 {
				waitSec = 0
			}
			switch ackMode {
			case "complete", "abandon", "nack", "none":
			default:
				return errors.New("ack must be one of: complete, abandon, nack, none")
			}

			c, err := newClient(*baseURL, *producerToken, token, *admin, security)
			if err != nil {
				return err
			}
			bar := progressbar.NewOptions(concurrency,
				progressbar.OptionSetDescription("Starting worker pool"),
				progressbar.OptionSetWidth(18),
				progressbar.OptionShowCount(),
				progressbar.OptionClearOnFinish(),
			)
			for range concurrency {
				_ = bar.Add(1)
			}
			fmt.Printf("%s Worker connected. Listening... (token: %s)\n", ui.info("[INFO]"), tokenSource)

			ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer cancel()

			var wg sync.WaitGroup
			for range concurrency {
				wg.Add(1)
				go func() {
					defer wg.Done()
					workerLoop(ctx, c, ev, leaseSec, waitSec, ackMode, nackDelay, ui)
				}()
			}

			<-ctx.Done()
			fmt.Println(ui.warn("[WARN]"), "Stopping...")
			wg.Wait()
			return nil
		},
	}

	start.Flags().StringVar(&events, "events", "", "Comma-separated event list")
	start.Flags().IntVar(&concurrency, "concurrency", 1, "Number of worker threads")
	start.Flags().IntVar(&leaseSec, "lease-seconds", 60, "Lease seconds")
	start.Flags().IntVar(&waitSec, "wait-seconds", 10, "Long-poll wait seconds (0-30)")
	start.Flags().StringVar(&ackMode, "ack", "abandon", "Ack mode: complete|abandon|nack|none")
	start.Flags().IntVar(&nackDelay, "nack-delay", 5, "Delay seconds for nack")

	cmd := &cobra.Command{
		Use:   "worker",
		Short: "Worker operations",
	}
	cmd.AddCommand(start)
	return cmd
}

func workerLoop(ctx context.Context, c *client, events []string, leaseSec int, waitSec int, ackMode string, nackDelay int, ui *ui) {
	payload := map[string]any{
		"commands":     events,
		"leaseSeconds": leaseSec,
		"waitSeconds":  waitSec,
	}
	var lastErr time.Time
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		status, resp, err := c.request("POST", "/v1/codeq/tasks/claim", c.workerToken, payload)
		if err != nil {
			if time.Since(lastErr) > 3*time.Second {
				fmt.Printf("%s claim error: %s\n", ui.warn("[WARN]"), err.Error())
				lastErr = time.Now()
			}
			time.Sleep(1 * time.Second)
			continue
		}
		if status == http.StatusNoContent {
			continue
		}
		if status != http.StatusOK {
			if time.Since(lastErr) > 3*time.Second {
				fmt.Printf("%s claim denied (%d): %s\n", ui.warn("[WARN]"), status, strings.TrimSpace(string(resp)))
				lastErr = time.Now()
			}
			time.Sleep(1 * time.Second)
			continue
		}
		var task taskResp
		if err := json.Unmarshal(resp, &task); err != nil {
			time.Sleep(1 * time.Second)
			continue
		}
		fmt.Printf("%s Task claimed: %s (%s)\n", ui.ok("[OK]"), task.ID, task.Command)
		switch ackMode {
		case "complete":
			_, _, _ = c.request("POST", "/v1/codeq/tasks/"+url.PathEscape(task.ID)+"/result", c.workerToken, map[string]any{
				"status": "COMPLETED",
				"result": map[string]any{
					"handledBy": "codeq",
					"ts":        time.Now().UTC().Format(time.RFC3339),
				},
			})
		case "nack":
			_, _, _ = c.request("POST", "/v1/codeq/tasks/"+url.PathEscape(task.ID)+"/nack", c.workerToken, map[string]any{
				"delaySeconds": nackDelay,
				"reason":       "codeq",
			})
		case "abandon":
			_, _, _ = c.request("POST", "/v1/codeq/tasks/"+url.PathEscape(task.ID)+"/abandon", c.workerToken, nil)
		case "none":
		}
	}
}

func splitEvents(s string) []string {
	var out []string
	for _, e := range strings.Split(s, ",") {
		e = strings.TrimSpace(e)
		if e != "" {
			out = append(out, e)
		}
	}
	return out
}
