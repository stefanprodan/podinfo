package templates

import (
	"list"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	timoniv1 "timoni.sh/core/v1alpha1"
)

#Deployment: appsv1.#Deployment & {
	_config: #Config

	_cacheCA:   _config.caching.enabled && _config.caching.ca != _|_
	_cacheCert: _config.caching.enabled && _config.caching.cert != _|_
	_jwtKey:    _config.jwt.existingSecret != _|_

	// The names of the variables set in env, which replace the generated ones.
	_envNames: [if _config.env != _|_ for e in _config.env {e.name}]

	// The OpenTelemetry variables, except the ones set in env; the
	// Kubernetes resource attributes are set from the downward API.
	_otelEnv: *[] | [...corev1.#EnvVar]
	if _config.otel.enabled {
		let attributes = {
			let k8s = {
				"k8s.namespace.name":  _config.metadata.namespace
				"k8s.deployment.name": _config.metadata.name
				"k8s.container.name":  _config.metadata.name
				"k8s.pod.name":        "$(OTEL_RESOURCE_ATTRIBUTES_POD_NAME)"
				"k8s.pod.uid":         "$(OTEL_RESOURCE_ATTRIBUTES_POD_UID)"
				"k8s.node.name":       "$(OTEL_RESOURCE_ATTRIBUTES_NODE_NAME)"
				"service.namespace":   _config.metadata.namespace
			}
			for k, v in k8s if _config.otel.resourceAttributes[k] == _|_ {(k): v}
			if _config.otel.resourceAttributes != _|_ {_config.otel.resourceAttributes}
		}
		_otelEnv: [for e in [
			{
				name:  "OTEL_SERVICE_NAME"
				value: _config.otel.serviceName
			},
			{
				name:  "OTEL_EXPORTER_OTLP_ENDPOINT"
				value: _config.otel.endpoint
			},
			if _config.otel.protocol != _|_ {
				{
					name:  "OTEL_EXPORTER_OTLP_PROTOCOL"
					value: _config.otel.protocol
				}
			},
			if _config.otel.sampler != _|_ {
				{
					name:  "OTEL_TRACES_SAMPLER"
					value: _config.otel.sampler
				}
			},
			if _config.otel.samplerArg != _|_ {
				{
					name:  "OTEL_TRACES_SAMPLER_ARG"
					value: _config.otel.samplerArg
				}
			},
			{
				name: "OTEL_RESOURCE_ATTRIBUTES_POD_NAME"
				valueFrom: fieldRef: fieldPath: "metadata.name"
			},
			{
				name: "OTEL_RESOURCE_ATTRIBUTES_POD_UID"
				valueFrom: fieldRef: fieldPath: "metadata.uid"
			},
			{
				name: "OTEL_RESOURCE_ATTRIBUTES_NODE_NAME"
				valueFrom: fieldRef: fieldPath: "spec.nodeName"
			},
			{
				name:  "OTEL_RESOURCE_ATTRIBUTES"
				value: strings.Join([for k in list.SortStrings([for k, _ in attributes {k}]) {"\(k)=\(attributes[k])"}], ",")
			},
		] if !list.Contains(_envNames, e.name) {e}]
	}

	// The affinity rules generated from the affinity values;
	// the anti-affinity presets match the instance selector labels.
	_affinity: timoniv1.#Affinity & {
		#Values:      _config.affinity
		#MatchLabels: _config.selector.labels
	}

	apiVersion: "apps/v1"
	kind:       "Deployment"
	metadata:   _config.metadata
	if _config.deploymentLabels != _|_ {
		metadata: labels: _config.deploymentLabels
	}
	if _config.deploymentAnnotations != _|_ {
		metadata: annotations: _config.deploymentAnnotations
	}

	spec: appsv1.#DeploymentSpec & {
		// With the autoscaler enabled, the replica count belongs to it.
		if !_config.hpa.enabled {
			replicas: _config.replicas
		}
		if _config.revisionHistoryLimit != _|_ {
			revisionHistoryLimit: _config.revisionHistoryLimit
		}
		strategy: _config.strategy
		selector: matchLabels: _config.selector.labels
		template: {
			metadata: {
				labels: _config.selector.labels
				if _config.podLabels != _|_ {
					labels: _config.podLabels
				}

				// Without a ServiceMonitor, the metrics endpoint is
				// advertised to Prometheus through pod annotations.
				if !_config.serviceMonitor.enabled {
					annotations: {
						"prometheus.io/scrape": "true"
						"prometheus.io/port":   "9797"
					}
				}
				if _config.podAnnotations != _|_ {
					annotations: _config.podAnnotations
				}
			}
			spec: corev1.#PodSpec & {
				serviceAccountName:           _config.serviceAccount.name
				automountServiceAccountToken: _config.automountServiceAccountToken
				enableServiceLinks:           _config.enableServiceLinks
				if _config.priorityClassName != _|_ {
					priorityClassName: _config.priorityClassName
				}
				if _config.schedulerName != _|_ {
					schedulerName: _config.schedulerName
				}
				if _config.terminationGracePeriodSeconds != _|_ {
					terminationGracePeriodSeconds: _config.terminationGracePeriodSeconds
				}
				if _config.hostAliases != _|_ {
					hostAliases: _config.hostAliases
				}
				if _config.dnsConfig != _|_ {
					dnsConfig: _config.dnsConfig
				}
				if _config.dnsPolicy != _|_ {
					dnsPolicy: _config.dnsPolicy
				}
				if _config.imagePullSecrets != _|_ {
					imagePullSecrets: _config.imagePullSecrets
				}
				securityContext: _config.podSecurityContext
				nodeSelector:    _config.nodeSelector
				if _affinity.#Enabled {
					affinity: _affinity
				}
				if _config.tolerations != _|_ {
					tolerations: _config.tolerations
				}
				if _config.topologySpreadConstraints != _|_ {
					topologySpreadConstraints: _config.topologySpreadConstraints
				}
				if _config.initContainers != _|_ {
					initContainers: _config.initContainers
				}
				containers: [
					{
						name:            _config.metadata.name
						image:           _config.image.reference
						imagePullPolicy: _config.image.pullPolicy
						securityContext: _config.securityContext
						command: [
							"./podinfo",
							"--level=\(_config.logLevel)",
							"--port=9898",
							"--port-metrics=9797",
							"--grpc-port=9999",
							if _config.caching.enabled {
								"--cache-server=\(_config.caching.redisURL)"
							},
							if _config.caching.enabled && _config.caching.cluster {
								"--cache-cluster"
							},
							if _config.caching.enabled && _config.caching.sentinelPrimary != _|_ {
								"--cache-sentinel-primary=\(_config.caching.sentinelPrimary)"
							},
							if _cacheCA {
								"--cache-ca-file=/data/cache-ca/ca.crt"
							},
							if _cacheCert {
								"--cache-cert-path=/data/cache-cert"
							},
							if _jwtKey {
								"--jwt-key-file=/data/jwt/\(_config.jwt.key)"
							},
							if _config.jwt.issuer != _|_ {
								"--jwt-issuer=\(_config.jwt.issuer)"
							},
							if _config.jwt.maxTTL != _|_ {
								"--jwt-max-ttl=\(_config.jwt.maxTTL)"
							},
							if _config.jwt.jwksURL != _|_ {
								"--jwt-jwks-url=\(_config.jwt.jwksURL)"
							},
							if _config.jwt.audience != _|_ {
								"--jwt-audience=\(_config.jwt.audience)"
							},
							for a in _config.extraArgs {a},
						]
						env: [
							{
								name:  "PODINFO_UI_COLOR"
								value: _config.ui.color
							},
							if _config.ui.message != _|_ {
								{
									name:  "PODINFO_UI_MESSAGE"
									value: _config.ui.message
								}
							},
							if _config.ui.backend != _|_ {
								{
									name:  "PODINFO_BACKEND_URL"
									value: _config.ui.backend
								}
							},
							if _config.ui.grpcBackend != _|_ {
								{
									name:  "PODINFO_GRPC_BACKEND_URL"
									value: _config.ui.grpcBackend
								}
							},
							if !list.Contains(_envNames, "PODINFO_NODE_NAME") {
								{
									name: "PODINFO_NODE_NAME"
									valueFrom: fieldRef: fieldPath: "spec.nodeName"
								}
							},
							for e in _otelEnv {e},
							if _config.env != _|_ for e in _config.env {e},
						]
						if _config.envFrom != _|_ {
							envFrom: _config.envFrom
						}
						ports: [
							{
								name:          "http"
								containerPort: 9898
								protocol:      "TCP"
							},
							{
								name:          "http-metrics"
								containerPort: 9797
								protocol:      "TCP"
							},
							{
								name:          "grpc"
								containerPort: 9999
								protocol:      "TCP"
							},
						]
						livenessProbe:  _config.livenessProbe
						readinessProbe: _config.readinessProbe
						if _config.startupProbe != _|_ {
							startupProbe: _config.startupProbe
						}
						resources: _config.resources
						volumeMounts: [
							{
								name:      "data"
								mountPath: "/data"
							},
							if _cacheCA {
								{
									name:      "cache-ca"
									mountPath: "/data/cache-ca"
									readOnly:  true
								}
							},
							if _cacheCert {
								{
									name:      "cache-cert"
									mountPath: "/data/cache-cert"
									readOnly:  true
								}
							},
							if _jwtKey {
								{
									name:      "jwt"
									mountPath: "/data/jwt"
									readOnly:  true
								}
							},
							if _config.extraVolumeMounts != _|_ for m in _config.extraVolumeMounts {m},
						]
					},
					if _config.extraContainers != _|_ for c in _config.extraContainers {c},
				]
				volumes: [
					{
						name: "data"
						_config.dataVolume
					},
					if _cacheCA if _config.caching.ca.existingSecret != _|_ {
						{
							name: "cache-ca"
							secret: {
								secretName: _config.caching.ca.existingSecret.name
								items:      [{key: _config.caching.ca.key, path: "ca.crt"}]
							}
						}
					},
					if _cacheCA if _config.caching.ca.existingConfigMap != _|_ {
						{
							name: "cache-ca"
							configMap: {
								name:  _config.caching.ca.existingConfigMap.name
								items: [{key: _config.caching.ca.key, path: "ca.crt"}]
							}
						}
					},
					if _cacheCert {
						{
							name: "cache-cert"
							secret: secretName: _config.caching.cert.existingSecret.name
						}
					},
					if _jwtKey {
						{
							name: "jwt"
							secret: {
								secretName: _config.jwt.existingSecret.name
								items:      [{key: _config.jwt.key, path: _config.jwt.key}]
							}
						}
					},
					if _config.extraVolumes != _|_ for v in _config.extraVolumes {v},
				]
			}
		}
	}
}
