{{/* Cluster API applies these objects again only when their text changed, and a detach deletes them in the cluster. The
intent makes the text of every binding a new one, also of the same machine. */}}
{{- define "pkc.metalWorkerAdmission" -}}
{{- $node := required "metalWorker.nodeName is required" .Values.metalWorker.nodeName -}}
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: proxcloud-metal-node
  annotations:
    proxcloud.io/worker-intent: {{ required "metalWorker.intent is required" .Values.metalWorker.intent | quote }}
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
      - apiGroups: [""]
        apiVersions: [v1]
        operations: [CREATE, UPDATE]
        resources: [nodes]
  matchConditions:
    - name: bound-node
      expression: object.metadata.name == {{ $node | quote }}
  validations:
    - expression: >-
        has(object.metadata.labels) &&
        object.metadata.labels['proxcloud.io/metal'] == 'true' &&
        object.metadata.labels['node.kubernetes.io/exclude-from-external-load-balancers'] == 'true' &&
        !('node-restriction.kubernetes.io/proxcloud-vm' in object.metadata.labels) &&
        (!has(object.spec.providerID) || object.spec.providerID == '') &&
        has(object.spec.taints) && object.spec.taints.exists(t,
          t.key == 'proxcloud.io/metal' && has(t.value) && t.value == 'true' && t.effect == 'NoSchedule')
      message: The physical worker must remain tainted and excluded from load balancers.
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: proxcloud-metal-node
spec:
  policyName: proxcloud-metal-node
  validationActions: [Deny]
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: proxcloud-metal-scratch
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
      - apiGroups: [""]
        apiVersions: [v1]
        operations: [CREATE, UPDATE]
        resources: [pods]
  variables:
    - name: toleratesMetal
      expression: >-
        has(object.spec.tolerations) && object.spec.tolerations.exists(t,
          (!has(t.effect) || t.effect == '' || t.effect == 'NoSchedule') &&
          ((has(t.operator) && t.operator == 'Exists' && (!has(t.key) || t.key == '' || t.key == 'proxcloud.io/metal')) ||
           (has(t.key) && t.key == 'proxcloud.io/metal' && has(t.value) && t.value == 'true')))
    - name: vmOnly
      expression: >-
        has(object.spec.nodeSelector) && 'node-restriction.kubernetes.io/proxcloud-vm' in object.spec.nodeSelector &&
        object.spec.nodeSelector['node-restriction.kubernetes.io/proxcloud-vm'] == 'true'
    - name: systemAgent
      expression: >-
        request.namespace == 'kube-system' && has(object.metadata.ownerReferences) &&
        object.metadata.ownerReferences.exists(o, o.kind == 'DaemonSet' && o.name in ['cilium', 'cilium-envoy', 'kube-proxy', 'konnectivity-agent'])
    - name: otherNode # the DaemonSet controller names the node of each of its pods
      expression: >-
        has(object.spec.affinity) && has(object.spec.affinity.nodeAffinity) &&
        has(object.spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution) &&
        object.spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms.all(t,
          has(t.matchFields) && t.matchFields.exists(f, f.key == 'metadata.name' && f.operator == 'In' && !({{ $node | quote }} in f.values)))
    - name: scratch
      expression: >-
        (!has(object.spec.hostPID) || !object.spec.hostPID) &&
        (!has(object.spec.hostIPC) || !object.spec.hostIPC) &&
        (!has(object.spec.hostNetwork) || !object.spec.hostNetwork) &&
        (!has(object.spec.volumes) || object.spec.volumes.all(v,
          has(v.emptyDir) || has(v.secret) || has(v.configMap) || has(v.projected) || has(v.downwardAPI)))
  validations:
    - expression: >-
        request.operation != 'CREATE' || !has(object.spec.nodeName) || object.spec.nodeName != {{ $node | quote }}
      message: Use the Kubernetes scheduler to place pods on the physical worker.
    - expression: >-
        (request.operation == 'UPDATE' && object.spec == oldObject.spec) ||
        !variables.toleratesMetal || variables.vmOnly || variables.otherNode || variables.systemAgent || variables.scratch
      message: Physical workers support only scratch and projected configuration; pin storage workloads to VM workers.
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: proxcloud-metal-scratch
spec:
  policyName: proxcloud-metal-scratch
  validationActions: [Deny]
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: proxcloud-metal-scheduler
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
      - apiGroups: [""]
        apiVersions: [v1]
        operations: [CREATE]
        resources: [pods/binding, bindings]
  validations:
    - expression: object.target.name != {{ $node | quote }} || request.userInfo.username == 'system:kube-scheduler'
      message: Only the default scheduler binds pods to the physical worker.
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: proxcloud-metal-scheduler
spec:
  policyName: proxcloud-metal-scheduler
  validationActions: [Deny]
{{- end }}
