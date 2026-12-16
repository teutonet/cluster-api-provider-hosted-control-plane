/*
Copyright 2022 teuto.net Netzdienste GmbH.
*/

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	auditv1 "k8s.io/apiserver/pkg/apis/audit/v1"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/paused"
)

//+kubebuilder:object:root=true
//+kubebuilder:resource:path=hostedcontrolplanes,scope=Namespaced,categories=cluster-api,shortName=hcp
//+kubebuilder:subresource:status
//+kubebuilder:storageversion
//+kubebuilder:printcolumn:name="Initialized",type=boolean,JSONPath=`.status.initialization.controlPlaneInitialized`
//+kubebuilder:printcolumn:name="API Server Available",type=string,JSONPath=`.status.conditions[?(@.type == "Ready")].status`
//+kubebuilder:printcolumn:name="Replicas",type=integer,JSONPath=`.spec.replicas`
//+kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.readyReplicas`
//+kubebuilder:printcolumn:name="Updated",type=integer,JSONPath=`.status.upToDateReplicas`
//+kubebuilder:printcolumn:name="ETCD Size",type=string,JSONPath=`.status.etcdVolumeSize`
//+kubebuilder:printcolumn:name="Max ETCD Space Usage",type=string,JSONPath=`.status.etcdVolumeUsage`
//+kubebuilder:printcolumn:name="Paused",type=string,JSONPath=`.metadata.annotations['cluster\.x-k8s\.io/paused']`
//+kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.spec.version`
//+kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
//+kubebuilder:subresource:scale:specpath=.spec.replicas,statuspath=.status.replicas,selectorpath=.status.selector
//+kubebuilder:metadata:labels={"cluster.x-k8s.io/provider=control-plane-hosted-control-plane","cluster.x-k8s.io/v1beta2=v1alpha1"}

type HostedControlPlane struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   HostedControlPlaneSpec   `json:"spec,omitempty"`
	Status HostedControlPlaneStatus `json:"status,omitempty"`
}

var (
	_ conditions.Setter      = &HostedControlPlane{}
	_ paused.ConditionSetter = &HostedControlPlane{}
)

type HostedControlPlaneSpec struct {
	// The Kubernetes version of the cluster.
	//+kubebuilder:validation:Required
	//+kubebuilder:validation:MinLength=1
	//+kubebuilder:validation:MaxLength=256
	Version string `json:"version"`
	//+kubebuilder:default=2
	//+kubebuilder:validation:Minimum=1
	//+kubebuilder:validation:Optional
	Replicas *int32 `json:"replicas,omitempty"`

	HostedControlPlaneInlineSpec `json:",inline"`
}

type HostedControlPlaneInlineSpec struct {
	//+kubebuilder:validation:Optional
	Deployment HostedControlPlaneDeployment `json:"deployment,omitempty"`
	// Gateway overrides the operator's default Gateway. It must have a TLS passthrough listener with a wildcard
	// hostname. If unset, a ListenerSet is created on the operator's default Gateway instead.
	//+kubebuilder:validation:Optional
	Gateway *GatewayReference `json:"gateway,omitempty"`

	//+kubebuilder:validation:Optional
	KonnectivityClient ScalablePod `json:"konnectivityClient,omitempty"`
	//+kubebuilder:validation:Optional
	KubeProxy KubeProxyComponent `json:"kubeProxy,omitempty"`
	//+kubebuilder:validation:Optional
	CoreDNS ScalablePod `json:"coredns,omitempty"`
	//+kubebuilder:validation:Optional
	ETCD ETCDComponent `json:"etcd,omitempty"`
	// OIDCProviders configures structured JWT/OIDC authentication.
	// The key is the issuer URL. If non-empty, an AuthenticationConfiguration
	// is generated and passed to the API server via --authentication-config.
	//+kubebuilder:validation:Optional
	OIDCProviders map[string]OIDCProvider `json:"oidcProviders,omitempty"`
	//+kubebuilder:validation:Optional
	Certificates CertificatesSpec `json:"certificates,omitempty"`
	//+kubebuilder:validation:Optional
	Monitoring MonitoringSpec `json:"monitoring,omitempty"`
}

// MonitoringSpec configures how the components we run for the cluster are monitored.
type MonitoringSpec struct {
	// Prometheus configures the scraping of konnectivity (server, and agent in the workload cluster) and CoreDNS by a
	// Prometheus managed by the Prometheus Operator. Enabled by default if the Prometheus Operator CRDs are installed.
	// The metrics carry the labels `capi_cluster_name` and `capi_cluster_namespace`.
	// If the CRDs are missing or no Prometheus can be determined, the `MonitoringReady` condition says so,
	// nothing else is blocked.
	//+kubebuilder:validation:Optional
	Prometheus *PrometheusSpec `json:"prometheus,omitempty"`
}

// PrometheusSpec selects the Prometheus that scrapes the components. If monitorLabels is not set and there is exactly
// one Prometheus in the management cluster, the labels are derived from its monitor selectors.
type PrometheusSpec struct {
	// Disabled turns off the monitoring resources.
	//+kubebuilder:validation:Optional
	Disabled *bool `json:"disabled,omitempty"`
	// MonitorLabels are put on the PodMonitor and ScrapeConfigs, so the Prometheus selects them
	// (`podMonitorSelector`, `scrapeConfigSelector`). Required if there is not exactly one Prometheus.
	//+kubebuilder:validation:Optional
	MonitorLabels map[string]string `json:"monitorLabels,omitempty"`
}

func (p *PrometheusSpec) IsDisabled() bool {
	return p != nil && p.Disabled != nil && *p.Disabled
}

// CertificatesSpec configures the durations of CA certificates managed by cert-manager.
// Renewal always occurs at 50% of the configured duration.
// The root CA must have a duration greater than or equal to the intermediate CA.
type CertificatesSpec struct {
	// RootCACertificateDuration is the validity duration of the Kubernetes root CA certificate,
	// which signs all intermediate CA certificates (front-proxy, etcd).
	// Defaults to 48h (2 days).
	//+kubebuilder:validation:Optional
	RootCACertificateDuration *metav1.Duration `json:"rootCaCertificateDuration,omitempty"`
	// CACertificateDuration is the validity duration of intermediate CA certificates
	// (front-proxy CA, etcd CA). Must be less than or equal to RootCACertificateDuration.
	// Defaults to 48h (2 days).
	//+kubebuilder:validation:Optional
	CACertificateDuration *metav1.Duration `json:"caCertificateDuration,omitempty"`
}

type GatewayReference struct {
	//+kubebuilder:validation:Required
	Namespace string `json:"namespace"`
	//+kubebuilder:validation:Required
	Name string `json:"name"`
}

type HostedControlPlaneDeployment struct {
	//+kubebuilder:validation:Optional
	APIServer APIServerPod `json:"apiServer,omitempty"`
	//+kubebuilder:validation:Optional
	ControllerManager ScalablePod `json:"controllerManager,omitempty"`
	//+kubebuilder:validation:Optional
	Scheduler ScalablePod `json:"scheduler,omitempty"`
}

type Pod struct {
	Container `json:",inline"`
	//+kubebuilder:validation:Optional
	PriorityClassName string `json:"priorityClassName,omitempty"`
}

type ImageSpec struct {
	//+kubebuilder:validation:Optional
	Registry *string `json:"registry,omitempty"`
	//+kubebuilder:validation:Optional
	Repository *string `json:"repository,omitempty"`
	//+kubebuilder:validation:Optional
	Tag *string `json:"tag,omitempty"`
}

type Container struct {
	//+kubebuilder:validation:Optional
	Image *ImageSpec `json:"image,omitempty"`
	//+kubebuilder:validation:Optional
	ImagePullPolicy *corev1.PullPolicy `json:"imagePullPolicy,omitempty"`
	// Args are command line arguments, each value is a string or a list of strings, see ArgValue. The schema can't
	// express "string or list", so it is not validated here, a wrong type is rejected when the object is decoded.
	//+kubebuilder:validation:Optional
	//+kubebuilder:validation:Type=object
	//+kubebuilder:validation:Schemaless
	//+kubebuilder:pruning:PreserveUnknownFields
	Args map[string]ArgValue `json:"args,omitempty"`
	//+kubebuilder:validation:Optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
}

type ScalablePod struct {
	Pod `json:",inline"`
	//+kubebuilder:validation:Optional
	Replicas *int32 `json:"replicas,omitempty"`
}

type KubeProxyComponent struct {
	Pod `json:",inline"`
	//+kubebuilder:validation:Optional
	Disabled *bool `json:"disabled,omitempty"`
}

type ETCDComponent struct {
	Container `json:",inline"`
	//+kubebuilder:validation:Optional
	VolumeSize *resource.Quantity `json:"volumeSize,omitempty"`
	// AutoGrow will increase the volume size automatically when it is near full.
	//+kubebuilder:validation:Optional
	AutoGrow *bool `json:"autoGrow,omitempty"`
	//+kubebuilder:validation:Optional
	PriorityClassName string `json:"priorityClassName,omitempty"`
	//+kubebuilder:validation:Optional
	Backup *ETCDBackup `json:"backup,omitempty"`
}

// ETCDBackup configures periodic etcd snapshots uploaded to S3-compatible storage.
// Backup retention is not managed by the operator; configure lifecycle rules on the
// bucket itself (e.g. S3 Lifecycle Rules) to expire old snapshots automatically.
type ETCDBackup struct {
	// Schedule is a standard 5-field cron expression (minute hour day-of-month month day-of-week).
	// See https://en.wikipedia.org/wiki/Cron#Overview, no `*/5` syntax, no lists and no ranges,
	// only single values
	// Additionally, @daily is supported; it is spread across clusters around midnight
	// to avoid simultaneous backups.
	//+kubebuilder:validation:Required
	//+kubebuilder:validation:Pattern=`^(@daily|(\*|[0-9]|[1-5][0-9]) (\*|[0-9]|1[0-9]|2[0-3]) (\*|[1-9]|[1-2][0-9]|3[0-1]) (\*|[1-9]|1[0-2]) (\*|[0-6]))$`
	Schedule string `json:"schedule"`
	//+kubebuilder:validation:Required
	Secret ETCDBackupSecret `json:"secret"`
}

type ETCDBackupSecret struct {
	//+kubebuilder:validation:Required
	Name string `json:"name"`
	//+kubebuilder:validation:Optional
	Namespace *string `json:"namespace"`
	//+kubebuilder:validation:Optional
	AccessKeyIDKey *string `json:"accessKeyIDKey,omitempty"`
	//+kubebuilder:validation:Optional
	SecretAccessKeyKey *string `json:"secretAccessKeyKey,omitempty"`
	// HostKey is the key in the referenced Secret whose value contains the S3 endpoint host.
	// The Secret value must be a bare host name or host:port, for example
	// `s3.example.com` or `s3.example.com:9000`. Do not include a URL scheme
	// such as `http://` or `https://`, and do not include any path component.
	//+kubebuilder:validation:Optional
	HostKey *string `json:"hostKey,omitempty"`
	//+kubebuilder:validation:Optional
	RegionKey *string `json:"regionKey,omitempty"`
	// The bucket will be split by `/` and only the first part is the bucket,
	// the rest is a prefix for the file
	//+kubebuilder:validation:Optional
	BucketKey *string `json:"bucketKey,omitempty"`
}

type APIServerPod struct {
	Pod `json:",inline"`
	//+kubebuilder:validation:Optional
	Mounts map[string]Mount `json:"mounts,omitempty"`
	//+kubebuilder:validation:Optional
	Konnectivity Container `json:"konnectivity,omitempty"`
	//+kubebuilder:validation:Optional
	Audit *Audit `json:"audit,omitempty"`
}

type Audit struct {
	//+kubebuilder:validation:Required
	Policy auditv1.Policy `json:"policy"`
	//+kubebuilder:validation:Optional
	//+kubebuilder:validation:Enum=batch;blocking;blocking-strict
	Mode *string `json:"mode,omitempty"`
	//+kubebuilder:validation:Optional
	Webhook *AuditWebhook `json:"webhook,omitempty"`
}

type AuditWebhook struct {
	Container `json:",inline"`
	//+kubebuilder:validation:Required
	//+kubebuilder:validation:MinItems=1
	Targets []AuditWebhookTarget `json:"targets"`
}

type AuditWebhookTarget struct {
	//+kubebuilder:validation:Required
	Server string `json:"server"`
	//+kubebuilder:validation:Optional
	Authentication *AuditWebhookAuthentication `json:"authentication,omitempty"`
}

type AuditWebhookAuthentication struct {
	//+kubebuilder:validation:Required
	SecretName string `json:"secretName"`
	//+kubebuilder:validation:Optional
	// SecretNamespace. If not set, defaults to the namespace of the HostedControlPlane.
	SecretNamespace *string `json:"secretNamespace,omitempty"`
	//+kubebuilder:validation:Optional
	TokenKey *string `json:"tokenKey,omitempty"`
}

//+kubebuilder:validation:MinProperties=2
//+kubebuilder:validation:MaxProperties=2

type Mount struct {
	//+kubebuilder:validation:Required
	Path string `json:"path"`
	//+kubebuilder:validation:Optional
	ConfigMap *corev1.ConfigMapVolumeSource `json:"configMap,omitempty"`
	//+kubebuilder:validation:Optional
	Secret *corev1.SecretVolumeSource `json:"secret,omitempty"`
}

// OIDCProvider configures a single JWT/OIDC authenticator for structured authentication.
type OIDCProvider struct {
	// CertificateAuthority is a PEM-encoded CA bundle used to verify the OIDC
	// provider's TLS connection. If empty, the system verifier is used.
	//+kubebuilder:validation:Optional
	CertificateAuthority string `json:"certificateAuthority,omitempty"`

	// Audiences is the set of acceptable audiences the JWT must be issued to.
	// At least one entry must match the "aud" claim.
	//+kubebuilder:validation:Required
	//+kubebuilder:validation:MinItems=1
	Audiences []string `json:"audiences"`

	// ClaimValidationRules are CEL expressions evaluated against token claims.
	// All rules must return true for the token to be accepted.
	//+kubebuilder:validation:Optional
	ClaimValidationRules []OIDCClaimValidationRule `json:"claimValidationRules,omitempty"`

	// ClaimMappings maps token claims to Kubernetes user attributes.
	//+kubebuilder:validation:Required
	ClaimMappings OIDCClaimMappings `json:"claimMappings"`
}

// OIDCClaimValidationRule is a CEL expression that must evaluate to true for a token to be accepted.
type OIDCClaimValidationRule struct {
	// Expression is a CEL expression that must evaluate to true.
	//+kubebuilder:validation:Required
	Expression string `json:"expression"`
	// Message is the error message returned when Expression evaluates to false.
	//+kubebuilder:validation:Optional
	Message string `json:"message,omitempty"`
}

// OIDCClaimMappings maps token claims to Kubernetes user attributes.
type OIDCClaimMappings struct {
	// Username is a CEL expression producing the Kubernetes username.
	//+kubebuilder:validation:Required
	Username string `json:"username"`
	// Groups is a CEL expression producing the Kubernetes groups (string or []string).
	//+kubebuilder:validation:Optional
	Groups string `json:"groups,omitempty"`
}

type HostedControlPlaneStatus struct {
	//+kubebuilder:validation:Optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	//+kubebuilder:validation:Optional
	LegacyIP string `json:"legacyIP,omitempty"`
	//+kubebuilder:validation:Optional
	ETCDVolumeSize resource.Quantity `json:"etcdVolumeSize,omitempty"`
	//+kubebuilder:validation:Optional
	ETCDVolumeUsage resource.Quantity `json:"etcdVolumeUsage,omitempty"`
	//+kubebuilder:validation:Optional
	ETCDLastBackupTime metav1.Time `json:"etcdLastBackupTime,omitempty"`
	//+kubebuilder:validation:Optional
	ETCDNextBackupTime metav1.Time `json:"etcdNextBackupTime,omitempty"`
	//+kubebuilder:validation:Optional
	ETCDLastDefragTime metav1.Time `json:"etcdLastDefragTime,omitempty"`
	//+kubebuilder:validation:Optional
	ETCDLastAttemptedDefragTime metav1.Time `json:"etcdLastAttemptedDefragTime,omitempty"`

	// Required fields by CAPI
	// https://cluster-api.sigs.k8s.io/developer/providers/contracts/control-plane#controlplane-replicas

	//+kubebuilder:validation:Optional
	Selector string `json:"selector,omitempty"`
	//+kubebuilder:validation:Optional
	Replicas int32 `json:"replicas,omitempty"`
	//+kubebuilder:validation:Optional
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`
	//+kubebuilder:validation:Optional
	AvailableReplicas int32 `json:"availableReplicas,omitempty"`
	//+kubebuilder:validation:Optional
	UpToDateReplicas int32 `json:"upToDateReplicas,omitempty"`

	// CAPI Contract fields
	// https://cluster-api.sigs.k8s.io/developer/providers/contracts/control-plane

	//+kubebuilder:validation:Optional
	Initialization HostedControlPlaneInitializationStatus `json:"initialization,omitempty"`
	//+kubebuilder:validation:Optional
	Ready bool `json:"ready"`
	//+kubebuilder:validation:Optional
	Version string `json:"version,omitempty"`
	//+kubebuilder:validation:Optional
	ExternalManagedControlPlane *bool `json:"externalManagedControlPlane,omitempty"`
	//+kubebuilder:validation:Optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

type HostedControlPlaneInitializationStatus struct {
	//+kubebuilder:validation:Optional
	ControlPlaneInitialized *bool `json:"controlPlaneInitialized,omitempty"`
}

//+kubebuilder:object:root=true

type HostedControlPlaneList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []HostedControlPlane `json:"items"`
}

func (hcp *HostedControlPlane) GetConditions() []metav1.Condition {
	return hcp.Status.Conditions
}

func (hcp *HostedControlPlane) SetConditions(conditions []metav1.Condition) {
	hcp.Status.Conditions = conditions
}
