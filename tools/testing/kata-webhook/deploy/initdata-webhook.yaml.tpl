# Copyright (c) NVIDIA Corporation
#
# SPDX-License-Identifier: Apache-2.0

apiVersion: v1
kind: Namespace
metadata:
  name: kata-initdata-webhook
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: kata-initdata-webhook
  namespace: kata-initdata-webhook
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: kata-initdata-webhook
  namespace: kata-initdata-webhook
rules:
  - apiGroups:
      - ""
    resources:
      - configmaps
    resourceNames:
      - kata-initdata-webhook-agent-policy
      - kata-initdata-webhook-oci-settings
      - kata-initdata-webhook-cluster-settings
    verbs:
      - get
      - list
      - watch
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: kata-initdata-webhook
  namespace: kata-initdata-webhook
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: kata-initdata-webhook
subjects:
  - kind: ServiceAccount
    name: kata-initdata-webhook
    namespace: kata-initdata-webhook
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: kata-initdata-webhook
  namespace: kata-initdata-webhook
spec:
  replicas: 1
  selector:
    matchLabels:
      app: kata-initdata-webhook
  template:
    metadata:
      labels:
        app: kata-initdata-webhook
    spec:
      serviceAccountName: kata-initdata-webhook
      containers:
        - name: webhook
          image: ${WEBHOOK_IMAGE}
          imagePullPolicy: Never
          args:
            - -tls-cert-file=/etc/webhook/certs/cert.pem
            - -tls-key-file=/etc/webhook/certs/key.pem
            - -only-namespaces-regexp=^default$
            - -initdata-runtime-classes=${INITDATA_RUNTIME_CLASSES}
            - -agent-policy-mode=${AGENT_POLICY_MODE}
            - -agent-policy-configmap=kata-initdata-webhook-agent-policy
            - -oci-settings-configmap=kata-initdata-webhook-oci-settings
            - -cluster-settings-configmap=kata-initdata-webhook-cluster-settings
          ports:
            - name: https
              containerPort: 8080
          readinessProbe:
            tcpSocket:
              port: https
          securityContext:
            allowPrivilegeEscalation: false
            capabilities:
              drop:
                - ALL
            readOnlyRootFilesystem: true
            runAsNonRoot: true
            runAsUser: 1000
            seccompProfile:
              type: RuntimeDefault
          volumeMounts:
            - name: certs
              mountPath: /etc/webhook/certs
              readOnly: true
      volumes:
        - name: certs
          secret:
            secretName: pod-annotate-webhook-certs
---
apiVersion: v1
kind: Service
metadata:
  name: pod-annotate-webhook
  namespace: kata-initdata-webhook
spec:
  selector:
    app: kata-initdata-webhook
  ports:
    - port: 443
      targetPort: https
---
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingWebhookConfiguration
metadata:
  name: kata-initdata-webhook
webhooks:
  - name: initdata.kata-containers.io
    admissionReviewVersions:
      - v1
    sideEffects: None
    failurePolicy: Fail
    reinvocationPolicy: IfNeeded
    timeoutSeconds: 10
    namespaceSelector:
      matchLabels:
        kata-containers.io/initdata-webhook: enabled
    matchConditions:
      - name: initdata-runtime-class
        expression: >-
          has(object.spec.runtimeClassName) &&
          object.spec.runtimeClassName in ${INITDATA_RUNTIME_CLASSES_CEL}
    clientConfig:
      service:
        name: pod-annotate-webhook
        namespace: kata-initdata-webhook
        path: /mutate
      caBundle: ${CA_BUNDLE}
    rules:
      - operations:
          - CREATE
        apiGroups:
          - ""
        apiVersions:
          - v1
        resources:
          - pods
