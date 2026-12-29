// Package charttest installs the Helm chart (helm/codeq) in a Kubernetes cluster
// and works with what comes up.
//
// The tests that only render the chart see whether its manifests say the right
// thing. Whether the pods find each other, become ready and keep the tasks when
// the release changes shows in a cluster only. These tests make one with kind,
// run servers built from this tree and from the last release whose chart was a
// Deployment, and the one that the last release has published, and remove
// everything when they are done.
//
// They are test files behind the build tag "helm": `make test-helm` runs them.
// They need Docker, helm and kubectl, and never touch the cluster that the
// kubeconfig of the person who runs them leads to.
package charttest
