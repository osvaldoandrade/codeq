package process

import (
	"cmp"
	"crypto/x509"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// certManager are the values that have cert-manager write the Secrets.
const certManager = "tls.certManager.enabled=true,tls.certManager.issuerRef.name=company-ca,tls.certManager.issuerRef.kind=ClusterIssuer"

// mountedSecrets returns the directories in which the server of the chart finds
// a Secret, with the name of each.
func mountedSecrets(t *testing.T, manifests string) map[string]string {
	t.Helper()
	pod := at(chartObjects(t, manifests)["StatefulSet/codeq"], "spec", "template", "spec")
	secrets := make(map[any]string)
	for _, volume := range list(pod, "volumes") {
		if name, found := at(volume, "secret", "secretName").(string); found {
			secrets[at(volume, "name")] = name
		}
	}
	mounted := make(map[string]string)
	for _, mount := range list(list(pod, "containers")[0], "volumeMounts") {
		secret, directory := secrets[at(mount, "name")], fmt.Sprint(at(mount, "mountPath"))
		if secret == "" {
			continue
		}
		if at(mount, "subPath") != nil {
			t.Errorf("%s is mounted with a subPath, and Kubernetes would not update it", directory)
		}
		mounted[directory] = secret
	}
	return mounted
}

// withSecrets makes the Secrets that the pods mount, each with a certificate of
// a CA of its own. It returns the environment of the pods, in whose configuration
// the files are the ones on this machine, and the CAs by the name of the Secret.
func withSecrets(t *testing.T, manifests string) (pods map[string]map[string]string, authorities map[string]*pki.CA) {
	t.Helper()
	authorities = make(map[string]*pki.CA)
	var paths []string
	for directory, secret := range mountedSecrets(t, manifests) {
		if authorities[secret] == nil {
			authorities[secret] = pki.NewCA(t, secret)
		}
		files := t.TempDir()
		pki.Write(t, files, authorities[secret].Issue(t, secret), authorities[secret])
		paths = append(paths, directory+"/", files+"/")
	}
	pods = shipped.Pods(t, manifests)
	for _, env := range pods {
		path := env["CODEQ_CONFIG_PATH"]
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(strings.NewReplacer(paths...).Replace(string(data))), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return pods, authorities
}

// tlsOf returns the settings of TLS that --validate prints.
func tlsOf(t *testing.T, got map[string]any) (tls node.TLSSettings) {
	t.Helper()
	text, err := yaml.Marshal(got["tls"])
	if err == nil {
		err = yaml.Unmarshal(text, &tls)
	}
	if err != nil {
		t.Fatal(err)
	}
	return tls
}

// withoutFiles is validated for a server whose certificates are not on this machine. It says so,
// and that is no mistake.
func withoutFiles(t *testing.T, env map[string]string) map[string]any {
	t.Helper()
	stdout, stderr, status := run(t, env, "--validate")
	if status != 0 || strings.Contains(stderr, "[ERROR]") {
		t.Fatalf("exit status %d:\n%s", status, stderr)
	}
	return settings(t, stdout)
}

// The server reads its certificates where the chart mounts the Secrets. Here are
// the files that a pod would find, the configuration that the chart gives it,
// and a client for every listener. The one for the API presents no certificate,
// like the kubelet.
func TestTheChartGivesTheListenersTheirCertificates(t *testing.T) {
	t.Parallel()
	pods, authorities := withSecrets(t, manifestsOf(t, "codeq", "--set", "tls.default.secretName=codeq-tls,"+
		"tls.http.secretName=api-tls,tls.http.clientAuth=request,"+
		"tls.workerStream.secretName=worker-tls,tls.workerStream.clientAuth=require,tls.workerStream.minVersion=1.3,"+
		"tls.raft.secretName=raft-tls,tls.raft.mode=strict"))
	if len(authorities) != 4 {
		t.Fatalf("the chart mounts the Secrets of %d listeners, want 4", len(authorities))
	}
	cfg := singleVoter(t)
	cfg.TLS = tlsOf(t, validated(t, pods["codeq-0"]))
	streams := node.Addresses(t, 2)
	cfg.WorkerStreamAddr, cfg.ProducerStreamAddr = streams[0], streams[1]
	r := startTLS(t, cfg, newCaller(t, authorities["api-tls"], nil))
	worker := authorities["worker-tls"].Issue(t, "worker")
	for listener, client := range map[string]*caller{
		httpListener:     newCaller(t, authorities["api-tls"], nil),
		workerListener:   newCaller(t, authorities["worker-tls"], &worker),
		producerListener: newCaller(t, authorities["codeq-tls"], nil),
	} {
		// The node leads its shard a moment after the start. No stream stays before that.
		var err error
		if !wait.Poll(runTimeout, func() bool { err = client.reach(t, r, cfg, listener); return err == nil }) {
			t.Errorf("%s: %v", listener, err)
		}
	}
	if err := newCaller(t, authorities["worker-tls"], nil).reach(t, r, cfg, workerListener); err == nil {
		t.Error("the worker stream took a client without a certificate, and the values say require")
	}
}

// The nodes of a cluster send requests on to each other, over HTTPS once the
// listener has a certificate. Then they have to know its CA, and it has to be
// good for the names at which they, the clients and Prometheus call it.
func TestTheNodesOfTheChartTrustEachOther(t *testing.T) {
	t.Parallel()
	manifests := manifestsOf(t, "codeq", "--namespace", "queues", "-f", shipped.Path("helm", "codeq", raftValues),
		"--set", certManager+",tls.default.secretName=codeq-tls,tls.raft.secretName=raft-tls,tls.raft.mode=strict,serviceMonitor.enabled=true")
	all := chartObjects(t, manifests)
	names := &x509.Certificate{}
	for _, name := range list(all["Certificate/codeq-tls"], "spec", "dnsNames") {
		names.DNSNames = append(names.DNSNames, fmt.Sprint(name))
	}
	hosts := []string{"codeq", "codeq.queues.svc", "codeq.queues.svc.cluster.local", "codeq-1.codeq-headless.queues.svc.cluster.local"}

	pods, _ := withSecrets(t, manifests)
	for pod, env := range pods {
		got := validated(t, env)
		if ca := at(got, "raft", "peerHTTPCAFile"); ca == "" || ca != at(got, "tls", "default", "clientCAFile") {
			t.Errorf("%s trusts the CA in %q for the other nodes, want the one of the Secret", pod, ca)
		}
		for peer, addr := range at(got, "raft", "peerHTTPAddrs").(map[string]any) {
			address, err := url.Parse(fmt.Sprint(addr))
			if err != nil || address.Scheme != "https" {
				t.Fatalf("%s calls %s at %v, want HTTPS", pod, peer, addr)
			}
			hosts = append(hosts, address.Hostname())
		}
	}
	endpoint := list(all["ServiceMonitor/codeq"], "spec", "endpoints")[0]
	if secret := at(endpoint, "tlsConfig", "ca", "secret", "name"); secret != "codeq-tls" {
		t.Errorf("Prometheus trusts the CA in the Secret %v, want the one of the listener", secret)
	}
	for _, host := range append(hosts, fmt.Sprint(at(endpoint, "tlsConfig", "serverName"))) {
		if err := names.VerifyHostname(host); err != nil {
			t.Errorf("the certificate of HTTP: %v", err)
		}
	}
}

// Whoever calls the HTTP listener has to do it the way it speaks. It answers a
// probe without TLS with a 400, and Kubernetes would restart the pod for ever.
func TestTheChartCallsTheHTTPListenerTheWayItSpeaks(t *testing.T) {
	t.Parallel()
	for set, want := range map[string]string{
		"config.logLevel=info":             "http",
		"tls=null":                         "http",
		"tls.http.secretName=api-tls":      "https",
		"tls.default.secretName=codeq-tls": "https",
		"tls.http.certFile=/run/spire/tls.crt,tls.http.keyFile=/run/spire/key": "https",
		"tls.raft.secretName=raft-tls,tls.raft.mode=strict":                    "http",
		"tls.producerStream.secretName=stream-tls":                             "http",
		// The streams may require a certificate, as long as HTTP does not.
		"tls.default.secretName=a,tls.default.clientAuth=require,tls.http.secretName=b,tls.http.clientAuth=request": "https",
	} {
		manifests := manifestsOf(t, "codeq", "--set", set, "--set", "replicaCount=3,config.raft.allowInsecure=true,serviceMonitor.enabled=true")
		all := chartObjects(t, manifests)
		schemes := make(map[string]string)
		server := list(all["StatefulSet/codeq"], "spec", "template", "spec", "containers")[0]
		for _, probe := range []string{"startupProbe", "livenessProbe", "readinessProbe"} {
			schemes[probe] = strings.ToLower(fmt.Sprint(at(server, probe, "httpGet", "scheme")))
		}
		scraped, _ := at(list(all["ServiceMonitor/codeq"], "spec", "endpoints")[0], "scheme").(string)
		schemes["Prometheus"] = cmp.Or(scraped, "http")
		peers, _ := at(withoutFiles(t, shipped.Pods(t, manifests)["codeq-0"]), "raft", "peerHTTPAddrs").(map[string]any)
		for peer, addr := range peers {
			schemes[peer], _, _ = strings.Cut(fmt.Sprint(addr), "://")
		}
		for who, scheme := range schemes {
			if scheme != want {
				t.Errorf("%s: %s calls the listener with %s, want %s", set, who, scheme, want)
			}
		}
	}
}

// An operator who gave HTTP a certificate expects no tokens in plaintext. So a stream that
// has none is open only when the operator wrote its address down, and otherwise the notes
// of the release say why it is closed.
func TestTheChartOpensNoPlaintextStreamNextToHTTPS(t *testing.T) {
	t.Parallel()
	const (
		explained = "stream is closed: HTTP has a certificate and the stream has none"
		workers   = "config.workerJwksUrl=https://issuer.example.com/jwks,config.workerIssuer=https://issuer.example.com"
	)
	type stream struct {
		addr string
		tls  bool
	}
	for name, c := range map[string]struct {
		set                string
		workers, producers stream
		explained          int // the streams that the notes explain
	}{
		"no certificate":              {"", stream{":9091", false}, stream{":9092", false}, 0},
		"one certificate for all":     {",tls.default.secretName=codeq-tls", stream{":9091", true}, stream{":9092", true}, 0},
		"one for HTTP":                {",tls.http.secretName=api-tls", stream{}, stream{}, 2},
		"one for HTTP and one of two": {",tls.http.secretName=api-tls,tls.workerStream.secretName=worker-tls", stream{":9091", true}, stream{}, 1},
		"one for HTTP, and addresses": {",tls.http.secretName=api-tls,config.workerStreamAddr=:9091,config.producerStreamAddr=:9092", stream{":9091", false}, stream{":9092", false}, 0},
		"closed by the operator":      {",tls.http.secretName=api-tls,config.workerStreamAddr=,config.producerStreamAddr=", stream{}, stream{}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			manifests := manifestsOf(t, "codeq", "--set", workers+c.set)
			pods, _ := withSecrets(t, manifests)
			cfg := validated(t, pods["codeq-0"])
			listeners := tlsOf(t, cfg)
			forWorkers, forProducers := fmt.Sprint(cfg["workerStreamAddr"]), fmt.Sprint(cfg["producerStreamAddr"])
			got := map[string]stream{
				"grpc-worker":   {forWorkers, forWorkers != "" && listeners.WorkerStream.CertFile != ""},
				"grpc-producer": {forProducers, forProducers != "" && listeners.ProducerStream.CertFile != ""},
			}
			if want := map[string]stream{"grpc-worker": c.workers, "grpc-producer": c.producers}; !maps.Equal(got, want) {
				t.Errorf("the server listens on %+v, want %+v", got, want)
			}
			ports := servicePorts(chartObjects(t, manifests)["Service/codeq"])
			for port, listener := range got {
				if _, open := ports[port]; open != (listener.addr != "") {
					t.Errorf("the Service has the ports %v, and the server listens on %q for %s", ports, listener.addr, port)
				}
			}
			if notes := notesOf(t, "--set", workers+c.set); strings.Count(notes, explained) != c.explained {
				t.Errorf("the notes explain another number of closed streams than %d:\n%s", c.explained, notes)
			}
		})
	}
}

// The settings of a block are the server's, and the server refuses what is wrong
// with them. That needs all of them: a stream that is told to require
// certificates and does not would look protected.
func TestTheChartDropsNoSettingOfTLS(t *testing.T) {
	t.Parallel()
	for set, says := range map[string]string{
		"tls.default.secretName=a,tls.workerStream.clientAuth=require": "tls.workerStream.certFile is required",
		"tls.workerstream.secretName=a":                                "workerstream",
		"tls.raft.secretName=a":                                        "tls.raft.mode is required",
	} {
		if _, stderr, status := run(t, chart(t, "--set", set), "--validate"); status != 1 || !strings.Contains(stderr, says) {
			t.Errorf("%s: exit status %d, errors:\n%s\nwant %q", set, status, stderr, says)
		}
	}

	// What the operator sets wins over the files of the Secret. Without quotes
	// YAML reads the mode off as false.
	got := withoutFiles(t, chart(t, "--set", "replicaCount=3,config.raft.allowInsecure=true,config.raft.peerHTTPCAFile=/nodes/ca.crt,tls.raft.mode=false,"+
		"tls.http.secretName=a,tls.http.clientAuth=request,tls.http.clientCAFile=/clients/ca.crt"))
	listeners, ca := tlsOf(t, got), at(got, "raft", "peerHTTPCAFile")
	want := node.TLSListener{
		CertFile: "/etc/codeq/tls/http/tls.crt", KeyFile: "/etc/codeq/tls/http/tls.key", ClientCAFile: "/clients/ca.crt", ClientAuth: "request",
		MinVersion: listeners.HTTP.MinVersion,
	}
	if listeners.Raft.Mode != "off" || listeners.HTTP != want || listeners.WorkerStream.CertFile+listeners.ProducerStream.CertFile+listeners.Raft.CertFile != "" || ca != "/nodes/ca.crt" {
		t.Errorf("tls = %+v and peerHTTPCAFile = %v, want %+v for HTTP, nothing for the others, and the one that was set", listeners, ca, want)
	}
}

// cert-manager writes one Secret for each Certificate, so listeners that share a
// Secret share the Certificate too.
func TestTheChartAsksCertManagerForTheSecrets(t *testing.T) {
	t.Parallel()
	certificates := func(set string) map[string]any {
		specs := make(map[string]any)
		for name, object := range chartObjects(t, manifestsOf(t, "codeq", "--set", set)) {
			if secret, found := strings.CutPrefix(name, "Certificate/"); found {
				specs[secret] = at(object, "spec")
			}
		}
		return specs
	}
	// The nodes show each other the default certificate, and a node is a client
	// too.
	shared := certificates(certManager + ",tls.default.secretName=codeq-tls,tls.http.secretName=api-tls,tls.workerStream.secretName=codeq-tls," +
		"tls.raft.mode=strict,tls.certManager.dnsNames[0]=codeq.example.com,tls.certManager.duration=2160h")
	for secret, usages := range map[string][]any{"codeq-tls": {"server auth", "client auth"}, "api-tls": {"server auth"}} {
		spec := shared[secret]
		if at(spec, "secretName") != secret || at(spec, "issuerRef", "name") != "company-ca" || at(spec, "issuerRef", "kind") != "ClusterIssuer" ||
			at(spec, "duration") != "2160h" || !slices.Contains(list(spec, "dnsNames"), any("codeq.example.com")) || !slices.Equal(list(spec, "usages"), usages) {
			t.Errorf("the Certificate for %s is %v, want it for %v", secret, spec, usages)
		}
	}
	if len(shared) != 2 {
		t.Errorf("the chart asks for the Secrets %v, want two", slices.Collect(maps.Keys(shared)))
	}

	// The nodes can have a CA of their own.
	own := certificates(certManager + ",tls.certManager.raftIssuerRef.name=nodes-ca,tls.default.secretName=codeq-tls,tls.raft.secretName=raft-tls,tls.raft.mode=strict")
	if api, nodes := at(own["codeq-tls"], "issuerRef", "name"), at(own["raft-tls"], "issuerRef", "name"); api != "company-ca" || nodes != "nodes-ca" {
		t.Errorf("%v signs the certificate of the API and %v the one of the nodes", api, nodes)
	}
	if got := certificates("tls.default.secretName=codeq-tls"); len(got) != 0 {
		t.Errorf("without tls.certManager.enabled the chart asks for %v", got)
	}
}

// What the README and values-raft.yaml show is copied, so it has to work.
func TestTheExamplesOfTLSOfTheChart(t *testing.T) {
	t.Parallel()
	examples := shipped.Blocks(t, shipped.Path("helm", "codeq", "README.md"), "### TLS", "yaml")
	data, err := os.ReadFile(shipped.Path("helm", "codeq", raftValues))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(string(data), "\n# tls:\n")
	if !found || len(examples) != 2 {
		t.Fatalf("%s has an example: %v, and the README %d, want two", raftValues, found, len(examples))
	}
	var commented strings.Builder
	commented.WriteString("tls:\n")
	for line := range strings.Lines(rest) {
		setting, isComment := strings.CutPrefix(line, "# ")
		if !isComment {
			break
		}
		commented.WriteString(setting)
	}
	for _, example := range append(examples, commented.String()) {
		values := filepath.Join(t.TempDir(), "my-values.yaml")
		if err := os.WriteFile(values, []byte(example), 0o600); err != nil {
			t.Fatal(err)
		}
		pods, _ := withSecrets(t, manifestsOf(t, "codeq", "-f", shipped.Path("helm", "codeq", raftValues), "-f", values))
		if len(pods) != 3 {
			t.Fatalf("the cluster has %d nodes", len(pods))
		}
		for pod, env := range pods {
			if mode := at(validated(t, env), "tls", "raft", "mode"); mode != "strict" {
				t.Errorf("%s: tls.raft.mode is %v with\n%s", pod, mode, example)
			}
		}
	}
}
