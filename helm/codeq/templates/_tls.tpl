{{/*
TLS. A block under tls is the block of that name in the configuration of the
server, with secretName besides: the Secret whose files the block names. What
the chart does not know itself, such as a misspelled name, is for the server to
refuse.
*/}}

{{/* Where a pod finds the Secret of a listener. Called with the name of the
listener. */}}
{{- define "codeq.tlsDirectory" -}}
/etc/codeq/tls/{{ kebabcase . }}
{{- end -}}

{{/* The Secret of every listener that has one, as YAML. */}}
{{- define "codeq.tlsSecrets" -}}
{{- $secrets := dict -}}
{{- range $listener, $settings := omit (.Values.tls | default dict) "certManager" -}}
{{- with ($settings | default dict).secretName -}}
{{- $_ := set $secrets $listener (toString .) -}}
{{- end -}}
{{- end -}}
{{- toYaml $secrets -}}
{{- end -}}

{{/*
The tls block of the configuration, as YAML, or nothing. A listener with a Secret
gets the files in it. What the operator sets wins over them, so a clientCAFile
can name the CA of clients whose certificates come from somewhere else.
*/}}
{{- define "codeq.tlsConfig" -}}
{{- $config := dict -}}
{{- $secrets := include "codeq.tlsSecrets" . | fromYaml -}}
{{- range $listener, $settings := omit (.Values.tls | default dict) "certManager" -}}
{{- $block := dict -}}
{{- range $name, $value := omit ($settings | default dict) "secretName" -}}
{{- /* Without quotes YAML reads off as false. */ -}}
{{- if and (eq $name "mode") (eq (toString $value) "false") -}}{{- $value = "off" -}}{{- end -}}
{{- if $value -}}{{- $_ := set $block $name $value -}}{{- end -}}
{{- end -}}
{{- if hasKey $secrets $listener -}}
{{- $directory := include "codeq.tlsDirectory" $listener -}}
{{- $files := dict "certFile" (printf "%s/tls.crt" $directory) "keyFile" (printf "%s/tls.key" $directory) "clientCAFile" (printf "%s/ca.crt" $directory) -}}
{{- if ne $listener "raft" -}}{{- $_ := set $files "clientAuth" "none" -}}{{- end -}}
{{- $block = merge $block $files -}}
{{- end -}}
{{- if $block -}}{{- $_ := set $config $listener $block -}}{{- end -}}
{{- end -}}
{{- if $config -}}{{- toYaml $config -}}{{- end -}}
{{- end -}}

{{/*
What the rest of the chart has to know to call the HTTP listener, as YAML: its
scheme, what it asks of its clients and, when its certificate comes from a
Secret, the name of that and the file with its CA. A listener without a block of
its own has the default one.
*/}}
{{- define "codeq.http" -}}
{{- $tls := include "codeq.tlsConfig" . | fromYaml -}}
{{- $listener := hasKey $tls "http" | ternary "http" "default" -}}
{{- $block := index $tls $listener | default dict -}}
scheme: {{ empty $block.certFile | ternary "http" "https" }}
clientAuth: {{ $block.clientAuth | default "none" | trim | lower }}
{{- with index (include "codeq.tlsSecrets" . | fromYaml) $listener }}
secretName: {{ . | quote }}
caFile: {{ include "codeq.tlsDirectory" $listener }}/ca.crt
{{- end }}
{{- end -}}

{{/* The Secret of the certificate that the nodes of a cluster show each other,
or nothing. */}}
{{- define "codeq.raftSecret" -}}
{{- $secrets := include "codeq.tlsSecrets" . | fromYaml -}}
{{- $raft := (include "codeq.tlsConfig" . | fromYaml).raft | default dict -}}
{{- if $raft.certFile -}}
{{- $secrets.raft | default "" -}}
{{- else if ne ($raft.mode | default "off") "off" -}}
{{- $secrets.default | default "" -}}
{{- end -}}
{{- end -}}

{{/*
How far the Raft port has come on the way from plaintext to TLS: 0 for off, 1 for
permissive, 2 for permissive with dialTLS and 3 for strict. Called with a tls block
of the server.
*/}}
{{- define "codeq.raftTLSStep" -}}
{{- $raft := .raft | default dict -}}
{{- $mode := $raft.mode | default "off" | trim | lower -}}
{{- if eq $mode "strict" -}}3
{{- else if ne $mode "permissive" -}}0
{{- else if $raft.dialTLS -}}2
{{- else -}}1
{{- end -}}
{{- end -}}
