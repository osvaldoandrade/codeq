{{/*
What stops a release before Helm changes anything, each with what to do about
it. validate.yaml runs all of them.
*/}}

{{/* Values that cannot work. */}}
{{- define "codeq.checkValues" -}}
{{- if not (has (int .Values.replicaCount) (list 1 3 5)) -}}
{{- fail (printf "replicaCount is %v. It is 1 for a single node, and 3 or 5 for a Raft cluster of that many nodes" .Values.replicaCount) -}}
{{- end -}}

{{- if and (include "codeq.clustered" .) .Values.persistence.pebble.existingClaim -}}
{{- fail (printf "persistence.pebble.existingClaim names one volume, and each of the %v nodes of a cluster needs its own. It is for replicaCount 1" .Values.replicaCount) -}}
{{- end -}}
{{- if and (include "codeq.clustered" .) (not .Values.persistence.pebble.enabled) -}}
{{- fail "a Raft cluster needs persistence.pebble.enabled: a node that forgets what it has voted for and stored can take acknowledged tasks with it" -}}
{{- end -}}

{{- /* 30 is what the server takes unless it is told otherwise. The rest is for
Kubernetes, which begins to count before the server does, and for the last sync of the
stores, which gets two seconds on top when the disk does not answer. */ -}}
{{- $stop := (.Values.config.shutdown | default dict).gracePeriodSeconds | default 30 | int -}}
{{- $needed := add $stop 5 | int -}}
{{- if lt (int .Values.terminationGracePeriodSeconds) $needed -}}
{{- fail (printf "terminationGracePeriodSeconds is %v, and the server takes up to %d seconds to stop (config.shutdown.gracePeriodSeconds). Kubernetes would kill it before it has finished. Set terminationGracePeriodSeconds to %d or more" .Values.terminationGracePeriodSeconds $stop $needed) -}}
{{- end -}}

{{- /* The server does not start without one of these. A variable has it too: extraEnv says
which ones there are, and only Kubernetes knows what extraEnvFrom brings. */ -}}
{{- $identity := or .Values.config.identityServiceUrl .Values.config.identityJwksUrl .Values.config.producerAuthProvider .Values.extraEnvFrom -}}
{{- range .Values.extraEnv -}}
{{- if has .name (list "IDENTITY_SERVICE_URL" "IDENTITY_JWKS_URL" "PRODUCER_AUTH_PROVIDER") -}}
{{- $identity = true -}}
{{- end -}}
{{- end -}}
{{- if not $identity -}}
{{- fail "config.identityServiceUrl is required, or config.identityJwksUrl with config.identityIssuer: they say who signs the tokens of your producers, and the server does not start without them. To check the tokens in another way, name a provider in config.producerAuthProvider, such as static. The README of the chart has examples under \"Tokens\"" -}}
{{- end -}}
{{- if .Values.config.webhookHmacSecret -}}
{{- fail "config.webhookHmacSecret is a secret, and config ends up in a ConfigMap. Set secrets.webhookHmacSecret" -}}
{{- end -}}
{{- $persistence := .Values.config.persistenceConfig -}}
{{- if and $persistence (not (kindIs "map" $persistence)) -}}
{{- fail "config.persistenceConfig has to be a mapping, because the chart adds the path to it" -}}
{{- end -}}
{{- if ($persistence | default dict).path -}}
{{- fail "the chart sets config.persistenceConfig.path. Set persistence.pebble.path, where the volume is mounted" -}}
{{- end -}}
{{- /* The kubelet sends its probes to the address of the pod, and the Services and the
other nodes come in there too. No address that a value can name is the one of every pod,
and on loopback no pod would ever be ready. */ -}}
{{- if .Values.config.bindAddr -}}
{{- fail (printf "config.bindAddr is %v, and in a pod the HTTP listener has to be on every interface, as it is without the setting: the kubelet sends its probes to the address of the pod, and the Services and the other nodes come in there. Delete it. To decide who reaches the port, see networkPolicy.enabled" .Values.config.bindAddr) -}}
{{- end -}}
{{- range $setting := list "enabled" "selfId" "muxEnabled" "bindAddr" "bootstrap" "peers" "peerHTTPAddrs" "join" -}}
{{- if hasKey ($.Values.config.raft | default dict) $setting -}}
{{- fail (printf "config.raft.%s is up to the chart, which knows the nodes from replicaCount. Delete it" $setting) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* Values under tls that cannot work. */}}
{{- define "codeq.checkTLS" -}}
{{- range $block, $settings := .Values.tls -}}
{{- if and $settings (not (kindIs "map" $settings)) -}}
{{- fail (printf "tls.%s is no block with settings. A listener has TLS once its block names a certificate, such as tls.default.secretName" $block) -}}
{{- end -}}
{{- end -}}
{{- if .Values.config.tls -}}
{{- fail "config.tls belongs under tls, next to config. The chart mounts the Secrets of the listeners and has to know which ones have a certificate, for the probes and for the addresses of the nodes. A block there takes the same settings" -}}
{{- end -}}
{{- if eq (include "codeq.http" . | fromYaml).clientAuth "require" -}}
{{- fail "the HTTP listener would require a certificate of its clients, and the kubelet has none for its probes: Kubernetes would restart the pods for ever. Give tls.http a secretName and clientAuth request, which verifies the certificate of every client that has one; see docs/security/transport.md" -}}
{{- end -}}
{{- $certManager := (.Values.tls | default dict).certManager | default dict -}}
{{- if $certManager.enabled -}}
{{- if not ($certManager.issuerRef | default dict).name -}}
{{- fail "tls.certManager.enabled needs tls.certManager.issuerRef.name: the issuer that signs the certificates" -}}
{{- end -}}
{{- $secrets := include "codeq.tlsSecrets" . | fromYaml -}}
{{- if not $secrets -}}
{{- fail "tls.certManager.enabled needs the secretName of a listener, such as tls.default.secretName: the Secret that cert-manager writes" -}}
{{- end -}}
{{- range $listener, $secret := omit $secrets "raft" -}}
{{- if and ($certManager.raftIssuerRef | default dict).name (eq $secret (include "codeq.raftSecret" $)) -}}
{{- fail (printf "tls.certManager.raftIssuerRef signs the certificate of the nodes and nothing else. Give tls.raft a secretName that tls.%s does not have" $listener) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
A cluster whose nodes would replicate in plaintext, on a port that every pod can
reach, while nobody has said that this is meant. The server does not start like
that: no pod of a new release would get ready, and in a release that runs the first
pod that is replaced would stay down. The mode permissive takes plaintext too, for
as long as a cluster needs to get to TLS, and the server starts with it.
*/}}
{{- define "codeq.checkPlaintext" -}}
{{- if include "codeq.clustered" . -}}
{{- $mode := ((include "codeq.tlsConfig" . | fromYaml).raft | default dict).mode | default "off" | toString | trim | lower -}}
{{- $meant := eq ((.Values.config.raft | default dict).allowInsecure | toString) "true" -}}
{{- if and (eq $mode "off") (not $meant) -}}
{{- fail (printf "replicaCount is %v, a Raft cluster, and its nodes have no TLS among themselves (tls.raft.mode): they would replicate in plaintext on a port that other pods can reach, and the server does not start like that. Give the nodes certificates with tls.raft.secretName and tls.raft.mode, strict in a new cluster and permissive first in one that runs; the README of the chart has both under \"TLS\". Or, if something else keeps everyone but the nodes from port %s, such as networkPolicy.enabled or a service mesh, say that plaintext is meant: config.raft.allowInsecure: true" .Values.replicaCount (include "codeq.raftPort" .)) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
A change that a live release cannot make. Helm answers lookup only when it talks
to Kubernetes: helm template finds nothing, and neither does this check.
*/}}
{{- define "codeq.checkUpgrade" -}}
{{- with include "codeq.liveConfig" . -}}
{{- $raft := (. | fromYaml).raft | default dict -}}
{{- $was := $raft.enabled | default false -}}
{{- $will := eq (include "codeq.clustered" $) "true" -}}
{{- if and $will (not $was) -}}
{{- fail (printf "this release is a single node and replicaCount is now %v. A cluster does not take over the tasks of a single node. Install the cluster as a second release; the README of the chart has the steps under \"From a single node to a cluster\"" $.Values.replicaCount) -}}
{{- end -}}
{{- if and $was (not $will) -}}
{{- fail "this release is a cluster and replicaCount is now 1. One node of a cluster need not have its last writes. Install a single node as a second release; the README of the chart has the steps under \"From a single node to a cluster\", which work in this direction too" -}}
{{- end -}}

{{- $set := lookup "apps/v1" "StatefulSet" $.Release.Namespace (include "codeq.fullname" $) -}}
{{- $ready := gt (($set.status | default dict).readyReplicas | default 0 | int) 0 -}}

{{- /* The nodes that start first become the members of the cluster. An empty one that
comes while they do that could take itself for one of them, and nobody could add it.
One that comes back with its volume knows better, and a cluster that has lost its
quorum may need it. */ -}}
{{- $nodes := len ($raft.peers | default dict) -}}
{{- $next := printf "pebble-%s-%d" (include "codeq.fullname" $) $nodes -}}
{{- if and $was $will (not $ready) (ne $nodes (int $.Values.replicaCount)) (not (lookup "v1" "PersistentVolumeClaim" $.Release.Namespace $next)) -}}
{{- fail (printf "none of the %d nodes of this cluster is ready, so it may not have formed yet. Leave replicaCount at %d until they are, and change it in another upgrade" $nodes $nodes) -}}
{{- end -}}

{{- /* A node that speaks only plaintext and one that speaks only TLS do not
understand each other: the first pod that is replaced would never be ready, and
the cluster would go on without it. A cluster that never had a ready node has
nothing to lose. */ -}}
{{- if and $was $will $ready -}}
{{- $steps := list "off" "permissive" "permissive with dialTLS" "strict" -}}
{{- $from := include "codeq.raftTLSStep" ((. | fromYaml).tls | default dict) | int -}}
{{- $to := include "codeq.raftTLSStep" (include "codeq.tlsConfig" $ | fromYaml) | int -}}
{{- if gt (max (sub $from $to) (sub $to $from)) 1 -}}
{{- fail (printf "tls.raft would go from %s to %s, and the nodes with the one do not understand the nodes with the other. The steps are %s: take one with each upgrade, in this order or back. The README of the chart has them under \"TLS in a cluster that runs\"" (index $steps $from) (index $steps $to) (join ", " $steps)) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- /* Under another name the release would be a new one without tasks, and Helm
would delete the server that has them. */ -}}
{{- range $set := (lookup "apps/v1" "StatefulSet" .Release.Namespace "").items -}}
{{- if and (include "codeq.isOurs" (dict "root" $ "object" $set)) (ne $set.metadata.name (include "codeq.fullname" $)) -}}
{{- fail (printf "the objects of this release are called %s, its volumes and the Service that your clients use included, and these values would call them %s. Set fullnameOverride=%s to keep them" $set.metadata.name (include "codeq.fullname" $) $set.metadata.name) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
"true" for an object that this chart made for the release, or nothing. When the
chart is a part of another one, the other parts are in the release too, and only
the name of the application tells them apart. Called with a dict: root, object.
*/}}
{{- define "codeq.isOurs" -}}
{{- $labels := .object.metadata.labels | default dict -}}
{{- if and
      (eq (index $labels "app.kubernetes.io/instance" | toString) .root.Release.Name)
      (eq (index $labels "app.kubernetes.io/managed-by" | toString) .root.Release.Service)
      (or .root.Chart.IsRoot (eq (index $labels "app.kubernetes.io/name" | toString) (include "codeq.name" .root))) -}}true{{- end -}}
{{- end -}}
