package cli

import (
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const (
	defaultBaseURL = "http://localhost:8080"
	// defaultProducer is the token of a command that got none.
	defaultProducer = "producer-token"

	envBaseURL = "CODEQ_BASE_URL"
	envAdmin   = "CODEQ_ADMIN"

	flagAdmin = "admin"
)

// app is what the commands have in common: the settings of this run, and the colors.
type app struct {
	*ui
	profile                    string
	baseURL                    string
	producerToken, workerToken string
	iamBaseURL, iamAPIKey      string
	// role says that the requests carry X-Role: ADMIN.
	role bool
	tls  tlsSettings

	// asWorker says that the command uses the token of the worker, if there is one.
	asWorker bool
	// begun says that the command line is well-formed.
	begun bool
	// sure says that nobody has to be asked.
	sure            bool
	somebodyAnswers func(cmd *cobra.Command) bool
	// pause is what separates two requests for the same change of the cluster.
	pause time.Duration
	// open returns what the requests go through. A test has a server in memory there.
	open func(s *tlsSettings) (http.RoundTripper, error)
}

// setting is a text that comes from a flag, from the environment or from the profile.
// The help shows the default of a flag, so that is none of the other two.
type setting struct {
	value          *string
	flag, variable string
	def, usage     string
	saved          func(p profile) string
}

func (a *app) settings() []setting {
	files := a.tls.files()
	list := make([]setting, 0, 5+len(files))
	list = append(list, []setting{
		{&a.baseURL, "base-url", envBaseURL, defaultBaseURL, "URL of the server", func(p profile) string { return p.BaseURL }},
		{
			&a.producerToken, "producer-token", "CODEQ_PRODUCER_TOKEN", defaultProducer, "Token of a producer or an administrator",
			func(p profile) string { return firstNonEmpty(p.ProducerToken, p.Token) },
		},
		{
			&a.workerToken, "worker-token", "CODEQ_WORKER_TOKEN", "", "Token of a worker, a JWT",
			func(p profile) string { return firstNonEmpty(p.WorkerToken, p.Token) },
		},
		{
			&a.iamBaseURL, "iam-base-url", "CODEQ_IAM_BASE_URL", "", "URL of the identity service, for codeq auth login",
			func(p profile) string { return p.IAMBaseURL },
		},
		{
			&a.iamAPIKey, "iam-api-key", "CODEQ_IAM_API_KEY", "", "API key for the identity service",
			func(p profile) string { return p.IAMAPIKey },
		},
	}...)
	for i, path := range files {
		file := tlsFiles[i]
		list = append(list, setting{path, file.flag, file.variable, "", file.usage, func(p profile) string { return *p.TLS.files()[i] }})
	}
	return list
}

// addSettings adds the global flags to root.
func (a *app) addSettings(root *cobra.Command) {
	flags := root.PersistentFlags()
	for _, s := range a.settings() {
		flags.StringVar(s.value, s.flag, s.def, s.usage+" (or "+s.variable+")")
	}
	flags.StringVar(&a.profile, "profile", "", "Profile to take the settings from (or CODEQ_PROFILE)")
	flags.BoolVar(&a.role, flagAdmin, true, "Send X-Role: ADMIN, which only a server with devAllowRoleHeader looks at (or "+envAdmin+")")
	flags.BoolVar(&a.tls.Insecure, flagInsecure, false,
		"Do not check the certificate of the server; whoever answers receives the token (or "+envInsecure+")")
}

// settle gives every setting its value. A flag wins over the environment, the environment
// over the profile, and the profile over the default.
func (a *app) settle(cmd *cobra.Command, cfg cliConfig) {
	a.profile = resolveProfileName(a.profile, cfg)
	saved := cfg.Profiles[a.profile]
	for _, s := range a.settings() {
		if !cmd.Flags().Changed(s.flag) {
			*s.value = firstNonEmpty(getenv(s.variable, ""), s.saved(saved), s.def)
		}
	}
	if !cmd.Flags().Changed(flagInsecure) {
		a.tls.Insecure = getenvBool(envInsecure, saved.TLS.Insecure)
	}
	if !cmd.Flags().Changed(flagAdmin) {
		// The header goes to another machine as well, unless CODEQ_BASE_URL names it. The
		// CLI of v0.8.0 does that, and there are development servers that depend on it.
		a.role = getenvBool(envAdmin, saved.Admin || isLocalURL(a.baseURL) || isLocalURL(getenv(envBaseURL, defaultBaseURL)))
	}
}

func isLocalURL(u string) bool {
	parsed, err := url.Parse(u)
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	return host == "localhost" || host == "127.0.0.1"
}

// producerAuthToken returns the token of a command that is not a worker's. The other one is
// for a user who has only that.
func producerAuthToken(producer, worker string) string {
	return strings.TrimSpace(firstNonEmpty(producer, worker))
}
