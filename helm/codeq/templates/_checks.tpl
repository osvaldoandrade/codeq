{{/*
What stops a release before Helm changes anything, each with what to do about
it. validate.yaml runs all of them.
*/}}

{{/* Values that cannot work. */}}
{{- define "codeq.checkValues" -}}
{{- if not .Values.networkPolicy -}}
{{- fail "these are the values of an older chart, which helm upgrade --reuse-values keeps, its image included. Give your own values with -f instead" -}}
{{- end -}}

{{- if not (has (int .Values.replicaCount) (list 1 3 5)) -}}
{{- fail (printf "replicaCount is %v. It is 1 for a single node, and 3 or 5 for a Raft cluster of that many nodes" .Values.replicaCount) -}}
{{- end -}}
{{- range $setting := list "bootstrap" "restored" -}}
{{- if hasKey ($.Values.raft | default dict) $setting -}}
{{- fail (printf "raft.%s was a value of the release candidates of v0.8.0. The nodes now find out by themselves whether they form a cluster or wait to be added. Delete it" $setting) -}}
{{- end -}}
{{- end -}}
{{- if (.Values.autoscaling | default dict).enabled -}}
{{- fail "autoscaling is gone since v0.8.0: a data directory belongs to one server, and the members of a cluster are added one at a time. Delete autoscaling and set replicaCount" -}}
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

{{- if eq (toString .Values.config.allowProducerAsWorker) "true" -}}
{{- fail "config.allowProducerAsWorker was removed in v0.7.0: it let every token that may create tasks work on them too; give the tokens of your workers the worker scopes they use and eventTypes, and delete this value or set it to false; see UPGRADING.md (https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/UPGRADING.md)" -}}
{{- end -}}
{{- range $setting := list "subscriptionMinIntervalSeconds" "subscriptionCleanupIntervalSeconds" -}}
{{- if hasKey $.Values.config $setting -}}
{{- fail (printf "config.%s was removed in v0.9.0 with the queue-ready worker subscriptions, and the server does not start with it, whatever its value: delete it from your values; see UPGRADING.md (https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/UPGRADING.md)" $setting) -}}
{{- end -}}
{{- end -}}
{{- /* What v1.0.0 removed. All of it at once, because the charts before had two of these
values and an operator can have a copy of all. */ -}}
{{- $removed := list -}}
{{- range $setting, $why := dict
      "localArtifactsDir" "the server stores no files any more, and a worker sends the url of each one with its result"
      "allowedClockSkewSeconds" "it had no effect"
      "identityServiceApiKey" "it had no effect" -}}
{{- if hasKey $.Values.config $setting -}}
{{- $removed = append $removed (printf "config.%s (%s)" $setting $why) -}}
{{- end -}}
{{- end -}}
{{- range $setting := list "topicCatalogProtocol" "scheduleCatalogProtocol" -}}
{{- if hasKey ($.Values.config.raft | default dict) $setting -}}
{{- $removed = append $removed (printf "config.raft.%s (the cluster version turns topics and schedules on: see on GET /version that clusterVersion is 1 or above)" $setting) -}}
{{- end -}}
{{- end -}}
{{- if .Values.secrets.identityServiceApiKey -}}
{{- $removed = append $removed "secrets.identityServiceApiKey (it had no effect)" -}}
{{- end -}}
{{- if $removed -}}
{{- fail (printf "v1.0.0 removed some values, and the server does not start with them: %s. Delete them. One that your values do not have comes from the older chart, because helm upgrade --reuse-values keeps the values of that one: give your own values with -f instead; see UPGRADING.md (https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/UPGRADING.md)" (join ", " $removed)) -}}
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
{{- fail "config.identityServiceUrl is required, or config.identityJwksUrl with config.identityIssuer: they say who signs the tokens of your producers, and the server does not start without them. To check the tokens in another way, name a provider in config.producerAuthProvider, such as static. The README of the chart has examples under \"Tokens\". Up to v0.9.0 the default was http://api.codecompany.ai; see UPGRADING.md (https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/UPGRADING.md)" -}}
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
that since v0.9.0: no pod of a new release would get ready, and in a release that
runs the first pod that is replaced would stay down. The mode permissive takes
plaintext too, for as long as a cluster needs to get to TLS, and the server starts
with it.
*/}}
{{- define "codeq.checkPlaintext" -}}
{{- if include "codeq.clustered" . -}}
{{- $mode := ((include "codeq.tlsConfig" . | fromYaml).raft | default dict).mode | default "off" | toString | trim | lower -}}
{{- $meant := eq ((.Values.config.raft | default dict).allowInsecure | toString) "true" -}}
{{- if and (eq $mode "off") (not $meant) -}}
{{- fail (printf "replicaCount is %v, a Raft cluster, and its nodes have no TLS among themselves (tls.raft.mode): they would replicate in plaintext on a port that other pods can reach, and since v0.9.0 the server does not start like that. Give the nodes certificates with tls.raft.secretName and tls.raft.mode, strict in a new cluster and permissive first in one that runs; the README of the chart has both under \"TLS\". Or, if something else keeps everyone but the nodes from port %s, such as networkPolicy.enabled or a service mesh, say that plaintext is meant: config.raft.allowInsecure: true" .Values.replicaCount (include "codeq.raftPort" .)) -}}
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

{{- $volumes := list -}}
{{- range ($set.spec | default dict).volumeClaimTemplates -}}
{{- $volumes = append $volumes .metadata.name -}}
{{- end -}}
{{- if and $will (has "artifacts" $volumes) (not $.Values.persistence.artifacts.enabled) -}}
{{- fail (printf "each node of this cluster has a volume for artifacts. The server does not use it any more, but Kubernetes lets no upgrade take it away. Set persistence.artifacts.enabled=true and persistence.artifacts.size as they were, or first delete the StatefulSet and not its pods: kubectl delete statefulset %s --namespace %s --cascade=orphan. The README of the chart has more under \"Volumes for artifacts\"" (include "codeq.fullname" $) $.Release.Namespace) -}}
{{- end -}}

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
Up to v0.7.0 the chart installed a Deployment, and called its objects codeq
whatever the name of the release was. A release from then goes on with its tasks
when it keeps its names and its server is down before the new one starts. These
checks look for what would go wrong otherwise, before Helm changes anything.
*/}}
{{- define "codeq.checkMove" -}}
{{- $namespace := .Release.Namespace -}}
{{- $fullname := include "codeq.fullname" . -}}
{{- $guide := "The README of the chart has the steps under \"Moving from the chart of v0.7.0\"" -}}

{{- range $deployment := (lookup "apps/v1" "Deployment" $namespace "").items -}}
{{- if include "codeq.isOurs" (dict "root" $ "object" $deployment) -}}
{{- $name := $deployment.metadata.name -}}
{{- if and (ne $name $fullname) (not $.Values.fullnameOverride) -}}
{{- fail (printf "the objects of this release are called %s, its volume and the Service that your clients use included, and this chart would call them %s. Set fullnameOverride=%s to keep them. %s" $name $fullname $name $guide) -}}
{{- end -}}
{{- /* The old chart gave its pods all the labels. The pods of the StatefulSet have
fewer and do not count: an upgrade that failed halfway leaves one, and has to be
repeated. */ -}}
{{- $pods := list -}}
{{- range $pod := (lookup "v1" "Pod" $namespace "").items -}}
{{- if include "codeq.isOurs" (dict "root" $ "object" $pod) -}}
{{- $pods = append $pods $pod.metadata.name -}}
{{- end -}}
{{- end -}}
{{- if or $pods (gt (int $deployment.spec.replicas) 0) -}}
{{- $selector := printf "app.kubernetes.io/name=%s,app.kubernetes.io/instance=%s" (index $deployment.metadata.labels "app.kubernetes.io/name") $.Release.Name -}}
{{- fail (printf "the server of this release still runs. Stop it first, so that no two servers have the store open: kubectl scale deployment %s --namespace %s --replicas=0 && kubectl wait pod --for=delete --namespace %s --selector %s --timeout=2m. %s" $name $namespace $namespace $selector $guide) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- $used := include "codeq.claimName" . -}}
{{- $made := empty .Values.persistence.pebble.existingClaim | ternary $used "" -}}
{{- range $claim := (lookup "v1" "PersistentVolumeClaim" $namespace "").items -}}
{{- $name := $claim.metadata.name -}}
{{- if include "codeq.isOurs" (dict "root" $ "object" $claim) -}}
{{- if and (hasSuffix "-pebble" $name) (ne $name $used) -}}
{{- $with := "replicaCount=1 and persistence.pebble.enabled=true" -}}
{{- if ne $name (printf "%s-pebble" $fullname) -}}{{- $with = printf "%s and persistence.pebble.existingClaim=%s" $with $name -}}{{- end -}}
{{- fail (printf "the claim %s has the tasks of this release, and with these values nothing uses it. To go on with them, run a single node with it: %s. To start without them, delete the claim. %s" $name $with $guide) -}}
{{- end -}}
{{- $policy := index ($claim.metadata.annotations | default dict) "helm.sh/resource-policy" | toString -}}
{{- if and $.Release.IsUpgrade (ne $name $made) (ne $policy "keep") -}}
{{- fail (printf "Helm would delete the claim %s, and the data on it, because the release does not have it any more. Tell it not to: kubectl annotate pvc %s --namespace %s helm.sh/resource-policy=keep. %s" $name $name $namespace $guide) -}}
{{- end -}}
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
