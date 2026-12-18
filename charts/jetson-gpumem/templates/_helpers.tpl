{{- define "jetson-gpumem.name" -}}
{{- $root := index . 0 -}}
{{- $component := index . 1 -}}
{{- $scope := printf "%s/%s/%s" $root.Release.Namespace $root.Release.Name $component -}}
{{- printf "%s-%s-%s" ($root.Release.Name | trunc 36 | trimSuffix "-") $component ($scope | sha256sum | trunc 12) -}}
{{- end -}}

{{- define "jetson-gpumem.selector" -}}
app.kubernetes.io/name: jetson-gpumem
app.kubernetes.io/instance: {{ (index . 0).Release.Name | quote }}
app.kubernetes.io/component: {{ index . 1 }}
{{- end -}}

{{- define "jetson-gpumem.labels" -}}
{{ include "jetson-gpumem.selector" . }}
app.kubernetes.io/managed-by: {{ (index . 0).Release.Service | quote }}
{{- end -}}

{{- define "jetson-gpumem.image" -}}
{{- printf "%s:%s" (required "image.repository is required" .Values.image.repository) (default .Chart.AppVersion .Values.image.tag) | quote -}}
{{- end -}}

{{- define "jetson-gpumem.nodeSelector" -}}
{{- $selector := deepCopy .Values.nodeSelector -}}
{{- $_ := set $selector "kubernetes.io/os" "linux" -}}
{{- $_ := set $selector "kubernetes.io/arch" "arm64" -}}
{{- toYaml $selector -}}
{{- end -}}

{{- define "jetson-gpumem.validateEntrypointMount" -}}
{{- $key := index . 0 -}}
{{- $mount := index . 1 -}}
{{- $entrypoint := "/usr/local/bin/jetson-gpumem" -}}
{{- if or (eq $mount $entrypoint) (hasPrefix (printf "%s/" $mount) $entrypoint) -}}
  {{- fail (printf "paths.%s mount %s hides the image entrypoint %s" $key $mount $entrypoint) -}}
{{- end -}}
{{- end -}}

{{- define "jetson-gpumem.validate" -}}
{{- $paths := .Values.paths -}}
{{- range $key, $value := $paths -}}
  {{- if or (not (isAbs $value)) (eq $value "/") (ne $value (clean $value)) -}}
    {{- fail (printf "paths.%s must be a normalized absolute path other than /" $key) -}}
  {{- end -}}
{{- end -}}
{{- range $key := list "hookLibrary" "criSocket" "podResourcesSocket" -}}
  {{- if eq (dir (index $paths $key)) "/" -}}
    {{- fail (printf "paths.%s must have a dedicated parent directory other than /" $key) -}}
  {{- end -}}
{{- end -}}
{{- $resource := .Values.gpumem.resourceName -}}
{{- $resourceParts := splitList "/" $resource -}}
{{- if or (hasSuffix "kubernetes.io" (first $resourceParts)) (gt (len (first $resourceParts)) 253) -}}
  {{- fail "gpumem.resourceName requires an extended resource domain outside kubernetes.io" -}}
{{- end -}}
{{- $managerMounts := dict
  "/tmp" "the Manager temporary volume"
  "/etc/passwd" "the Manager passwd file"
  "/etc/group" "the Manager group file"
  "/usr/bin/nvidia-cuda-mps-server" "the Manager MPS server executable"
  "/etc/jetson-gpumem/tegra-compatible" "the Manager Tegra compatible file" -}}
{{- $configuredMounts := dict "managerDir" $paths.managerDir "stateDir" $paths.stateDir "pipeRoot" $paths.pipeRoot "logRoot" $paths.logRoot "hookLibrary" (dir $paths.hookLibrary) "criSocket" (dir $paths.criSocket) "mpsControl" $paths.mpsControl -}}
{{- if ne (dir $paths.criSocket) (dir $paths.podResourcesSocket) -}}
  {{- $_ := set $configuredMounts "podResourcesSocket" (dir $paths.podResourcesSocket) -}}
{{- end -}}
{{- range $key, $value := $configuredMounts -}}
  {{- include "jetson-gpumem.validateEntrypointMount" (list $key $value) -}}
  {{- if hasKey $managerMounts $value -}}
    {{- fail (printf "paths.%s mount %s conflicts with %s" $key $value (get $managerMounts $value)) -}}
  {{- end -}}
  {{- $_ := set $managerMounts $value (printf "paths.%s" $key) -}}
{{- end -}}
{{- include "jetson-gpumem.validateEntrypointMount" (list "devicePluginDir" $paths.devicePluginDir) -}}
{{- if eq $paths.devicePluginDir $paths.managerDir -}}
  {{- fail "paths.devicePluginDir and paths.managerDir require distinct plugin mounts" -}}
{{- end -}}
{{- end -}}
