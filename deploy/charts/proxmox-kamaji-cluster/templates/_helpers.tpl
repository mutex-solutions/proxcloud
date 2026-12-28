{{- /* "true" when controlPlane.kind is kubeadm (the platform's own cluster), "" for kamaji (a tenant cluster). */ -}}
{{- define "pkc.kubeadm" -}}
{{- $kind := (.Values.controlPlane | default dict).kind | default "kamaji" -}}
{{- if not (has $kind (list "kamaji" "kubeadm")) -}}
{{- fail (printf "controlPlane.kind %q: kamaji or kubeadm" $kind) -}}
{{- end -}}
{{- if eq $kind "kubeadm" }}true{{ end -}}
{{- end -}}
{{- /* "true" when the cluster gets its autoscaler (autoscaler.yaml): a group autoscales, or autoscaler.enabled. */ -}}
{{- define "pkc.autoscaler" -}}
{{- $on := (.Values.autoscaler | default dict).enabled -}}
{{- range .Values.nodeGroups }}{{- if .autoscale }}{{- $on = true }}{{- end }}{{- end -}}
{{- if $on }}true{{ end -}}
{{- end -}}
{{- /* "" when no node group has GPUs (machineGPUs), "taint" when a group that has them keeps ordinary pods off, else "true". */ -}}
{{- define "pkc.gpus" -}}
{{- $gpus := "" -}}
{{- range .Values.nodeGroups }}{{- with .machineGPUs }}
{{- if .taint }}{{- $gpus = "taint" }}{{- else if not $gpus }}{{- $gpus = "true" }}{{- end }}
{{- end }}{{- end -}}
{{- $gpus -}}
{{- end -}}
{{- /*
The shares of one count over the PVE nodes of a group, as JSON {<node>: <machines>}: the placement map when there is
one, else an even split, the first nodes taking the remainder. Input: group, key (the map's value name), countKey (the
count's), count, nodes, atLeast (the map may place more than count; without it exactly count).
*/ -}}
{{- define "pkc.shares" -}}
{{- $in := . -}}
{{- $placement := index $in.group $in.key | default dict -}}
{{- $sum := 0 -}}
{{- range $node, $n := $placement -}}
{{- if not (has $node $in.nodes) -}}
{{- fail (printf "node group %s: %s names node %q, which machineImageId has no image on" $in.group.name $in.key $node) -}}
{{- end -}}
{{- if lt (int $n) 0 -}}
{{- fail (printf "node group %s: %s of node %q is negative" $in.group.name $in.key $node) -}}
{{- end -}}
{{- $sum = add $sum (int $n) -}}
{{- end -}}
{{- if and $placement (or (lt (int $sum) $in.count) (and (gt (int $sum) $in.count) (not $in.atLeast))) -}}
{{- fail (printf "node group %s: %s places %d machines, %s is %d" $in.group.name $in.key (int $sum) $in.countKey $in.count) -}}
{{- end -}}
{{- $shares := dict -}}
{{- $n := len $in.nodes -}}
{{- range $i, $node := $in.nodes -}}
{{- $share := div $in.count $n -}}
{{- if lt $i (int (mod $in.count $n)) }}{{- $share = add1 $share }}{{- end -}}
{{- if $placement }}{{- $share = int (get $placement $node | default 0) }}{{- end -}}
{{- $_ := set $shares $node (int $share) -}}
{{- end -}}
{{- toJson $shares -}}
{{- end -}}

{{- /* Only hosted clusters with support for both pod tokens and warm-image credential checks. */ -}}
{{- define "pkc.registryIdentity" -}}
{{- $id := .Values.registryIdentity | default dict -}}
{{- if and $id.hosts (not (include "pkc.kubeadm" .)) (semverCompare ">=1.35.0-0" (.Values.kubernetesVersion | toString | trimPrefix "v")) -}}
{{- if ne ($id.audience | default "") "registry.proxcloud.io" -}}
{{- fail "registryIdentity.audience must be registry.proxcloud.io" -}}
{{- end -}}
{{- if not (regexMatch "^cluster\\.[a-zA-Z0-9_-]+\\.[a-zA-Z0-9_-]+$" ($id.user | default "")) -}}
{{- fail "registryIdentity.user must be cluster.<serviceId>.<externalId>" -}}
{{- end -}}
{{- range $host := $id.hosts -}}
{{- if not (regexMatch "^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+(:[0-9]{1,5})?$" $host) -}}
{{- fail "registryIdentity.hosts must be exact lower-case DNS names, optionally with a port" -}}
{{- end -}}
{{- end -}}
true
{{- end -}}
{{- end -}}
