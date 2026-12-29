{{- define "codeq.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 52 | trimSuffix "-" -}}
{{- end -}}

{{/*
The name of the objects of a release. A release called codeq has the names that
every release had up to v0.7.0; any other has names of its own, so that several
fit in one namespace. 52 characters leave room for what Kubernetes adds to the
name of a StatefulSet in a label of its pods.
*/}}
{{- define "codeq.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 52 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 52 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 52 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "codeq.headlessName" -}}
{{ include "codeq.fullname" . }}-headless
{{- end -}}

{{- define "codeq.configName" -}}
{{ include "codeq.fullname" . }}-config
{{- end -}}

{{- define "codeq.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/name: {{ include "codeq.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{/*
The labels that find the servers of the release. They cannot change in a live
release, so nothing that a new chart or image changes is among them.
*/}}
{{- define "codeq.selectorLabels" -}}
app.kubernetes.io/name: {{ include "codeq.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: server
{{- end -}}

{{- define "codeq.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "codeq.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{- define "codeq.image" -}}
{{- if .Values.image.digest -}}
{{ .Values.image.repository }}@{{ .Values.image.digest }}
{{- else -}}
{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}
{{- end -}}
{{- end -}}

{{/* "true" when the release is a Raft cluster, or nothing. */}}
{{- define "codeq.clustered" -}}
{{- if gt (int .Values.replicaCount) 1 -}}true{{- end -}}
{{- end -}}

{{/*
The address of a stream, or nothing when the stream is closed. One that the operator
gives always counts. Without it the stream has its usual port, unless it would be less
protected than HTTP. The one of the workers also needs somebody who issues their tokens:
the server does not start with a stream that lets nobody in. Called with a dict: root,
stream (workerStream or producerStream, as in the values under tls).
*/}}
{{- define "codeq.streamAddr" -}}
{{- $config := .root.Values.config -}}
{{- $addr := index $config (printf "%sAddr" .stream) -}}
{{- if not (kindIs "invalid" $addr) -}}
{{ $addr }}
{{- else if not (include "codeq.heldBack" .) -}}
{{- if eq .stream "producerStream" -}}
:9092
{{- else if or $config.workerAuthProvider $config.workerJwksUrl -}}
:9091
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
"true" for a stream that nobody has opened or closed and that would speak plaintext next
to an HTTPS listener, or nothing. An operator who gave HTTP a certificate expects no
tokens in plaintext. Called like codeq.streamAddr.
*/}}
{{- define "codeq.heldBack" -}}
{{- $tls := include "codeq.tlsConfig" .root | fromYaml -}}
{{- $block := index $tls (hasKey $tls .stream | ternary .stream "default") | default dict -}}
{{- $https := eq (include "codeq.http" .root | fromYaml).scheme "https" -}}
{{- if and $https (not $block.certFile) (kindIs "invalid" (index .root.Values.config (printf "%sAddr" .stream))) -}}true{{- end -}}
{{- end -}}

{{/*
The ports that clients use, by name, as YAML. The settings of the server are the
one place that decides them.
*/}}
{{- define "codeq.clientPorts" -}}
http: {{ .Values.config.port | default 8080 | int }}
{{- with include "codeq.streamAddr" (dict "root" . "stream" "producerStream") }}
grpc-producer: {{ splitList ":" . | last | int }}
{{- end }}
{{- with include "codeq.streamAddr" (dict "root" . "stream" "workerStream") }}
grpc-worker: {{ splitList ":" . | last | int }}
{{- end }}
{{- end -}}

{{/* The port of the members of a cluster among themselves. All shards share it. */}}
{{- define "codeq.raftPort" -}}7000{{- end -}}

{{/*
The host name of a pod, which stays the same when the pod moves to another node.
It ends in "svc", so it needs no value for the domain of the Kubernetes cluster:
the search list of every pod completes it. Called with a dict: root, pod.
*/}}
{{- define "codeq.podHost" -}}
{{ .pod }}.{{ include "codeq.headlessName" .root }}.{{ .root.Release.Namespace }}.svc
{{- end -}}

{{/*
The claim that a single node uses for a volume: one of the operator, or the one
of the release. Nothing for a volume that is not kept, and in a cluster, where
each pod has a claim of its own. Called with a dict: root, volume.
*/}}
{{- define "codeq.claimName" -}}
{{- $settings := index .root.Values.persistence .volume -}}
{{- if $settings.existingClaim -}}
{{ $settings.existingClaim }}
{{- else if and $settings.enabled (not (include "codeq.clustered" .root)) -}}
{{ include "codeq.fullname" .root }}-{{ .volume }}
{{- end -}}
{{- end -}}

{{/* What a claim asks for. Called with the settings of the volume. */}}
{{- define "codeq.claimSpec" -}}
accessModes:
  - ReadWriteOnce
resources:
  requests:
    storage: {{ .size }}
{{- with .storageClass }}
storageClassName: {{ . }}
{{- end }}
{{- end -}}

{{/*
The settings that every pod shares, as YAML: config, the addresses of the streams,
the certificates of the listeners, and where the volume is mounted.
allowProducerAsWorker is gone; only false gets here (codeq.checkValues), which is
what the server does anyway.
*/}}
{{- define "codeq.sharedConfig" -}}
{{- $config := omit (deepCopy .Values.config) "allowProducerAsWorker" -}}
{{- $persistence := $config.persistenceConfig | default dict -}}
{{- $_ := set $persistence "path" .Values.persistence.pebble.path -}}
{{- $_ := set $config "persistenceConfig" $persistence -}}
{{- range $stream := list "workerStream" "producerStream" -}}
{{- $_ := set $config (printf "%sAddr" $stream) (include "codeq.streamAddr" (dict "root" $ "stream" $stream)) -}}
{{- end -}}
{{- with include "codeq.tlsConfig" . -}}
{{- $_ := set $config "tls" (fromYaml .) -}}
{{- end -}}
{{- toYaml $config -}}
{{- end -}}

{{/*
The configuration file of one pod. In a cluster it also says who the pod is and
who the members are. Called with a dict: root, ordinal.
*/}}
{{- define "codeq.podConfig" -}}
{{- $root := .root -}}
{{- $config := include "codeq.sharedConfig" $root | fromYaml -}}
{{- if include "codeq.clustered" $root -}}
{{- $fullname := include "codeq.fullname" $root -}}
{{- $raftPort := include "codeq.raftPort" $root -}}
{{- $httpPort := (include "codeq.clientPorts" $root | fromYaml).http | int -}}
{{- $http := include "codeq.http" $root | fromYaml -}}
{{- $peers := dict -}}
{{- $peerHTTPAddrs := dict -}}
{{- range $i := until (int $root.Values.replicaCount) -}}
{{- $pod := printf "%s-%d" $fullname $i -}}
{{- $host := include "codeq.podHost" (dict "root" $root "pod" $pod) -}}
{{- $_ := set $peers $pod (printf "%s:%s" $host $raftPort) -}}
{{- $_ := set $peerHTTPAddrs $pod (printf "%s://%s:%d" $http.scheme $host $httpPort) -}}
{{- end -}}
{{- $raft := $config.raft | default dict -}}
{{- $_ := set $raft "enabled" true -}}
{{- $_ := set $raft "selfId" (printf "%s-%d" $fullname (int .ordinal)) -}}
{{- $_ := set $raft "muxEnabled" true -}}
{{- $_ := set $raft "bindAddr" (printf ":%s" $raftPort) -}}
{{- /* The first pod may always form a cluster. With an empty volume it does that only
when each of the others has answered that it holds nothing either, and with a restored
one it forms the cluster alone. The others find out by themselves which it is, and
whether they have to wait until they are added. */ -}}
{{- $_ := set $raft "bootstrap" (eq (int .ordinal) 0) -}}
{{- $_ := set $raft "peers" $peers -}}
{{- $_ := set $raft "peerHTTPAddrs" $peerHTTPAddrs -}}
{{- if and $http.caFile (not (hasKey $raft "peerHTTPCAFile")) -}}
{{- $_ := set $raft "peerHTTPCAFile" $http.caFile -}}
{{- end -}}
{{- $_ := set $config "raft" $raft -}}
{{- end -}}
{{- toYaml $config -}}
{{- end -}}

{{/*
What the pods of the live release run with, as YAML: the file of the first pod,
or nothing at the first install and where Helm does not talk to Kubernetes
(helm template).
*/}}
{{- define "codeq.liveConfig" -}}
{{- $live := lookup "v1" "ConfigMap" .Release.Namespace (include "codeq.configName" .) -}}
{{- index ($live.data | default dict) (printf "%s-0.yaml" (include "codeq.fullname" .)) | default "" -}}
{{- end -}}

{{/*
What the Secret of the chart holds, as YAML: the environment variables of the
settings under secrets. Nothing is there when none is set or the operator
brings a Secret.
*/}}
{{- define "codeq.secretVariables" -}}
{{- if not .Values.secrets.existingSecret -}}
{{- $variables := dict -}}
{{- range $setting, $variable := dict
      "webhookHmacSecret" "WEBHOOK_HMAC_SECRET"
      "identityServiceApiKey" "IDENTITY_SERVICE_API_KEY"
      "producerAuthConfig" "PRODUCER_AUTH_CONFIG"
      "workerAuthConfig" "WORKER_AUTH_CONFIG" -}}
{{- with index $.Values.secrets $setting -}}
{{- $_ := set $variables $variable (kindIs "string" . | ternary . (toJson .)) -}}
{{- end -}}
{{- end -}}
{{- if $variables -}}{{- toYaml $variables -}}{{- end -}}
{{- end -}}
{{- end -}}

{{/* The Secret with the variables of the server, or nothing. */}}
{{- define "codeq.secretName" -}}
{{- if .Values.secrets.existingSecret -}}
{{- .Values.secrets.existingSecret -}}
{{- else if include "codeq.secretVariables" . -}}
{{ include "codeq.fullname" . }}-secrets
{{- end -}}
{{- end -}}
