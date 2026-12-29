package cli

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/osvaldoandrade/codeq/internal/buildinfo"
)

// defaultIdentityAudience is the audience of the producer tokens that codeq
// auth login asks for.
const defaultIdentityAudience = "codeq-producer"

const (
	// publishedImage is what Docker runs. A chart runs the image of its own
	// release instead.
	publishedImage = "ghcr.io/osvaldoandrade/codeq-service:latest"
	// publishedChart has a version for every release of codeQ, from v0.8.0 on.
	publishedChart = "oci://ghcr.io/osvaldoandrade/charts/codeq"
	// localImage is what --build makes.
	localImage = "codeq-service:local"
	// checkoutChart is the chart next to a CLI that was built from a checkout.
	checkoutChart = "./helm/codeq"
)

// devToken is what both of the tokens of the dev size are.
const devToken = "dev-token"

// The tokens of the dev size. They name the same tenant: a worker only sees
// the tasks of its own, and without a name each token would have a tenant to
// itself.
const (
	devProducerAuthConfig = `{"token":"dev-token","subject":"producer-dev","email":"dev@codeq.local","raw":{"role":"ADMIN","tenantId":"dev-tenant"}}`
	devWorkerAuthConfig   = `{"token":"dev-token","subject":"worker-dev","scopes":["codeq:claim","codeq:heartbeat","codeq:abandon","codeq:nack","codeq:result"],"eventTypes":["*"],"raw":{"tenantId":"dev-tenant"}}`
)

type installOptions struct {
	Target             string
	Size               string
	Release            string
	Namespace          string
	Chart              string
	OutputDir          string
	Image              string
	Domain             string
	IdentityServiceURL string
	IdentityAudience   string
	WorkerJwksURL      string
	WorkerIssuer       string
	WorkerAudience     string
	WebhookHmacSecret  string
	Build              bool
	BuildContext       string
	Execute            bool
	NoPrompt           bool
}

type installProfile struct {
	Name        string
	Description string
	// Replicas is what the chart accepts: one node, or a Raft cluster of three
	// or five.
	Replicas            int
	CPURequest          string
	MemoryRequest       string
	CPULimit            string
	MemoryLimit         string
	ArtifactsEnabled    bool
	ArtifactsSize       string
	RequeueInspectLimit int
	DevAuth             bool
}

type installBundle struct {
	OutputDir    string
	Files        []string
	BuildCommand []string
	Command      []string
	Warnings     []string
}

func (a *app) installCmd() *cobra.Command {
	opts := installOptions{
		Target:             "",
		Size:               "small",
		Release:            "codeq",
		Namespace:          "codeq",
		Chart:              defaultChart(buildinfo.Get().Version),
		OutputDir:          "codeq-install",
		IdentityServiceURL: "https://issuer.example.com",
		IdentityAudience:   defaultIdentityAudience,
		WorkerJwksURL:      "https://issuer.example.com/.well-known/jwks.json",
		WorkerIssuer:       "https://issuer.example.com",
		WorkerAudience:     "codeq-worker",
	}

	cmd := &cobra.Command{
		Use:   "install",
		Short: "Write the files to run a server with Docker or Kubernetes",
		Long: "Writes a stack for Docker Compose, or the values for the Helm chart, and prints the command that starts it.\n" +
			"With --execute it runs that command as well.\n\n" +
			"The size dev is for a machine of a developer: one node, and the token dev-token for everything. With --execute\n" +
			"the profile is for that server then, unless it has the address or a token of another one.",
		Example: "codeq install --target docker --size dev --execute --no-prompt",
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			sizeChanged := cmd.Flags().Changed("size")
			targetChanged := cmd.Flags().Changed("target")
			imageChanged := cmd.Flags().Changed("image")
			if !targetChanged && opts.Target == "" {
				opts.Target = "docker"
			}
			opts.Target = normalizeInstallTarget(opts.Target)
			if !sizeChanged {
				if opts.Target == "docker" {
					opts.Size = "dev"
				} else {
					opts.Size = "small"
				}
			}

			if asks := newDialog(cmd); !opts.NoPrompt && asks.screen != nil {
				if err := runInstallWizard(asks, &opts); err != nil {
					return err
				}
			}

			opts.Target = normalizeInstallTarget(opts.Target)
			opts.Size = strings.ToLower(strings.TrimSpace(opts.Size))
			profile, err := installProfileFor(opts.Size)
			if err != nil {
				return err
			}
			if opts.Target != "docker" && opts.Target != "kubernetes" {
				return errors.New("target must be one of: docker, kubernetes")
			}
			if opts.Build {
				if opts.Target != "docker" {
					return errors.New("--build is only supported with --target docker")
				}
				if !imageChanged {
					opts.Image = localImage
				}
			}
			if strings.TrimSpace(opts.WebhookHmacSecret) == "" {
				secret, err := randomHex(32)
				if err != nil {
					return err
				}
				opts.WebhookHmacSecret = secret
			}

			bundle, err := writeInstallBundle(opts, profile)
			if err != nil {
				return err
			}
			printInstallBundle(out, bundle, a.ui)
			if !opts.Execute {
				return nil
			}
			if err := validateExecutableInstall(opts, profile); err != nil {
				return err
			}
			for _, command := range [][]string{bundle.BuildCommand, bundle.Command} {
				if len(command) == 0 {
					continue
				}
				_, _ = fmt.Fprintf(out, "%s Running: %s\n", a.info("[INFO]"), shellJoin(command))
				if err := runInstallCommand(cmd, command); err != nil {
					return err
				}
			}
			if !profile.DevAuth {
				return nil
			}
			return a.useDevServer(out, opts)
		},
	}

	cmd.Flags().StringVar(&opts.Target, "target", opts.Target, "Install target: docker|kubernetes")
	cmd.Flags().StringVar(&opts.Size, "size", opts.Size, "Install size: dev|small|medium|large")
	cmd.Flags().StringVar(&opts.Release, "release", opts.Release, "Helm release name")
	cmd.Flags().StringVar(&opts.Namespace, "namespace", opts.Namespace, "Kubernetes namespace")
	cmd.Flags().StringVar(&opts.Chart, "chart", opts.Chart, "Helm chart: a path, or a reference such as "+publishedChart)
	cmd.Flags().StringVar(&opts.OutputDir, "output-dir", opts.OutputDir, "Directory for generated install files")
	cmd.Flags().StringVar(&opts.Image, "image", opts.Image, "codeQ server image (default "+publishedImage+" for docker, the one of the chart's release for kubernetes)")
	cmd.Flags().StringVar(&opts.Domain, "domain", opts.Domain, "Ingress host for Kubernetes")
	cmd.Flags().StringVar(&opts.IdentityServiceURL, "identity-service-url", opts.IdentityServiceURL, "Producer identity service base URL")
	cmd.Flags().StringVar(&opts.IdentityAudience, "identity-audience", opts.IdentityAudience, "Producer token audience")
	cmd.Flags().StringVar(&opts.WorkerJwksURL, "worker-jwks-url", opts.WorkerJwksURL, "Worker JWKS URL")
	cmd.Flags().StringVar(&opts.WorkerIssuer, "worker-issuer", opts.WorkerIssuer, "Worker token issuer")
	cmd.Flags().StringVar(&opts.WorkerAudience, "worker-audience", opts.WorkerAudience, "Worker token audience")
	cmd.Flags().StringVar(&opts.WebhookHmacSecret, "webhook-hmac-secret", opts.WebhookHmacSecret, "Webhook HMAC secret; generated when empty")
	cmd.Flags().BoolVar(&opts.Build, "build", false, "Build the codeQ server image locally with docker build before launching (target=docker)")
	cmd.Flags().StringVar(&opts.BuildContext, "build-context", "", "Docker build context (defaults to repo root)")
	cmd.Flags().BoolVar(&opts.Execute, "execute", false, "Run docker compose or helm after generating files")
	cmd.Flags().BoolVar(&opts.NoPrompt, "no-prompt", false, "Disable interactive wizard prompts")
	takesOnly(cmd, "target", "docker", "kubernetes")
	takesOnly(cmd, "size", "dev", "small", "medium", "large")
	return cmd
}

func installProfiles() map[string]installProfile {
	return map[string]installProfile{
		"dev": {
			Name:                "dev",
			Description:         "single-node development stack with static dev tokens",
			Replicas:            1,
			CPURequest:          "100m",
			MemoryRequest:       "256Mi",
			CPULimit:            "500m",
			MemoryLimit:         "512Mi",
			ArtifactsSize:       "1Gi",
			RequeueInspectLimit: 200,
			DevAuth:             true,
		},
		"small": {
			Name:                "small",
			Description:         "production install on a single node",
			Replicas:            1,
			CPURequest:          "250m",
			MemoryRequest:       "512Mi",
			CPULimit:            "1",
			MemoryLimit:         "1Gi",
			ArtifactsSize:       "5Gi",
			RequeueInspectLimit: 200,
		},
		"medium": {
			Name:                "medium",
			Description:         "production install on a Raft cluster of three nodes",
			Replicas:            3,
			CPURequest:          "500m",
			MemoryRequest:       "1Gi",
			CPULimit:            "2",
			MemoryLimit:         "2Gi",
			ArtifactsEnabled:    true,
			ArtifactsSize:       "20Gi",
			RequeueInspectLimit: 500,
		},
		"large": {
			Name:                "large",
			Description:         "production install on a Raft cluster of five nodes",
			Replicas:            5,
			CPURequest:          "1",
			MemoryRequest:       "2Gi",
			CPULimit:            "4",
			MemoryLimit:         "4Gi",
			ArtifactsEnabled:    true,
			ArtifactsSize:       "100Gi",
			RequeueInspectLimit: 1000,
		},
	}
}

func installProfileFor(size string) (installProfile, error) {
	profile, ok := installProfiles()[strings.ToLower(strings.TrimSpace(size))]
	if !ok {
		return installProfile{}, errors.New("size must be one of: dev, small, medium, large")
	}
	return profile, nil
}

func runInstallWizard(asks *dialog, opts *installOptions) error {
	_, _ = fmt.Fprintln(asks.out, "codeQ install wizard")
	opts.Target = asks.choice("Target (docker/kubernetes)", emptyOr(opts.Target, "docker"), "docker", "kubernetes", "k8s", "helm")
	opts.Target = normalizeInstallTarget(opts.Target)
	defaultSize := "small"
	if opts.Target == "docker" {
		defaultSize = "dev"
	}
	opts.Size = asks.choice("Size (dev/small/medium/large)", emptyOr(opts.Size, defaultSize), "dev", "small", "medium", "large")
	opts.OutputDir = asks.text("Output directory", emptyOr(opts.OutputDir, "codeq-install"))
	if opts.Target == "docker" {
		opts.Build = asks.yes("Build server image locally with docker build", opts.Build)
		defaultImage := publishedImage
		if opts.Build {
			defaultImage = localImage
		}
		opts.Image = asks.text("Server image", emptyOr(opts.Image, defaultImage))
	}

	if opts.Target == "kubernetes" {
		opts.Release = asks.text("Helm release", emptyOr(opts.Release, "codeq"))
		opts.Namespace = asks.text("Namespace", emptyOr(opts.Namespace, "codeq"))
		opts.Chart = asks.text("Chart", opts.Chart)
		opts.Image = asks.text("Server image (blank for the one of the chart)", opts.Image)
		opts.Domain = asks.text("Ingress host (optional)", opts.Domain)
	}

	profile, err := installProfileFor(opts.Size)
	if err != nil {
		return err
	}
	if !profile.DevAuth {
		opts.IdentityServiceURL = asks.text("Identity service URL", opts.IdentityServiceURL)
		opts.IdentityAudience = asks.text("Producer audience", emptyOr(opts.IdentityAudience, defaultIdentityAudience))
		opts.WorkerJwksURL = asks.text("Worker JWKS URL", opts.WorkerJwksURL)
		opts.WorkerIssuer = asks.text("Worker issuer", opts.WorkerIssuer)
		opts.WorkerAudience = asks.text("Worker audience", emptyOr(opts.WorkerAudience, "codeq-worker"))
	}
	if opts.WebhookHmacSecret == "" {
		opts.WebhookHmacSecret = asks.text("Webhook HMAC secret (blank to generate)", "")
	}
	opts.Execute = asks.yes("Run install command now", opts.Execute)
	return nil
}

func normalizeInstallTarget(target string) string {
	switch strings.ToLower(strings.TrimSpace(target)) {
	case "", "docker", "compose", "docker-compose":
		return "docker"
	case "k8s", "kubernetes", "helm":
		return "kubernetes"
	default:
		return strings.ToLower(strings.TrimSpace(target))
	}
}

func writeInstallBundle(opts installOptions, profile installProfile) (installBundle, error) {
	outDir := filepath.Clean(opts.OutputDir)
	if outDir == "." || outDir == "" {
		outDir = "codeq-install"
	}
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return installBundle{}, err
	}
	if opts.Target == "kubernetes" {
		return writeHelmInstallBundle(opts, profile, outDir)
	}
	return writeDockerInstallBundle(opts, profile, outDir)
}

func writeDockerInstallBundle(opts installOptions, profile installProfile, outDir string) (installBundle, error) {
	composePath := filepath.Join(outDir, "compose.yaml")
	envPath := filepath.Join(outDir, ".env")
	if err := os.WriteFile(composePath, []byte(renderDockerInstallCompose()), 0o600); err != nil {
		return installBundle{}, err
	}
	if err := os.WriteFile(envPath, []byte(renderDockerInstallEnv(opts, profile)), 0o600); err != nil {
		return installBundle{}, err
	}
	bundle := installBundle{
		OutputDir: outDir,
		Files:     []string{composePath, envPath},
		Command:   []string{"docker", "compose", "--env-file", envPath, "-f", composePath, "up", "-d"},
	}
	if opts.Build {
		ctx := strings.TrimSpace(opts.BuildContext)
		if ctx == "" {
			ctx = "."
		}
		bundle.BuildCommand = []string{"docker", "build", "-t", opts.Image, ctx}
	}
	if profile.Name == "medium" || profile.Name == "large" {
		bundle.Warnings = append(bundle.Warnings, "Docker Compose is generated as a single-node server install; use --target kubernetes for multi-replica production.")
	}
	return bundle, nil
}

func writeHelmInstallBundle(opts installOptions, profile installProfile, outDir string) (installBundle, error) {
	valuesPath := filepath.Join(outDir, "values.yaml")
	values := renderHelmInstallValues(opts, profile)
	if err := os.WriteFile(valuesPath, []byte(values), 0o600); err != nil {
		return installBundle{}, err
	}
	command := []string{"helm", "upgrade", "--install", opts.Release, opts.Chart}
	if version := buildinfo.Get().Version; opts.Chart == publishedChart && releaseVersion.MatchString(version) {
		// The chart of the release that this CLI is from. Without a version Helm
		// takes the newest one, which can have other values.
		command = append(command, "--version", version)
	}
	bundle := installBundle{
		OutputDir: outDir,
		Files:     []string{valuesPath},
		Command: append(command,
			"--namespace", opts.Namespace,
			"--create-namespace",
			"-f", valuesPath),
	}
	if profile.Replicas > 1 {
		bundle.Warnings = append(bundle.Warnings, "The nodes of the cluster replicate in plaintext, and values.yaml says that this is meant (config.raft.allowInsecure). "+
			"Keep everyone but the nodes from port 7000, or give the nodes certificates: \"TLS\" in the README of the chart says how.")
	}
	return bundle, nil
}

// plaintextRaft is what the values of a cluster say about the port between its
// nodes. codeq install has no certificates to give them, and neither the chart
// nor the server goes on with plaintext there that nobody has said is meant.
const plaintextRaft = `  # The nodes replicate the tasks on port 7000 in plaintext, and this says that
  # it is meant. Something else has to keep everyone but the nodes from that port,
  # such as networkPolicy.enabled or a service mesh. Better, give the nodes
  # certificates and delete this: "TLS" in the README of the chart says how.
  raft:
    allowInsecure: true
`

func renderDockerInstallCompose() string {
	return `name: codeq

services:
  codeq:
    image: ${CODEQ_IMAGE}
    ports:
      - "${CODEQ_PORT:-8080}:8080"
      # The gRPC streams of workers and of producers.
      - "${CODEQ_WORKER_STREAM_PORT:-9091}:9091"
      - "${CODEQ_PRODUCER_STREAM_PORT:-9092}:9092"
    environment:
      PORT: "8080"
      WORKER_STREAM_ADDR: ":9091"
      PRODUCER_STREAM_ADDR: ":9092"
      CODEQ_ENV: ${CODEQ_ENV}
      LOG_LEVEL: ${CODEQ_LOG_LEVEL}
      LOG_FORMAT: json
      PERSISTENCE_PROVIDER: pebble
      PERSISTENCE_CONFIG: '{"path":"/var/lib/codeq/pebble"}'
      IDENTITY_SERVICE_URL: ${IDENTITY_SERVICE_URL}
      IDENTITY_AUDIENCE: ${IDENTITY_AUDIENCE}
      WORKER_JWKS_URL: ${WORKER_JWKS_URL}
      WORKER_ISSUER: ${WORKER_ISSUER}
      WORKER_AUDIENCE: ${WORKER_AUDIENCE}
      WEBHOOK_HMAC_SECRET: ${WEBHOOK_HMAC_SECRET}
      WEBHOOKS_ALLOWED_HOSTS: ${WEBHOOKS_ALLOWED_HOSTS:-}
      WEBHOOKS_DENY_PRIVATE_NETWORKS: ${WEBHOOKS_DENY_PRIVATE_NETWORKS:-}
      LOCAL_ARTIFACTS_DIR: /var/lib/codeq/artifacts
      DEFAULT_LEASE_SECONDS: ${DEFAULT_LEASE_SECONDS}
      REQUEUE_INSPECT_LIMIT: ${REQUEUE_INSPECT_LIMIT}
      MAX_ATTEMPTS_DEFAULT: ${MAX_ATTEMPTS_DEFAULT}
      BACKOFF_POLICY: ${BACKOFF_POLICY}
      BACKOFF_BASE_SECONDS: ${BACKOFF_BASE_SECONDS}
      BACKOFF_MAX_SECONDS: ${BACKOFF_MAX_SECONDS}
      PRODUCER_AUTH_PROVIDER: ${PRODUCER_AUTH_PROVIDER:-}
      PRODUCER_AUTH_CONFIG: ${PRODUCER_AUTH_CONFIG:-}
      WORKER_AUTH_PROVIDER: ${WORKER_AUTH_PROVIDER:-}
      WORKER_AUTH_CONFIG: ${WORKER_AUTH_CONFIG:-}
      TRACING_ENABLED: ${TRACING_ENABLED}
      TRACING_SERVICE_NAME: codeq
      TRACING_OTLP_ENDPOINT: ${TRACING_OTLP_ENDPOINT:-}
      TRACING_OTLP_INSECURE: ${TRACING_OTLP_INSECURE}
      TRACING_SAMPLE_RATIO: ${TRACING_SAMPLE_RATIO}
    volumes:
      - codeq-artifacts:/var/lib/codeq/artifacts
      - codeq-pebble:/var/lib/codeq/pebble
    restart: unless-stopped
    # Longer than the server takes to stop (shutdown.gracePeriodSeconds, 30 unless you
    # set it). Docker kills it after 10 seconds otherwise.
    stop_grace_period: 40s
    networks:
      - codeq

volumes:
  codeq-artifacts:
  codeq-pebble:

networks:
  codeq:
    driver: bridge
`
}

func renderDockerInstallEnv(opts installOptions, profile installProfile) string {
	envMode := "prod"
	logLevel := "info"
	identityURL := opts.IdentityServiceURL
	workerJwksURL := opts.WorkerJwksURL
	workerIssuer := opts.WorkerIssuer
	producerAuthProvider := ""
	producerAuthConfig := ""
	workerAuthProvider := ""
	workerAuthConfig := ""
	denyPrivateNetworks := "true"
	if profile.DevAuth {
		envMode = "dev"
		logLevel = "debug"
		identityURL = "http://api.codecompany.ai"
		workerJwksURL = ""
		workerIssuer = ""
		producerAuthProvider = "static"
		producerAuthConfig = devProducerAuthConfig
		workerAuthProvider = "static"
		workerAuthConfig = devWorkerAuthConfig
		// The receivers of a development stack run next to it.
		denyPrivateNetworks = "false"
	}
	lines := []string{
		envKV("CODEQ_IMAGE", emptyOr(opts.Image, publishedImage)),
		envKV("CODEQ_PORT", "8080"),
		envKV("CODEQ_WORKER_STREAM_PORT", "9091"),
		envKV("CODEQ_PRODUCER_STREAM_PORT", "9092"),
		envKV("CODEQ_ENV", envMode),
		envKV("CODEQ_LOG_LEVEL", logLevel),
		envKV("PERSISTENCE_PROVIDER", "pebble"),
		envKV("PERSISTENCE_CONFIG", `{"path":"/var/lib/codeq/pebble"}`),
		envKV("IDENTITY_SERVICE_URL", identityURL),
		envKV("IDENTITY_AUDIENCE", emptyOr(opts.IdentityAudience, defaultIdentityAudience)),
		envKV("WORKER_JWKS_URL", workerJwksURL),
		envKV("WORKER_ISSUER", workerIssuer),
		envKV("WORKER_AUDIENCE", emptyOr(opts.WorkerAudience, "codeq-worker")),
		envKV("WEBHOOK_HMAC_SECRET", opts.WebhookHmacSecret),
		envKV("WEBHOOKS_ALLOWED_HOSTS", ""),
		envKV("WEBHOOKS_DENY_PRIVATE_NETWORKS", denyPrivateNetworks),
		envKV("DEFAULT_LEASE_SECONDS", "300"),
		envKV("REQUEUE_INSPECT_LIMIT", strconv.Itoa(profile.RequeueInspectLimit)),
		envKV("MAX_ATTEMPTS_DEFAULT", "5"),
		envKV("BACKOFF_POLICY", "exp_full_jitter"),
		envKV("BACKOFF_BASE_SECONDS", "5"),
		envKV("BACKOFF_MAX_SECONDS", "900"),
		envKV("PRODUCER_AUTH_PROVIDER", producerAuthProvider),
		envKV("PRODUCER_AUTH_CONFIG", producerAuthConfig),
		envKV("WORKER_AUTH_PROVIDER", workerAuthProvider),
		envKV("WORKER_AUTH_CONFIG", workerAuthConfig),
		envKV("TRACING_ENABLED", "false"),
		envKV("TRACING_OTLP_ENDPOINT", ""),
		envKV("TRACING_OTLP_INSECURE", "false"),
		envKV("TRACING_SAMPLE_RATIO", "1.0"),
	}
	return strings.Join(lines, "\n") + "\n"
}

func renderHelmInstallValues(opts installOptions, profile installProfile) string {
	envMode, logLevel, auth := "prod", "info", ""
	secrets := fmt.Sprintf("secrets:\n  webhookHmacSecret: %q\n", opts.WebhookHmacSecret)
	if profile.DevAuth {
		envMode, logLevel = "dev", "debug"
		// The receivers of a development install run next to it.
		auth = `  producerAuthProvider: static
  workerAuthProvider: static
  webhooks:
    denyPrivateNetworks: false
`
		secrets += fmt.Sprintf("  producerAuthConfig: '%s'\n  workerAuthConfig: '%s'\n", devProducerAuthConfig, devWorkerAuthConfig)
	}
	if profile.Replicas > 1 {
		auth += plaintextRaft
	}
	ingressBlock := "ingress:\n  enabled: false\n"
	if strings.TrimSpace(opts.Domain) != "" {
		ingressBlock = fmt.Sprintf(`ingress:
  enabled: true
  hosts:
    - host: %q
      paths:
        - path: /v1/codeq
          pathType: Prefix
`, opts.Domain)
	}

	return fmt.Sprintf(`%sreplicaCount: %d

config:
  env: %q
  logLevel: %q
  logFormat: json
  identityServiceUrl: %q
  identityAudience: %q
  workerJwksUrl: %q
  workerIssuer: %q
  workerAudience: %q
  defaultLeaseSeconds: 300
  requeueInspectLimit: %d
  maxAttemptsDefault: 5
  backoffPolicy: exp_full_jitter
  backoffBaseSeconds: 5
  backoffMaxSeconds: 900
%s
%s
resources:
  requests:
    cpu: %q
    memory: %q
  limits:
    cpu: %q
    memory: %q

persistence:
  artifacts:
    enabled: %t
    size: %q

%s`, helmImageValues(opts.Image), profile.Replicas, envMode, logLevel,
		opts.IdentityServiceURL, emptyOr(opts.IdentityAudience, defaultIdentityAudience),
		opts.WorkerJwksURL, opts.WorkerIssuer, emptyOr(opts.WorkerAudience, "codeq-worker"),
		profile.RequeueInspectLimit, auth, secrets,
		profile.CPURequest, profile.MemoryRequest, profile.CPULimit, profile.MemoryLimit,
		profile.ArtifactsEnabled, emptyOr(profile.ArtifactsSize, "1Gi"), ingressBlock)
}

// helmImageValues returns the image block of the values. Without an image there
// is none: the chart runs the one of its own release, also after an upgrade.
func helmImageValues(image string) string {
	if strings.TrimSpace(image) == "" {
		return ""
	}
	repository, tag, digest := splitImageRef(image)
	block := fmt.Sprintf("image:\n  repository: %q\n", repository)
	if digest != "" {
		return block + fmt.Sprintf("  digest: %q\n\n", digest)
	}
	return block + fmt.Sprintf("  tag: %q\n\n", tag)
}

func validateExecutableInstall(opts installOptions, profile installProfile) error {
	if opts.Target == "kubernetes" && isLocalChart(opts.Chart) && !fileExists(filepath.Join(opts.Chart, "Chart.yaml")) {
		return fmt.Errorf("helm chart not found at %s", opts.Chart)
	}
	if profile.DevAuth {
		return nil
	}
	missing := []string{}
	if strings.Contains(opts.IdentityServiceURL, "example.com") || strings.TrimSpace(opts.IdentityServiceURL) == "" {
		missing = append(missing, "--identity-service-url")
	}
	if strings.Contains(opts.WorkerJwksURL, "example.com") || strings.TrimSpace(opts.WorkerJwksURL) == "" {
		missing = append(missing, "--worker-jwks-url")
	}
	if strings.Contains(opts.WorkerIssuer, "example.com") || strings.TrimSpace(opts.WorkerIssuer) == "" {
		missing = append(missing, "--worker-issuer")
	}
	if len(missing) > 0 {
		return fmt.Errorf("refusing --execute with placeholder production settings; provide %s", strings.Join(missing, ", "))
	}
	return nil
}

func runInstallCommand(cmd *cobra.Command, args []string) error {
	// #nosec G204 -- args is an internally generated docker/helm command vector, never a shell string.
	proc := exec.CommandContext(cmd.Context(), args[0], args[1:]...)
	proc.Stdin, proc.Stdout, proc.Stderr = cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr()
	err := proc.Run()
	if _, ended := errors.AsType[*exec.ExitError](err); ended {
		return fmt.Errorf("%s has failed: %w", args[0], err)
	}
	return err
}

func printInstallBundle(out io.Writer, bundle installBundle, ui *ui) {
	line := func(format string, args ...any) { _, _ = fmt.Fprintf(out, format+"\n", args...) }
	line("%s Installation bundle written to %s", ui.ok("[OK]"), bundle.OutputDir)
	for _, file := range bundle.Files {
		line("  %s", file)
	}
	for _, warning := range bundle.Warnings {
		line("%s %s", ui.warn("[WARN]"), warning)
	}
	line("")
	if len(bundle.BuildCommand) > 0 {
		line("Build command:\n  %s\n", shellJoin(bundle.BuildCommand))
	}
	line("Next command:\n  %s", shellJoin(bundle.Command))
}

// useDevServer keeps the address and the token of a server of the dev size in the active
// profile, so that the commands after codeq install use it. A profile with the address or
// the token of another server stays as it is.
func (a *app) useDevServer(out io.Writer, opts installOptions) error {
	if opts.Target == "kubernetes" {
		service := opts.Release // the chart gives it this name
		if !strings.Contains(service, "codeq") {
			service += "-codeq"
		}
		_, _ = fmt.Fprintf(out, "%s The server is at %s while this runs:\n  %s\n", a.info("[INFO]"), defaultBaseURL,
			shellJoin([]string{"kubectl", "port-forward", "--namespace", opts.Namespace, "service/" + service, "8080:80"}))
	}
	cfg, path, err := loadConfig()
	if err != nil {
		return err
	}
	prof := cfg.Profiles[a.profile]
	other := prof.BaseURL != "" && prof.BaseURL != defaultBaseURL
	for _, token := range []string{prof.Token, prof.ProducerToken, prof.WorkerToken} {
		other = other || token != "" && token != devToken
	}
	if other {
		_, err := fmt.Fprintf(out, "%s The profile '%s' is for another server and stays as it is. For a profile of this one run:\n  %s\n", a.info("[INFO]"), a.profile,
			shellJoin([]string{program, "init", "--profile", "dev", "--no-prompt", "--producer-token", devToken, "--worker-token", devToken}))
		return err
	}
	prof.BaseURL, prof.ProducerToken, prof.WorkerToken = defaultBaseURL, devToken, devToken
	cfg.Profiles[a.profile], cfg.CurrentProfile = prof, a.profile
	if err := saveConfig(cfg, path); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "%s The profile '%s' is for this server: %s\n", a.ok("[OK]"), a.profile, defaultBaseURL)
	return err
}

func randomHex(bytesLen int) (string, error) {
	b := make([]byte, bytesLen)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func envKV(key, value string) string {
	value = strings.ReplaceAll(value, "\n", "")
	value = strings.ReplaceAll(value, "\r", "")
	return key + "=" + value
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func isLocalChart(chart string) bool {
	chart = strings.TrimSpace(chart)
	if chart == "" {
		return false
	}
	return strings.HasPrefix(chart, ".") || strings.HasPrefix(chart, "/")
}

func shellJoin(args []string) string {
	quoted := make([]string, 0, len(args))
	for _, arg := range args {
		quoted = append(quoted, shellQuote(arg))
	}
	return strings.Join(quoted, " ")
}

func shellQuote(arg string) string {
	if arg == "" {
		return "''"
	}
	if !strings.ContainsAny(arg, " \t\n'\"\\$`!*?[]{}()<>|&;") {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", "'\"'\"'") + "'"
}

// releaseVersion matches the version of a release. A build from a checkout has
// more behind it, or none at all.
var releaseVersion = regexp.MustCompile(`^\d+\.\d+\.\d+(-rc\.\d+)?$`)

// defaultChart returns the chart that belongs to this CLI: the published one
// for a release, and the one of the checkout for a build from it.
func defaultChart(version string) string {
	if releaseVersion.MatchString(version) {
		return publishedChart
	}
	return checkoutChart
}

// splitImageRef returns the parts of an image reference. An image with a digest
// has no tag here, because the digest decides alone.
func splitImageRef(image string) (repository, tag, digest string) {
	image, digest, pinned := strings.Cut(strings.TrimSpace(image), "@")
	if colon := strings.LastIndex(image, ":"); colon > strings.LastIndex(image, "/") {
		image, tag = image[:colon], image[colon+1:]
	}
	switch {
	case pinned:
		return image, "", digest
	case tag == "":
		return image, "latest", ""
	default:
		return image, tag, ""
	}
}
