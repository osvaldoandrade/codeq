// Package cli implements the codeq command-line client: the cobra command
// tree, the HTTP client it drives, and the local profile configuration.
package cli

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/osvaldoandrade/codeq/internal/buildinfo"
)

// Execute runs the command tree against os.Args and exits non-zero when a
// command fails.
func Execute() {
	root, ui := newRootCmd()
	if err := root.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, ui.err("[ERROR]"), err.Error())
		os.Exit(1)
	}
}

// newRootCmd builds the command tree. Defaults come from the environment,
// then the saved profile, then flags.
func newRootCmd() (*cobra.Command, *ui) {
	baseURL := getenv("CODEQ_BASE_URL", "http://localhost:8080")
	admin := getenvBool("CODEQ_ADMIN", isLocalURL(baseURL))
	profileName := getenv("CODEQ_PROFILE", "")
	iamBaseURL := getenv("CODEQ_IAM_BASE_URL", defaultIAMBaseURL)
	// The help prints the default of a flag. So a secret of the environment is none:
	// PersistentPreRunE reads these three variables when a command runs.
	producerToken, workerToken, iamAPIKey := "producer-token", "", ""
	security := &tlsSettings{}
	ui := newUI()

	root := &cobra.Command{
		Use:   "codeq",
		Short: "codeQ CLI",
		Long:  "codeQ CLI for scheduling, workers, and queue operations.",
		// A non-empty Version makes cobra add the --version flag.
		Version: buildinfo.Get().String(),
	}
	root.SetVersionTemplate(versionTemplate)
	root.SetHelpTemplate(helpTemplate(ui))
	root.SilenceUsage = true

	root.PersistentFlags().StringVar(&baseURL, "base-url", baseURL, "Base URL for codeQ")
	root.PersistentFlags().StringVar(&iamBaseURL, "iam-base-url", iamBaseURL, "IAM base URL")
	root.PersistentFlags().StringVar(&iamAPIKey, "iam-api-key", iamAPIKey, "IAM API key (or CODEQ_IAM_API_KEY)")
	root.PersistentFlags().StringVar(&producerToken, "producer-token", producerToken, "Producer token (or CODEQ_PRODUCER_TOKEN)")
	root.PersistentFlags().StringVar(&workerToken, "worker-token", workerToken, "Worker token, a JWT (or CODEQ_WORKER_TOKEN)")
	root.PersistentFlags().BoolVar(&admin, "admin", admin, "Send X-Role: ADMIN (honored only by a server started with devAllowRoleHeader)")
	root.PersistentFlags().StringVar(&profileName, "profile", profileName, "Config profile")
	security.addFlags(root)

	root.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		cfg, _, _ := loadConfig()
		active := resolveProfileName(profileName, cfg)
		prof := cfg.Profiles[active]

		flags := cmd.Flags()
		if !flags.Changed("base-url") {
			if v := strings.TrimSpace(os.Getenv("CODEQ_BASE_URL")); v != "" {
				baseURL = v
			} else if prof.BaseURL != "" {
				baseURL = prof.BaseURL
			}
		}
		if !flags.Changed("iam-base-url") {
			if v := strings.TrimSpace(os.Getenv("CODEQ_IAM_BASE_URL")); v != "" {
				iamBaseURL = v
			} else if prof.IAMBaseURL != "" {
				iamBaseURL = prof.IAMBaseURL
			}
		}
		if !flags.Changed("iam-api-key") {
			if v := strings.TrimSpace(os.Getenv("CODEQ_IAM_API_KEY")); v != "" {
				iamAPIKey = v
			} else if prof.IAMAPIKey != "" {
				iamAPIKey = prof.IAMAPIKey
			}
		}
		if prof.Auth.Login.URLTemplate == "" {
			prof.Auth.Login = defaultLoginConfig(prof.IAMBaseURL)
		}
		if prof.Auth.Exchange.URLTemplate == "" {
			prof.Auth.Exchange = defaultExchangeConfig(prof.IAMBaseURL)
		}
		if !flags.Changed("producer-token") {
			if v := strings.TrimSpace(os.Getenv("CODEQ_PRODUCER_TOKEN")); v != "" {
				producerToken = v
			} else if prof.ProducerToken != "" {
				producerToken = prof.ProducerToken
			} else if prof.Token != "" {
				producerToken = prof.Token
			}
		}
		if !flags.Changed("worker-token") {
			if v := strings.TrimSpace(os.Getenv("CODEQ_WORKER_TOKEN")); v != "" {
				workerToken = v
			} else if prof.WorkerToken != "" {
				workerToken = prof.WorkerToken
			} else if prof.Token != "" {
				workerToken = prof.Token
			}
		}
		if !flags.Changed("admin") {
			if v := strings.TrimSpace(os.Getenv("CODEQ_ADMIN")); v != "" {
				admin = getenvBool("CODEQ_ADMIN", admin)
			} else if prof.Admin {
				admin = true
			} else if isLocalURL(baseURL) {
				admin = true
			}
		}
		security.useSaved(cmd, prof.TLS)
		if !flags.Changed("profile") && profileName == "" && active != "" {
			profileName = active
		}
		return nil
	}

	root.AddCommand(initCmd(&profileName, &iamBaseURL, &iamAPIKey, security, ui))
	root.AddCommand(authCmd(&profileName, &iamBaseURL, &iamAPIKey, ui))
	root.AddCommand(taskCmd(&baseURL, &producerToken, &workerToken, &admin, security, ui))
	root.AddCommand(workerCmd(&baseURL, &producerToken, &workerToken, &admin, security, ui))
	root.AddCommand(queueCmd(&baseURL, &producerToken, &workerToken, &admin, security, ui))
	root.AddCommand(clusterCmd(&baseURL, &producerToken, &workerToken, &admin, security))
	root.AddCommand(adminCmd(&baseURL, &producerToken, &workerToken, &admin, security))
	root.AddCommand(installCmd(ui))
	root.AddCommand(versionCmd())

	return root, ui
}
