{{- define "ateor.labels" -}}
app.kubernetes.io/part-of: agent-substrate-or
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version | replace "+" "_" }}
{{- with .Values.global.commonLabels }}
{{ toYaml . }}
{{- end }}
{{- end -}}

{{- define "ateor.substrate.api" -}}
{{- .Values.substrate.api | default (printf "api.%s.svc:443" .Values.substrate.namespace) -}}
{{- end -}}

{{- define "ateor.substrate.router" -}}
{{- .Values.substrate.router | default (printf "https://atenet-router.%s.svc:443" .Values.substrate.namespace) -}}
{{- end -}}

{{- define "ateor.substrate.issuer" -}}
{{- .Values.substrate.actorTokenIssuer | default (printf "https://idp.%s.svc" .Values.substrate.namespace) -}}
{{- end -}}

{{- define "ateor.gateway.host" -}}
{{- printf "ateor-gateway.%s.svc.%s" .Release.Namespace .Values.kubernetesClusterDomain -}}
{{- end -}}

{{/* The identity a component signs in to Agent Substrate with. */}}
{{- define "ateor.principal" -}}
{{- printf "spiffe://%s/ns/%s/sa/%s" .root.Values.substrate.trustDomain .root.Release.Namespace .name -}}
{{- end -}}

{{/* A client certificate and the CA that verifies Agent Substrate's servers. */}}
{{- define "ateor.substrate.volume" -}}
- name: substrate
  projected:
    sources:
    - podCertificate:
        signerName: {{ .Values.substrate.signers.podIdentity }}
        keyType: ECDSAP256
        credentialBundlePath: credential-bundle.pem
    - clusterTrustBundle:
        signerName: {{ .Values.substrate.signers.serviceDNS }}
        labelSelector:
          matchLabels:
            podcert.ate.dev/canarying: live
        path: ca.crt
{{- end -}}

{{- define "ateor.postgres.env" -}}
- name: ATEOR_POSTGRES_DSN
  valueFrom:
    secretKeyRef:
      name: {{ .Values.postgres.connectionStringSecretRef.name }}
      key: {{ .Values.postgres.connectionStringSecretRef.key }}
{{- end -}}

{{/* An image reference: by digest when one is set, by tag otherwise. */}}
{{- define "ateor.image" -}}
{{- if .image.digest -}}
{{- printf "%s@%s" .image.repository .image.digest -}}
{{- else -}}
{{- printf "%s:%s" .image.repository (.image.tag | default .root.Chart.AppVersion) -}}
{{- end -}}
{{- end -}}

{{- define "ateor.containerSecurityContext" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities:
  drop: [ALL]
{{- end -}}

{{- define "ateor.podSecurityContext" -}}
runAsNonRoot: true
runAsUser: 65532
runAsGroup: 65532
seccompProfile:
  type: RuntimeDefault
{{- end -}}
