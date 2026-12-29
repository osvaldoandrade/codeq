package server

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// The Helm chart gives the server its settings and Kubernetes the objects
// around it. These tests hold the two together: what the server is told about
// itself and its peers has to be what Kubernetes makes of the same manifests.
// What needs a Kubernetes cluster is in the helm-e2e job.

const raftValues = "values-raft.yaml"

// chartObjects returns the manifests by kind and name.
func chartObjects(t *testing.T, manifests string) map[string]map[string]any {
	t.Helper()
	all := make(map[string]map[string]any)
	decoder := yaml.NewDecoder(strings.NewReader(manifests))
	for {
		var object map[string]any
		err := decoder.Decode(&object)
		if errors.Is(err, io.EOF) {
			return all
		}
		if err != nil {
			t.Fatalf("%v\n%s", err, manifests)
		}
		all[fmt.Sprintf("%v/%v", object["kind"], at(object, "metadata", "name"))] = object
	}
}

// at returns what an object has under a path of keys, or nil.
func at(object any, keys ...string) any {
	for _, key := range keys {
		fields, _ := object.(map[string]any)
		object = fields[key]
	}
	return object
}

// list returns the entries that an object has under a path of keys.
func list(object any, keys ...string) []any {
	entries, _ := at(object, keys...).([]any)
	return entries
}

// servicePorts returns the ports of a Service by name.
func servicePorts(service map[string]any) map[string]any {
	ports := make(map[string]any)
	for _, port := range list(service, "spec", "ports") {
		ports[fmt.Sprint(at(port, "name"))] = at(port, "port")
	}
	return ports
}

// Each node of a cluster is told who it is, and where the others are. Kubernetes
// decides both: the pods of a StatefulSet have its name and a number, and an
// address under its headless Service.
func TestEveryNodeOfTheChartsClusterFindsTheOthers(t *testing.T) {
	for _, replicas := range []int{3, 5} {
		t.Run(strconv.Itoa(replicas), func(t *testing.T) {
			manifests := manifestsOf(t, "orders", "--namespace", "queues",
				"-f", shipped.Path("helm", "codeq", raftValues), "--set", fmt.Sprintf("replicaCount=%d", replicas))
			all := chartObjects(t, manifests)
			set := all["StatefulSet/orders-codeq"]
			headless := all[fmt.Sprintf("Service/%v", at(set, "spec", "serviceName"))]
			if at(headless, "spec", "clusterIP") != "None" || at(headless, "spec", "publishNotReadyAddresses") != true {
				t.Fatalf("the Service of the StatefulSet is %v; want a headless one with the pods that are not ready, or no node finds another before there is a leader", headless)
			}
			if policy := at(set, "spec", "podManagementPolicy"); policy != "Parallel" {
				t.Fatalf("podManagementPolicy is %v; no node is ready before it has reached the others, so they have to start together", policy)
			}
			ports := servicePorts(headless)

			peers, httpAddrs := map[string]any{}, map[string]any{}
			for ordinal := range replicas {
				pod := fmt.Sprintf("orders-codeq-%d", ordinal)
				host := fmt.Sprintf("%s.%v.queues.svc", pod, at(headless, "metadata", "name"))
				peers[pod] = fmt.Sprintf("%s:%v", host, ports["raft"])
				httpAddrs[pod] = fmt.Sprintf("http://%s:%v", host, ports["http"])
			}
			pods := shipped.Pods(t, manifests)
			if len(pods) != replicas {
				t.Fatalf("the StatefulSet has %d pods, want %d", len(pods), replicas)
			}
			for pod, env := range pods {
				raft := at(validated(t, env), "raft")
				expect(t, raft.(map[string]any), map[string]any{
					"enabled": true, "muxEnabled": true, "selfId": pod, "bindAddr": fmt.Sprintf(":%v", ports["raft"]),
					"bootstrap": pod == "orders-codeq-0", // one node forms the cluster
				})
				if got := at(raft, "peers"); !reflect.DeepEqual(got, peers) {
					t.Errorf("%s: peers = %v, want %v", pod, got, peers)
				}
				if got := at(raft, "peerHTTPAddrs"); !reflect.DeepEqual(got, httpAddrs) {
					t.Errorf("%s: peerHTTPAddrs = %v, want %v", pod, got, httpAddrs)
				}
			}
			if all["PodDisruptionBudget/orders-codeq"] == nil {
				t.Error("nothing keeps a drain from taking two nodes at once")
			}
		})
	}
}

// Clients reach what the server listens on, and only that.
func TestTheChartExposesThePortsOfTheServer(t *testing.T) {
	expectPorts := func(t *testing.T, all map[string]map[string]any, client, headless map[string]any) {
		t.Helper()
		if got := servicePorts(all["Service/codeq"]); !maps.Equal(got, client) {
			t.Errorf("the client Service has the ports %v, want %v", got, client)
		}
		if got := servicePorts(all["Service/codeq-headless"]); !maps.Equal(got, headless) {
			t.Errorf("the headless Service has the ports %v, want %v", got, headless)
		}
		container := list(all["StatefulSet/codeq"], "spec", "template", "spec", "containers")[0]
		open := make(map[string]any)
		for _, port := range list(container, "ports") {
			open[fmt.Sprint(at(port, "name"))] = at(port, "containerPort")
		}
		if !maps.Equal(open, headless) {
			t.Errorf("the pod has the ports %v, want %v", open, headless)
		}
	}
	expectPorts(t, chartObjects(t, manifestsOf(t, "codeq", "--set", "config.port=8181,config.producerStreamAddr=")),
		map[string]any{"http": 80}, map[string]any{"http": 8181})

	args := []string{"-f", shipped.Path("helm", "codeq", raftValues), "--set", "config.workerStreamAddr=0.0.0.0:9191"}
	expectPorts(t, chartObjects(t, manifestsOf(t, "codeq", args...)),
		map[string]any{"http": 80, "grpc-producer": 9092, "grpc-worker": 9191},
		map[string]any{"http": 8080, "grpc-producer": 9092, "grpc-worker": 9191, "raft": 7000})
	expect(t, validated(t, chart(t, args...)), map[string]any{"producerStreamAddr": ":9092", "workerStreamAddr": "0.0.0.0:9191"})
}

// The streams of the chart are open. But a server that is told to take workers and not who
// issues their tokens does not start, and the default values do not say it.
func TestWhichStreamsTheChartOpens(t *testing.T) {
	const worker = `secrets.workerAuthConfig={"token":"w-t0ken","subject":"w"}`
	for name, c := range map[string]struct {
		args               []string
		workers, producers any
	}{
		"the default values":         {nil, "", ":9092"},
		"a key set for workers":      {[]string{"--set", "config.workerJwksUrl=https://issuer.example.com/jwks,config.workerIssuer=https://issuer.example.com"}, ":9091", ":9092"},
		"a provider for workers":     {[]string{"--set", "config.workerAuthProvider=static", "--set-json", worker}, ":9091", ":9092"},
		"streams that are closed":    {[]string{"--set", "config.workerAuthProvider=static,config.workerStreamAddr=,config.producerStreamAddr=", "--set-json", worker}, "", ""},
		"an address of the operator": {[]string{"--set", "config.workerAuthProvider=static,config.workerStreamAddr=0.0.0.0:9191", "--set-json", worker}, "0.0.0.0:9191", ":9092"},
		// The chart does not see this provider, and takes the word of the operator for it.
		"a provider in a variable": {[]string{"--set", "config.workerStreamAddr=:9091,extraEnv[0].name=WORKER_AUTH_PROVIDER,extraEnv[0].value=static", "--set-json", worker}, ":9091", ":9092"},
	} {
		t.Run(name, func(t *testing.T) {
			manifests := manifestsOf(t, "codeq", c.args...)
			expect(t, validated(t, shipped.Pods(t, manifests)["codeq-0"]), map[string]any{"workerStreamAddr": c.workers, "producerStreamAddr": c.producers})
			ports := servicePorts(chartObjects(t, manifests)["Service/codeq"])
			for port, addr := range map[string]any{"grpc-worker": c.workers, "grpc-producer": c.producers} {
				if _, open := ports[port]; open != (addr != "") {
					t.Errorf("the Service has the ports %v, and the server listens on %q for %s", ports, addr, port)
				}
			}
		})
	}
}

// Kubernetes replaces the pods one after another when their template changes.
// A cluster that gets a member must not have to restart the ones it has, and a
// server that is told something new has to restart to hear it.
func TestWhatRestartsTheNodesOfTheChart(t *testing.T) {
	template := func(args ...string) any {
		args = append([]string{"-f", shipped.Path("helm", "codeq", raftValues), "--set", "secrets.webhookHmacSecret=before"}, args...)
		return at(chartObjects(t, manifestsOf(t, "codeq", args...))["StatefulSet/codeq"], "spec", "template")
	}
	before := template()
	for _, args := range [][]string{
		{"--set", "replicaCount=5"},
		{"--set", "service.type=LoadBalancer"},
	} {
		if !reflect.DeepEqual(template(args...), before) {
			t.Errorf("%v restarts the nodes", args)
		}
	}
	for _, args := range [][]string{
		{"--set", "config.logLevel=debug"},
		{"--set", "config.persistenceConfig.fsyncOnCommit=false"},
		{"--set", "tls.raft.mode=permissive"},
		{"--set", "secrets.webhookHmacSecret=after"},
		{"--set", "image.tag=1.2.3"},
	} {
		if reflect.DeepEqual(template(args...), before) {
			t.Errorf("%v does not reach the nodes that run", args)
		}
	}
}

// Tokens and keys are settings that an operator has to be able to give, and that
// belong in a Secret.
func TestTheChartConfiguresAuthentication(t *testing.T) {
	const producer, worker = `{"token":"p-t0ken","subject":"p"}`, `{"token":"w-t0ken","subject":"w"}`
	providers := []string{"--set", "config.producerAuthProvider=static", "--set", "config.workerAuthProvider=static"}
	for name, args := range map[string][]string{
		"as a mapping": {"--set-json", "secrets.producerAuthConfig=" + producer, "--set-json", "secrets.workerAuthConfig=" + worker},
		"as a string":  {"--set-literal", "secrets.producerAuthConfig=" + producer, "--set-json", fmt.Sprintf("secrets.workerAuthConfig=%q", worker)},
	} {
		t.Run(name, func(t *testing.T) {
			manifests := manifestsOf(t, "codeq", append(args, providers...)...)
			for _, token := range []string{"p-t0ken", "w-t0ken"} {
				if strings.Contains(manifests, token) {
					t.Errorf("the manifests have %q in plain text", token)
				}
			}
			env := shipped.Pods(t, manifests)["codeq-0"]
			for variable, want := range map[string]string{"PRODUCER_AUTH_CONFIG": producer, "WORKER_AUTH_CONFIG": worker} {
				var got, wanted map[string]any
				if err := errors.Join(yaml.Unmarshal([]byte(env[variable]), &got), yaml.Unmarshal([]byte(want), &wanted)); err != nil || !reflect.DeepEqual(got, wanted) {
					t.Errorf("%s = %q, %v; want %s", variable, env[variable], err, want)
				}
			}
			expect(t, validated(t, env), map[string]any{"producerAuthProvider": "static", "workerAuthProvider": "static"})
		})
	}

	// A Secret of the operator is used as it is, and the chart makes none.
	all := chartObjects(t, manifestsOf(t, "codeq", "--set", "secrets.existingSecret=mine", "--set", "secrets.webhookHmacSecret=unused"))
	container := list(all["StatefulSet/codeq"], "spec", "template", "spec", "containers")[0]
	if sources := list(container, "envFrom"); len(sources) != 1 || at(sources[0], "secretRef", "name") != "mine" {
		t.Errorf("envFrom = %v, want the Secret of the operator", sources)
	}
	for name := range all {
		if strings.HasPrefix(name, "Secret/") {
			t.Errorf("the chart makes %s next to the Secret of the operator", name)
		}
	}
}

// The README of the chart shows how to name an identity provider, and which fixed
// tokens to use without one.
func TestTheTokensInTheREADMEOfTheChart(t *testing.T) {
	examples := shipped.Blocks(t, shipped.Path("helm", "codeq", "README.md"), "### Tokens", "yaml")
	if len(examples) != 2 {
		t.Fatalf("the README has %d examples of tokens, want an identity provider and fixed tokens", len(examples))
	}
	values := func(example string) string {
		path := filepath.Join(t.TempDir(), "values.yaml")
		if err := os.WriteFile(path, []byte(example), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	// Each example has all that the chart asks for.
	const nothingElse = "config.identityServiceUrl="
	// All that production needs besides them is a secret for the webhooks.
	expect(t, validated(t, chart(t, "-f", values(examples[0]), "--set", nothingElse, "--set", "config.env=prod", "--set", "secrets.webhookHmacSecret=s3cr3t")),
		map[string]any{"env": "prod", "producerAuthProvider": "jwks", "workerAuthProvider": "jwks"})

	env := chart(t, "-f", values(examples[1]), "--set", nothingElse)
	for name, value := range env {
		t.Setenv(name, value)
	}
	cfg, err := config.Check(env["CODEQ_CONFIG_PATH"])
	if err != nil {
		t.Fatal(err)
	}
	passesATask(t, cfg)
}

// A single node has the claims that the chart made when it installed a
// Deployment, under the same names, so an upgrade goes on with their data; the
// nodes of a cluster have one each, which Kubernetes makes. Both keep them when
// the release is gone.
func TestTheVolumesOfTheChart(t *testing.T) {
	for _, c := range []struct {
		args []string
		// The size of the claims that Helm makes, and of those that Kubernetes
		// makes for each pod.
		ofTheRelease, ofEachPod map[string]any
		// The claims that the only pod names, by volume.
		named map[string]any
		// The volumes of a pod that the server does not use.
		unused []string
	}{
		{nil, map[string]any{"codeq-pebble": "4Gi"}, nil, map[string]any{"pebble": "codeq-pebble"}, nil},
		{[]string{"--set", "persistence.pebble.existingClaim=mine"}, nil, nil, map[string]any{"pebble": "mine"}, nil},
		{[]string{"--set", "persistence.pebble.enabled=false"}, nil, nil, nil, nil},
		{[]string{"-f", shipped.Path("helm", "codeq", raftValues)}, nil, map[string]any{"pebble": "20Gi"}, nil, nil},
		// The volume for artifacts, which the chart made up to v0.9.0. A single node does
		// without it. Kubernetes lets no upgrade take it away from a cluster.
		{[]string{"--set", "persistence.artifacts.enabled=true"}, map[string]any{"codeq-pebble": "4Gi"}, nil, map[string]any{"pebble": "codeq-pebble"}, nil},
		{
			[]string{"-f", shipped.Path("helm", "codeq", raftValues), "--set", "persistence.artifacts.enabled=true"},
			nil,
			map[string]any{"pebble": "20Gi", "artifacts": "1Gi"},
			nil,
			[]string{"artifacts"},
		},
	} {
		all := chartObjects(t, manifestsOf(t, "codeq", c.args...))
		set := all["StatefulSet/codeq"]
		ofTheRelease, ofEachPod, named := map[string]any{}, map[string]any{}, map[string]any{}
		var volumes, mounts []string
		for name, object := range all {
			if claim, found := strings.CutPrefix(name, "PersistentVolumeClaim/"); found {
				ofTheRelease[claim] = at(object, "spec", "resources", "requests", "storage")
			}
		}
		for _, claim := range list(set, "spec", "volumeClaimTemplates") {
			name := fmt.Sprint(at(claim, "metadata", "name"))
			ofEachPod[name] = at(claim, "spec", "resources", "requests", "storage")
			volumes = append(volumes, name)
		}
		for _, volume := range list(set, "spec", "template", "spec", "volumes") {
			name := fmt.Sprint(at(volume, "name"))
			volumes = append(volumes, name)
			if claim := at(volume, "persistentVolumeClaim", "claimName"); claim != nil {
				named[name] = claim
			}
		}
		if !maps.Equal(ofTheRelease, c.ofTheRelease) || !maps.Equal(ofEachPod, c.ofEachPod) || !maps.Equal(named, c.named) {
			t.Errorf("%v: Helm makes the claims %v, Kubernetes %v, and the pod names %v; want %v, %v and %v",
				c.args, ofTheRelease, ofEachPod, named, c.ofTheRelease, c.ofEachPod, c.named)
		}
		if policy := at(set, "spec", "persistentVolumeClaimRetentionPolicy"); policy != nil {
			t.Errorf("%v: the retention policy is %v, want the default, which keeps the claims", c.args, policy)
		}
		for _, mount := range list(list(set, "spec", "template", "spec", "containers")[0], "volumeMounts") {
			mounts = append(mounts, fmt.Sprint(at(mount, "name")))
		}
		used := slices.Concat(mounts, c.unused)
		slices.Sort(volumes)
		slices.Sort(used)
		if !slices.Equal(volumes, used) {
			t.Errorf("%v: the server mounts %v and the pod has %v; want all but %v", c.args, mounts, volumes, c.unused)
		}
	}
}

// Two releases in one namespace must not write to each other's objects.
func TestTheChartNamesItsObjectsAfterTheRelease(t *testing.T) {
	everything := []string{
		"-f", shipped.Path("helm", "codeq", raftValues), "--set", "secrets.webhookHmacSecret=x", "--set", "ingress.enabled=true",
		"--set", "serviceMonitor.enabled=true", "--set", "networkPolicy.enabled=true",
	}
	orders := chartObjects(t, manifestsOf(t, "orders", everything...))
	if len(orders) != 10 {
		t.Errorf("the release has the objects %v; want ten, or this test misses some", slices.Sorted(maps.Keys(orders)))
	}
	for name := range chartObjects(t, manifestsOf(t, "invoices", everything...)) {
		if orders[name] != nil {
			t.Errorf("two releases have %s", name)
		}
	}
	// A release that is called codeq, or like it, has the name once.
	for release, want := range map[string]string{"codeq": "codeq", "codeq-orders": "codeq-orders", "orders": "orders-codeq"} {
		if chartObjects(t, manifestsOf(t, release))["StatefulSet/"+want] == nil {
			t.Errorf("the release %s has no StatefulSet %s", release, want)
		}
	}
	if chartObjects(t, manifestsOf(t, "orders", "--set", "fullnameOverride=codeq"))["Service/codeq"] == nil {
		t.Error("fullnameOverride does not give a release the name that every one had before")
	}
}

// The chart of a release runs that release.
func TestTheChartIsTheOneOfTheNewestRelease(t *testing.T) {
	data, err := os.ReadFile(shipped.Path("CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	newest := regexp.MustCompile(`(?m)^## \[([^\]]+)\]`).FindSubmatch(data)
	if newest == nil {
		t.Fatal("CHANGELOG.md has no release")
	}
	release := string(newest[1])
	data, err = os.ReadFile(shipped.Path("helm", "codeq", "Chart.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var metadata map[string]any
	if err := yaml.Unmarshal(data, &metadata); err != nil {
		t.Fatal(err)
	}
	expect(t, metadata, map[string]any{"version": release, "appVersion": release})

	const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for want, args := range map[string][]string{
		"ghcr.io/osvaldoandrade/codeq-service:" + release: nil,
		"registry.example.com/codeq:1.2.3":                {"--set", "image.repository=registry.example.com/codeq", "--set", "image.tag=1.2.3"},
		"ghcr.io/osvaldoandrade/codeq-service@" + digest:  {"--set", "image.tag=1.2.3", "--set", "image.digest=" + digest},
	} {
		set := chartObjects(t, manifestsOf(t, "codeq", args...))["StatefulSet/codeq"]
		if got := at(list(set, "spec", "template", "spec", "containers")[0], "image"); got != want {
			t.Errorf("%v: the image is %v, want %v", args, got, want)
		}
	}
}

// What cannot work stops before anything is installed, and the operator hears
// what to do about it.
func TestTheChartRefusesWhatCannotWork(t *testing.T) {
	for _, c := range []struct {
		set  string
		says string
	}{
		{"replicaCount=0", "3 or 5"},
		{"replicaCount=2", "3 or 5"},
		{"replicaCount=4", "3 or 5"},
		{"replicaCount=7", "3 or 5"},
		{"raft.bootstrap=auto", "raft.bootstrap was a value of the release candidates"},
		{"raft.restored=false", "raft.restored was a value of the release candidates"},
		// What helm upgrade --reuse-values makes of a release of an older chart.
		{"networkPolicy=null,serviceMonitor=null,podSecurityContext=null,terminationGracePeriodSeconds=null", "--reuse-values"},
		{"autoscaling.enabled=true", "set replicaCount"},
		{"replicaCount=3,persistence.pebble.existingClaim=codeq-pebble", "replicaCount 1"},
		{"replicaCount=3,persistence.pebble.enabled=false", "needs persistence.pebble.enabled"},
		{"terminationGracePeriodSeconds=" + strconv.Itoa(config.DefaultGracePeriodSeconds+4), "to " + strconv.Itoa(config.DefaultGracePeriodSeconds+5) + " or more"},
		{"config.shutdown.gracePeriodSeconds=56", "to 61 or more"},
		{"terminationGracePeriodSeconds=null", "to 35 or more"}, // Kubernetes waits for 30 seconds then
		// Every chart up to v0.9.0 had the first two, so helm upgrade --reuse-values brings them.
		{
			"config.localArtifactsDir=/tmp/codeq-artifacts,config.allowedClockSkewSeconds=60",
			"config.allowedClockSkewSeconds (it had no effect), config.localArtifactsDir (the server stores no files any more, and a worker sends the url of each one",
		},
		{"config.localArtifactsDir=/data", "because helm upgrade --reuse-values keeps the values of that one"},
		{"config.identityServiceApiKey=x", "with them: config.identityServiceApiKey (it had no effect). Delete them."},
		{"secrets.identityServiceApiKey=x", "with them: secrets.identityServiceApiKey (it had no effect). Delete them."},
		{"config.raft.topicCatalogProtocol=v1", "config.raft.topicCatalogProtocol (the cluster version turns topics and schedules on"},
		{"config.raft.scheduleCatalogProtocol=v1", "config.raft.scheduleCatalogProtocol (the cluster version turns topics and schedules on"},
		{"config.webhookHmacSecret=x", "Set secrets.webhookHmacSecret"},
		{"config.persistenceConfig.path=/data", "Set persistence.pebble.path"},
		{"config.persistenceConfig=x", "has to be a mapping"},
		{"config.raft.bootstrap=false", "from replicaCount"},
		{"config.raft.peers.codeq-0=host:7000", "from replicaCount"},
		{"config.raft.join[0]=http://codeq-0:8080", "from replicaCount"},
		{"config.tls.http.certFile=/tls.crt", "belongs under tls"},
		{"tls.enabled=true", "names a certificate, such as tls.default.secretName"},
		{"tls.http.secretName=a,tls.http.clientAuth=require", "the kubelet has none for its probes"},
		{"tls.http.secretName=a,tls.http.clientAuth=Require", "the kubelet has none for its probes"},
		{"tls.default.secretName=a,tls.default.clientAuth=require", "the kubelet has none for its probes"},
		{"tls.certManager.enabled=true,tls.default.secretName=a", "tls.certManager.issuerRef.name"},
		{certManager, "the secretName of a listener"},
		{certManager + ",tls.certManager.raftIssuerRef.name=nodes-ca,tls.default.secretName=a,tls.raft.mode=strict", "a secretName that tls.default does not have"},
	} {
		if refusal := refusalOf(t, "--set", c.set); !strings.Contains(refusal, c.says) {
			t.Errorf("%s: helm says %q, want it to say %q", c.set, refusal, c.says)
		}
	}
	// The rest of raft is the operator's, and works without a cluster too: a
	// single node can be kept from taking a new format before its upgrade.
	for _, replicas := range []string{"1", "3"} {
		raft := at(validated(t, chart(t, "--set", "replicaCount="+replicas, "--set", "config.raft.maxClusterVersion=2,config.raft.allowInsecure=true")), "raft")
		expect(t, raft.(map[string]any), map[string]any{"enabled": replicas != "1", "maxClusterVersion": 2, "allowInsecure": true})
	}
}

// The nodes of a cluster replicate on a port that every pod reaches. The server
// does not start with that port in plaintext unless it is told that this is
// meant, so the chart refuses such a release before Helm replaces a pod, and
// names both ways out. The chart does not choose one of them itself.
func TestTheChartRefusesAClusterInPlaintext(t *testing.T) {
	for _, set := range []string{
		"replicaCount=3",
		"replicaCount=5,config.raft.allowInsecure=false",
		"replicaCount=3,tls.raft.mode=off",
		"replicaCount=3,tls.raft.secretName=raft-tls",
		// A certificate for the other listeners turns nothing on for Raft.
		"replicaCount=3,tls.default.secretName=codeq-tls",
	} {
		refusal := refusalOf(t, "--set", set)
		for _, part := range []string{
			"would replicate in plaintext on a port that other pods can reach", "since v0.9.0 the server does not start like that",
			"tls.raft.secretName and tls.raft.mode", `under "TLS"`, "port 7000", "config.raft.allowInsecure: true",
		} {
			if !strings.Contains(refusal, part) {
				t.Errorf("%s: helm refuses it with %q, want it to say %q", set, refusal, part)
			}
		}
	}

	// The cluster values of the chart say that plaintext is meant, and what that means.
	env := chart(t, "-f", shipped.Path("helm", "codeq", raftValues))
	expect(t, at(validated(t, env), "raft").(map[string]any), map[string]any{"enabled": true, "bindAddr": ":7000", "allowInsecure": true})
	// Without the setting the server refuses the file that the chart would have written.
	env["RAFT_ALLOW_INSECURE"] = "false"
	if _, stderr, status := run(t, env, "--validate"); status != 1 || !strings.HasPrefix(stderr, `[ERROR] raft.allowInsecure is not true, and Raft would listen without TLS at raft.bindAddr ":7000"`) {
		t.Errorf("without the setting: exit status %d, errors:\n%s\nwant the refusal of the server", status, stderr)
	}

	// Certificates are the other way, and the mode in which a cluster that runs begins with them.
	for _, mode := range []string{"strict", "permissive"} {
		pods, _ := withSecrets(t, manifestsOf(t, "codeq", "--set", "replicaCount=3,tls.raft.secretName=raft-tls,tls.raft.mode="+mode))
		for pod, env := range pods {
			got := validated(t, env)
			if at(got, "tls", "raft", "mode") != mode || at(got, "raft", "allowInsecure") != false {
				t.Errorf("%s: tls.raft.mode is %v and raft.allowInsecure %v, want %s and false", pod, at(got, "tls", "raft", "mode"), at(got, "raft", "allowInsecure"), mode)
			}
		}
	}

	// A single node has no such port.
	if raft := at(validated(t, chart(t)), "raft"); at(raft, "enabled") != false {
		t.Errorf("a single node runs with raft = %v", raft)
	}
}

// The server does not start until it knows who signs the tokens of producers. The chart
// hears of it before Helm replaces a server that ran with the service that was built in.
func TestTheChartNeedsAnIdentityProvider(t *testing.T) {
	_, refusal := render(t, "codeq", nil)
	for _, part := range []string{"config.identityServiceUrl is required", "config.identityJwksUrl with config.identityIssuer", "config.producerAuthProvider, such as static", `under "Tokens"`, "UPGRADING.md"} {
		if !strings.Contains(refusal, part) {
			t.Errorf("without values helm says %q, want it to say %q", refusal, part)
		}
	}
	for name, args := range map[string][]string{
		"the URL of a provider": {"--set", "config.identityServiceUrl=https://id.example.com"},
		"the URL of a key set":  {"--set", "config.identityJwksUrl=https://id.example.com/jwks,config.identityIssuer=https://id.example.com"},
		"another provider":      {"--set", "config.producerAuthProvider=static"},
		"a cluster":             {"-f", shipped.Path("helm", "codeq", raftValues)},
		"a variable":            {"--set", "extraEnv[0].name=LOG_LEVEL,extraEnv[0].value=warn,extraEnv[1].name=IDENTITY_SERVICE_URL,extraEnv[1].value=https://id.example.com"},
		// Nobody but Kubernetes knows what is in it.
		"variables from elsewhere": {"--set", "extraEnvFrom[0].secretRef.name=mine"},
	} {
		if _, refusal := render(t, "codeq", args); refusal != "" {
			t.Errorf("%s: helm says %q", name, refusal)
		}
	}
	if _, refusal := render(t, "codeq", []string{"--set", "extraEnv[0].name=LOG_LEVEL,extraEnv[0].value=warn"}); refusal == "" {
		t.Error("a variable that names no identity provider is taken for one")
	}
}

// Large numbers go through the templates more than once.
func TestTheChartKeepsLargeNumbers(t *testing.T) {
	got := validated(t, chart(t, "--set", "config.limits.maxBodyBytes=33554432", "--set", "config.storage.reserveBytes=10737418240"))
	if body, reserve := at(got, "limits", "maxBodyBytes"), at(got, "storage", "reserveBytes"); body != 33554432 || reserve != 10737418240 {
		t.Errorf("maxBodyBytes = %v, reserveBytes = %v", body, reserve)
	}
}
