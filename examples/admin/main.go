// Command admin gives the invoices a policy of their own, a daily reminder, and a
// second chance to the ones that failed for a reason that is over.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/adminclient"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const queue = "send-invoice"

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	client, err := adminclient.New(adminclient.Config{
		HTTPBaseURL: os.Getenv("CODEQ_URL"), // https://codeq.example.com
		Token:       os.Getenv("CODEQ_ADMIN_TOKEN"),
	})
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	topic, err := client.PutTopic(ctx, queue, adminclient.TopicPolicy{
		PriorityTiers: []int{0, 5},
		MaxAttempts:   8,
		Retry:         &adminclient.RetryPolicy{Policy: "exp_full_jitter", BaseSeconds: 5, MaxSeconds: 900},
		MaxConsumers:  20,
	})
	if err != nil {
		return err
	}
	fmt.Printf("%s is at version %d\n", topic.Name, topic.Version)

	if _, err := client.PutSchedule(ctx, "invoice-reminder", adminclient.ScheduleSpec{
		Cron:     "0 9 * * 1-5",
		Timezone: "Europe/Lisbon",
		Command:  "remind-invoice",
		Overlap:  "skip",
	}); err != nil {
		return err
	}
	return requeue(ctx, client, "connection refused")
}

// requeue gives the dead letters another try whose error has the text in it.
func requeue(ctx context.Context, client *adminclient.Client, text string) error {
	for task, err := range client.Tasks(ctx, queue, adminclient.TaskQuery{State: domain.QueueStateDLQ}) {
		if err != nil {
			return err
		}
		if !strings.Contains(task.Error, text) {
			continue
		}
		if _, err := client.RequeueTask(ctx, task.ID); err != nil {
			return fmt.Errorf("requeue %s: %w", task.ID, err)
		}
		fmt.Println("requeued", task.ID)
	}
	return nil
}
