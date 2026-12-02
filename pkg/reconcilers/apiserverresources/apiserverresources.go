package apiserverresources

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"maps"
	"net"
	"net/url"
	"path"
	stdslices "slices"
	"strconv"
	"strings"
	"time"

	ciliumclient "github.com/cilium/cilium/pkg/k8s/client/clientset/versioned"
	slices "github.com/samber/lo"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/api/v1alpha1"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/importcycle"
	operatorutil "github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/operator/util"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/operator/util/names"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/reconcilers"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/reconcilers/alias"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/reconcilers/monitoring"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/util/networkpolicy"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/util/tracing"
	"go.opentelemetry.io/otel/trace"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	apiserverv1 "k8s.io/apiserver/pkg/apis/apiserver/v1"
	"k8s.io/apiserver/pkg/apis/apiserver/v1beta1"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"
	kubenames "k8s.io/kubernetes/cmd/kube-controller-manager/names"
	kubeadmv1beta4 "k8s.io/kubernetes/cmd/kubeadm/app/apis/kubeadm/v1beta4"
	konstants "k8s.io/kubernetes/cmd/kubeadm/app/constants"
	"k8s.io/kubernetes/pkg/controller/certificates/rootcacertpublisher"
	"k8s.io/utils/ptr"

	capiv2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	capisecretutil "sigs.k8s.io/cluster-api/util/secret"
)

const caBundleCertName = "bundle.crt"

const kubeconfigFlag = "kubeconfig"

const shutdownDelayDurationFlag = "shutdown-delay-duration"

const (
	serviceAccountIssuerFlag  = "service-account-issuer"
	serviceAccountJWKSURIFlag = "service-account-jwks-uri"
	apiAudiencesFlag          = "api-audiences"
)

// legacyServiceAccountIssuer was the only issuer before the external url became the default. It is kept as the last
// issuer so tokens issued back then keep validating.
// TODO: remove it once all tokens signed with it have expired or were rotated.
const legacyServiceAccountIssuer = "https://kubernetes.default.svc"

// kube-apiserver closes its listener within milliseconds of SIGTERM, but the endpoint slices, the load balancer and
// the gateway need a bit more than a second to stop routing to the pod. Without a delay every rollout fails the
// requests that are routed to a pod that no longer listens. During the delay the apiserver keeps serving (and fails
// /readyz).
const defaultShutdownDelayDuration = 10 * time.Second

var (
	errWebhookSecretIsMissingKey     = errors.New("webhook authentication secret is missing key")
	errRootCAConfigMapMissingCertKey = errors.New(
		"management cluster root CA ConfigMap is missing " + konstants.CACertName + " key",
	)
	//go:embed nginx.conf.tpl
	nginxConfigTpl      string
	nginxConfigTemplate = template.Must(template.New("nginxConfigTemplate").Parse(nginxConfigTpl))
)

type ApiServerResourcesReconciler interface {
	ReconcileApiServerService(
		ctx context.Context,
		hostedControlPlane *v1alpha1.HostedControlPlane,
		cluster *capiv2.Cluster,
	) (string, error)
	ReconcileApiServerDeployments(
		ctx context.Context,
		hostedControlPlane *v1alpha1.HostedControlPlane,
		cluster *capiv2.Cluster,
	) (string, error)
}

func NewApiServerResourcesReconciler(
	managementClusterClient *alias.ManagementClusterClient,
	ciliumClient ciliumclient.Interface,
	worldComponent string,
	serviceCIDR net.IPNet,
	podCIDR net.IPNet,
	apiServerComponentLabel string,
	apiServerServicePort int32,
	apiServerServiceLegacyPortName string,
	etcdComponentLabel string,
	etcdServerPort int32,
	konnectivityNamespace string,
	konnectivityServiceAccount string,
	konnectivityServicePort int32,
	konnectivityClientKubeconfigName string,
	konnectivityServerAudience string,
	managementClusterOIDC bool,
) ApiServerResourcesReconciler {
	return &apiServerResourcesReconciler{
		ManagementResourceReconciler: reconcilers.ManagementResourceReconciler{
			ManagementClusterClient: managementClusterClient,
			CiliumClient:            ciliumClient,
			WorldComponent:          worldComponent,
			Tracer:                  tracing.GetTracer("apiServerResources"),
		},
		worldComponent:                      worldComponent,
		serviceCIDR:                         serviceCIDR,
		podCIDR:                             podCIDR,
		apiServerServicePort:                apiServerServicePort,
		apiServerServiceLegacyPortName:      apiServerServiceLegacyPortName,
		etcdComponentLabel:                  etcdComponentLabel,
		etcdServerPort:                      etcdServerPort,
		konnectivityNamespace:               konnectivityNamespace,
		konnectivityServiceAccount:          konnectivityServiceAccount,
		konnectivityServicePort:             konnectivityServicePort,
		konnectivityClientKubeconfigName:    konnectivityClientKubeconfigName,
		konnectivityServerAudience:          konnectivityServerAudience,
		managementClusterOIDC:               managementClusterOIDC,
		egressSelectorConfigMountPath:       "/etc/kubernetes/egress/configurations",
		konnectivityUDSMountPath:            "/run/konnectivity",
		konnectivityUDSSocketName:           "konnectivity-agent.sock",
		egressSelectorConfigurationFileName: "egress-selector-configuration.yaml",
		nginxConfigFileName:                 "nginx.conf",
		nginxPort:                           8090,
		auditPolicyFileName:                 "audit-policy.yaml",
		auditWebhookConfigFileName:          "webhook-target.conf",
		authenticationConfigMountPath:       "/etc/kubernetes/authentication",
		authenticationConfigFileName:        "config.yaml",
		componentAPIServer:                  apiServerComponentLabel,
		componentControllerManager:          "controller-manager",
		componentScheduler:                  "scheduler",
		apiContainerPortName:                intstr.FromString(monitoring.APIServerPortName),
		apiContainerPort:                    konstants.KubeAPIServerPort,
		konnectivityContainerPortName:       intstr.FromString("konnectivity"),
		konnectivityKubeconfigFileName:      "konnectivity-server.conf",
	}
}

type apiServerResourcesReconciler struct {
	reconcilers.ManagementResourceReconciler
	worldComponent                      string
	serviceCIDR                         net.IPNet
	podCIDR                             net.IPNet
	apiServerServicePort                int32
	apiServerServiceLegacyPortName      string
	etcdComponentLabel                  string
	etcdServerPort                      int32
	konnectivityNamespace               string
	konnectivityServiceAccount          string
	konnectivityServicePort             int32
	konnectivityClientKubeconfigName    string
	konnectivityServerAudience          string
	managementClusterOIDC               bool
	konnectivityUDSMountPath            string
	konnectivityUDSSocketName           string
	egressSelectorConfigMountPath       string
	egressSelectorConfigurationFileName string
	nginxConfigFileName                 string
	nginxPort                           int32
	auditPolicyFileName                 string
	auditWebhookConfigFileName          string
	componentAPIServer                  string
	componentControllerManager          string
	componentScheduler                  string
	apiContainerPortName                intstr.IntOrString
	apiContainerPort                    int32
	konnectivityContainerPortName       intstr.IntOrString
	konnectivityKubeconfigFileName      string
	authenticationConfigMountPath       string
	authenticationConfigFileName        string
}

var _ ApiServerResourcesReconciler = &apiServerResourcesReconciler{}

func (arr *apiServerResourcesReconciler) ReconcileApiServerDeployments(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	cluster *capiv2.Cluster,
) (string, error) {
	return tracing.WithSpan(ctx, arr.Tracer, "ReconcileApiServerDeployments",
		func(ctx context.Context, span trace.Span) (string, error) {
			if err := arr.reconcileKonnectivityConfig(ctx, hostedControlPlane, cluster); err != nil {
				return "", fmt.Errorf("failed to reconcile konnectivity config: %w", err)
			}
			if err := arr.reconcileAuditConfig(ctx, hostedControlPlane, cluster); err != nil {
				return "", fmt.Errorf("failed to reconcile audit config: %w", err)
			}
			if err := arr.reconcileAuthenticationConfig(ctx, hostedControlPlane, cluster); err != nil {
				return "", fmt.Errorf("failed to reconcile authentication config: %w", err)
			}
			if ready, err := arr.reconcileAPIServerDeployment(ctx, hostedControlPlane, cluster); err != nil {
				return "", fmt.Errorf("failed to reconcile API server deployment: %w", err)
			} else if !ready {
				return "Api Server Deployment not ready", nil
			}

			var notReadyReasons []string
			if ready, err := arr.reconcileControllerManagerDeployment(ctx, hostedControlPlane, cluster); err != nil {
				return "", fmt.Errorf("failed to reconcile controller manager deployment: %w", err)
			} else if !ready {
				notReadyReasons = append(notReadyReasons, "Controller Manager Deployment not ready")
			}

			if ready, err := arr.reconcileSchedulerDeployment(ctx, hostedControlPlane, cluster); err != nil {
				return "", fmt.Errorf("failed to reconcile scheduler deployment: %w", err)
			} else if !ready {
				notReadyReasons = append(notReadyReasons, "Scheduler Deployment not ready")
			}

			if len(notReadyReasons) > 0 {
				return strings.Join(notReadyReasons, ","), nil
			}

			hostedControlPlane.Status.Version = hostedControlPlane.Spec.Version

			return "", nil
		},
	)
}

func (arr *apiServerResourcesReconciler) reconcileKonnectivityConfig(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	cluster *capiv2.Cluster,
) error {
	return tracing.WithSpan1(ctx, arr.Tracer, "ReconcileKonnectivityConfig",
		func(ctx context.Context, span trace.Span) error {
			egressSelectorConfig := &v1beta1.EgressSelectorConfiguration{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "apiserver.k8s.io/v1beta1",
					Kind:       "EgressSelectorConfiguration",
				},
				EgressSelections: []v1beta1.EgressSelection{
					{
						Name: "cluster",
						Connection: v1beta1.Connection{
							ProxyProtocol: v1beta1.ProtocolGRPC,
							Transport: &v1beta1.Transport{
								UDS: &v1beta1.UDSTransport{
									UDSName: path.Join(
										arr.konnectivityUDSMountPath,
										arr.konnectivityUDSSocketName,
									),
								},
							},
						},
					},
				},
			}

			egressYaml, err := operatorutil.ToYaml(egressSelectorConfig)
			if err != nil {
				return fmt.Errorf("failed to marshal egress selector configuration: %w", err)
			}

			return arr.ReconcileConfigmap(
				ctx,
				hostedControlPlane,
				cluster,
				"konnectivity",
				hostedControlPlane.Namespace,
				names.GetKonnectivityConfigMapName(cluster),
				map[string]string{
					arr.egressSelectorConfigurationFileName: egressYaml,
				},
			)
		},
	)
}

func (arr *apiServerResourcesReconciler) reconcileAuditConfig(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	cluster *capiv2.Cluster,
) error {
	return tracing.WithSpan1(ctx, arr.Tracer, "ReconcileAuditWebhookConfig",
		func(ctx context.Context, span trace.Span) error {
			deleteConfig := false
			data := make(map[string]string)

			//nolint:nestif // not really complex, splitting it up would make it harder to understand
			if auditConfig := hostedControlPlane.Spec.Deployment.APIServer.Audit; auditConfig != nil {
				if auditConfig.Webhook != nil {
					if webhookKubeconfigString, nginxConfigString, err := arr.generateWebhookConfigs(
						ctx,
						hostedControlPlane,
					); err != nil {
						return err
					} else {
						data[arr.auditWebhookConfigFileName] = webhookKubeconfigString
						if nginxConfigString != "" {
							data[arr.nginxConfigFileName] = nginxConfigString
						}
					}
				}

				if policyYaml, err := operatorutil.PolicyToYaml(auditConfig.Policy); err != nil {
					return fmt.Errorf("failed to marshal audit policy: %w", err)
				} else {
					data[arr.auditPolicyFileName] = policyYaml
				}
			} else {
				deleteConfig = true
			}

			return arr.ReconcileSecret(
				ctx,
				operatorutil.GetOwnerReferenceApplyConfiguration(hostedControlPlane),
				names.GetControlPlaneLabels(cluster, "audit"),
				hostedControlPlane.Namespace,
				names.GetAuditWebhookSecretName(cluster),
				deleteConfig,
				slices.MapValues(data, func(value string, _ string) []byte {
					return []byte(value)
				}),
				corev1.SecretTypeOpaque,
			)
		})
}

// getManagementClusterOIDCProvider returns the JWT authenticator that trusts service account tokens issued by the
// management cluster. The hosted API server fetches the issuer's discovery document and JWKS from the management
// cluster API server without credentials, so the management cluster has to allow anonymous access to them.
func (arr *apiServerResourcesReconciler) getManagementClusterOIDCProvider(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	cluster *capiv2.Cluster,
) (v1alpha1.OIDCProvider, error) {
	managementKubeRootCAConfigMap, err := arr.ManagementClusterClient.CoreV1().
		ConfigMaps(hostedControlPlane.Namespace).
		Get(ctx, rootcacertpublisher.RootCACertConfigMapName, metav1.GetOptions{})
	if err != nil {
		return v1alpha1.OIDCProvider{}, fmt.Errorf("failed to get management cluster root CA configMap: %w", err)
	}
	managementKubeRootCA, ok := managementKubeRootCAConfigMap.Data[konstants.CACertName]
	if !ok {
		return v1alpha1.OIDCProvider{}, errRootCAConfigMapMissingCertKey
	}

	return v1alpha1.OIDCProvider{
		CertificateAuthority: managementKubeRootCA,
		ClaimMappings: v1alpha1.OIDCClaimMappings{
			Username: "\"management-cluster:\" + claims.sub",
			Groups:   "",
		},
		Audiences: []string{
			importcycle.LocalClusterOIDCEndpoint,
			fmt.Sprintf("workload-cluster:%s/%s", cluster.Namespace, cluster.Name),
		},
	}, nil
}

func (arr *apiServerResourcesReconciler) reconcileAuthenticationConfig(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	cluster *capiv2.Cluster,
) error {
	return tracing.WithSpan1(ctx, arr.Tracer, "ReconcileAuthenticationConfig",
		func(ctx context.Context, _ trace.Span) error {
			providers := make(map[string]v1alpha1.OIDCProvider)
			maps.Copy(providers, hostedControlPlane.Spec.OIDCProviders)

			if arr.managementClusterOIDC {
				managementClusterProvider, err := arr.getManagementClusterOIDCProvider(ctx, hostedControlPlane, cluster)
				if err != nil {
					return err
				}
				providers[importcycle.LocalClusterOIDCEndpoint] = managementClusterProvider
			}

			minorVersion, err := operatorutil.GetMinorVersion(hostedControlPlane)
			if err != nil {
				return fmt.Errorf("failed to get minor version: %w", err)
			}

			authConfig := &apiserverv1.AuthenticationConfiguration{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "apiserver.config.k8s.io/" + slices.Ternary(minorVersion < 35, "v1beta1", "v1"),
					Kind:       "AuthenticationConfiguration",
				},
				JWT: slices.MapToSlice(
					providers,
					func(issuerURL string, provider v1alpha1.OIDCProvider) apiserverv1.JWTAuthenticator {
						claimMappings := apiserverv1.ClaimMappings{
							Username: apiserverv1.PrefixedClaimOrExpression{
								Expression: provider.ClaimMappings.Username,
							},
						}
						if provider.ClaimMappings.Groups != "" {
							claimMappings.Groups = apiserverv1.PrefixedClaimOrExpression{
								Expression: provider.ClaimMappings.Groups,
							}
						}
						issuer := apiserverv1.Issuer{
							URL:                  issuerURL,
							CertificateAuthority: provider.CertificateAuthority,
							Audiences:            provider.Audiences,
						}
						if len(issuer.Audiences) > 1 {
							issuer.AudienceMatchPolicy = apiserverv1.AudienceMatchPolicyMatchAny
						}
						return apiserverv1.JWTAuthenticator{
							Issuer: issuer,
							ClaimValidationRules: slices.Map(provider.ClaimValidationRules,
								func(r v1alpha1.OIDCClaimValidationRule, _ int) apiserverv1.ClaimValidationRule {
									return apiserverv1.ClaimValidationRule{
										Expression: r.Expression,
										Message:    r.Message,
									}
								}),
							ClaimMappings: claimMappings,
						}
					},
				),
			}
			stdslices.SortFunc(authConfig.JWT, func(left, right apiserverv1.JWTAuthenticator) int {
				return strings.Compare(left.Issuer.URL, right.Issuer.URL)
			})

			configYAML, err := operatorutil.ToYaml(authConfig)
			if err != nil {
				return fmt.Errorf("failed to marshal authentication configuration: %w", err)
			}

			return arr.ReconcileConfigmap(
				ctx,
				hostedControlPlane,
				cluster,
				"authentication",
				hostedControlPlane.Namespace,
				names.GetAuthenticationConfigMapName(cluster),
				map[string]string{
					arr.authenticationConfigFileName: configYAML,
				},
			)
		},
	)
}

func (arr *apiServerResourcesReconciler) createAuthenticationConfigVolume(
	cluster *capiv2.Cluster,
) *corev1ac.VolumeApplyConfiguration {
	return corev1ac.Volume().
		WithName("authentication-config").
		WithConfigMap(corev1ac.ConfigMapVolumeSource().
			WithName(names.GetAuthenticationConfigMapName(cluster)),
		)
}

func (arr *apiServerResourcesReconciler) reconcileAPIServerDeployment(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	cluster *capiv2.Cluster,
) (bool, error) {
	return tracing.WithSpan(ctx, arr.Tracer, "ReconcileAPIServerDeployment",
		func(ctx context.Context, span trace.Span) (bool, error) {
			apiServerCertificatesVolume := arr.createAPIServerCertificatesVolume(cluster)
			egressSelectorConfigVolume := arr.createEgressSelectorConfigVolume(cluster)
			konnectivityUDSVolume := arr.createKonnectivityUDSVolume()
			konnectivityCertificatesVolume := arr.createKonnectivityCertificatesVolume(cluster)
			konnectivityKubeconfigVolume := arr.createKonnectivityKubeconfigVolume(cluster)
			authenticationConfigVolume := arr.createAuthenticationConfigVolume(cluster)
			var auditWebhookConfigVolume *corev1ac.VolumeApplyConfiguration
			var auditConfigVolume *corev1ac.VolumeApplyConfiguration
			var tmpVolume *corev1ac.VolumeApplyConfiguration

			konnectivityUDSMount := corev1ac.VolumeMount().
				WithName(*konnectivityUDSVolume.Name).
				WithMountPath(arr.konnectivityUDSMountPath)

			volumes := []*corev1ac.VolumeApplyConfiguration{
				apiServerCertificatesVolume,
				egressSelectorConfigVolume,
				konnectivityUDSVolume,
				konnectivityCertificatesVolume,
				konnectivityKubeconfigVolume,
				authenticationConfigVolume,
			}

			auditConfig := hostedControlPlane.Spec.Deployment.APIServer.Audit
			if auditConfig != nil {
				auditWebhookConfigVolume = arr.createAuditWebhookConfigVolume(cluster)
				auditConfigVolume = arr.createAuditConfigVolume(cluster)
				tmpVolume = corev1ac.Volume().
					WithName("tmp").
					WithEmptyDir(corev1ac.EmptyDirVolumeSource().WithMedium(corev1.StorageMediumMemory))
				volumes = append(volumes, auditWebhookConfigVolume, auditConfigVolume, tmpVolume)
			}

			additionalVolumes, additionalApiServerVolumeMounts := arr.extractAdditionalVolumesAndMounts(
				hostedControlPlane.Spec.Deployment.APIServer.Mounts,
			)

			volumes = append(volumes, additionalVolumes...)

			apiServerContainer := arr.createAPIServerContainer(
				ctx,
				hostedControlPlane,
				cluster,
				apiServerCertificatesVolume,
				egressSelectorConfigVolume,
				auditConfigVolume,
				authenticationConfigVolume,
				konnectivityUDSMount,
				additionalApiServerVolumeMounts,
			)
			konnectivityContainer, err := arr.createKonnectivityContainer(
				ctx,
				hostedControlPlane,
				konnectivityCertificatesVolume,
				konnectivityKubeconfigVolume,
				konnectivityUDSMount,
			)
			if err != nil {
				return false, fmt.Errorf("failed to create konnectivity container: %w", err)
			}

			var initContainers []slices.Tuple2[*corev1ac.ContainerApplyConfiguration, reconcilers.ContainerOptions]
			if auditConfig != nil && auditConfig.Webhook != nil && len(auditConfig.Webhook.Targets) > 1 {
				initContainers = append(
					initContainers,
					slices.T2(
						arr.createAuditWebhookSidecarContainer(ctx, auditConfig, auditWebhookConfigVolume, tmpVolume),
						reconcilers.ContainerOptions{},
					),
				)
			}

			egressPolicyTargets := map[int32][]networkpolicy.EgressNetworkPolicyTarget{
				arr.etcdServerPort: {
					networkpolicy.NewComponentNetworkPolicyTarget(cluster, arr.etcdComponentLabel),
				},
				443: {
					// for stuff like OIDC
					networkpolicy.NewWorldNetworkPolicyTarget(),
				},
				6443: {
					// for management OIDC
					networkpolicy.NewInClusterAPIServerNetworkPolicyTarget(),
				},
			}

			if auditConfig != nil && auditConfig.Webhook != nil {
				if err := arr.setAuditWebhookPorts(auditConfig, egressPolicyTargets); err != nil {
					return false, err
				}
			}

			if deployment, ready, err := arr.ReconcileDeployment(
				ctx,
				hostedControlPlane,
				cluster,
				hostedControlPlane.Spec.ReplicasOrDefault(),
				hostedControlPlane.Spec.Deployment.APIServer.PriorityClassName,
				arr.componentAPIServer,
				nil,
				egressPolicyTargets,
				arr.etcdComponentLabel,
				initContainers,
				[]slices.Tuple2[*corev1ac.ContainerApplyConfiguration, reconcilers.ContainerOptions]{
					slices.T2(apiServerContainer, reconcilers.ContainerOptions{
						Capabilities: []corev1.Capability{"NET_BIND_SERVICE"},
					}),
					slices.T2(konnectivityContainer, reconcilers.ContainerOptions{}),
				},
				volumes,
			); err != nil {
				return false, err
			} else if !ready {
				return false, nil
			} else {
				selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
				if err != nil {
					return false, fmt.Errorf("failed to convert label selector: %w", err)
				}
				hostedControlPlane.Status.Selector = selector.String()
				hostedControlPlane.Status.Replicas = hostedControlPlane.Spec.ReplicasOrDefault()
				hostedControlPlane.Status.ReadyReplicas = deployment.Status.ReadyReplicas
				hostedControlPlane.Status.AvailableReplicas = deployment.Status.AvailableReplicas
				hostedControlPlane.Status.UpToDateReplicas = deployment.Status.UpdatedReplicas
				return ready, nil
			}
		},
	)
}

func (arr *apiServerResourcesReconciler) extractAdditionalVolumesAndMounts(
	mounts map[string]v1alpha1.Mount,
) ([]*corev1ac.VolumeApplyConfiguration, []*corev1ac.VolumeMountApplyConfiguration) {
	entries := slices.MapEntries(mounts, func(
		name string, mount v1alpha1.Mount,
	) (*corev1ac.VolumeApplyConfiguration, *corev1ac.VolumeMountApplyConfiguration) {
		convertItems := func(items []corev1.KeyToPath) []*corev1ac.KeyToPathApplyConfiguration {
			return slices.Map(items, func(item corev1.KeyToPath, _ int) *corev1ac.KeyToPathApplyConfiguration {
				return corev1ac.KeyToPath().
					WithKey(item.Key).
					WithPath(item.Path)
			})
		}
		volume := corev1ac.Volume().
			WithName(name)
		if mount.Secret != nil {
			volume = volume.WithSecret(corev1ac.SecretVolumeSource().
				WithSecretName(mount.Secret.SecretName).
				WithOptional(false).
				WithItems(convertItems(mount.Secret.Items)...),
			)
		}
		if mount.ConfigMap != nil {
			volume = volume.WithConfigMap(corev1ac.ConfigMapVolumeSource().
				WithName(mount.ConfigMap.Name).
				WithOptional(false).
				WithItems(convertItems(mount.ConfigMap.Items)...),
			)
		}

		return volume, corev1ac.VolumeMount().
			WithName(name).
			WithMountPath(mount.Path).
			WithReadOnly(true)
	})
	return slices.Keys(entries), slices.Values(entries)
}

func (arr *apiServerResourcesReconciler) reconcileControllerManagerDeployment(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	cluster *capiv2.Cluster,
) (bool, error) {
	return tracing.WithSpan(ctx, arr.Tracer, "ReconcileControllerManagerDeployment",
		func(ctx context.Context, span trace.Span) (bool, error) {
			controllerManagerCertificatesVolume := arr.createControllerManagerCertificatesVolume(cluster)
			controllerManagerKubeconfigVolume := arr.createControllerManagerKubeconfigVolume(cluster)

			controllerManagerCertificatesVolumeMount := corev1ac.VolumeMount().
				WithName(*controllerManagerCertificatesVolume.Name).
				WithMountPath(kubeadmv1beta4.DefaultCertificatesDir).
				WithReadOnly(true)

			container := arr.createControllerManagerContainer(
				ctx,
				hostedControlPlane,
				cluster,
				controllerManagerCertificatesVolumeMount,
				controllerManagerKubeconfigVolume,
			)

			volumes := []*corev1ac.VolumeApplyConfiguration{
				controllerManagerCertificatesVolume,
				controllerManagerKubeconfigVolume,
			}

			_, ready, err := arr.ReconcileDeployment(
				ctx,
				hostedControlPlane,
				cluster,
				hostedControlPlane.Spec.Deployment.ControllerManager.ReplicaCount(1),
				hostedControlPlane.Spec.Deployment.ControllerManager.PriorityClassName,
				arr.componentControllerManager,
				map[int32][]networkpolicy.IngressNetworkPolicyTarget{},
				map[int32][]networkpolicy.EgressNetworkPolicyTarget{
					arr.apiContainerPort: {
						networkpolicy.NewComponentNetworkPolicyTarget(cluster, arr.componentAPIServer),
					},
				},
				arr.componentAPIServer,
				nil,
				[]slices.Tuple2[*corev1ac.ContainerApplyConfiguration, reconcilers.ContainerOptions]{
					slices.T2(container, reconcilers.ContainerOptions{}),
				},
				volumes,
			)
			return ready, err
		},
	)
}

func (arr *apiServerResourcesReconciler) reconcileSchedulerDeployment(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	cluster *capiv2.Cluster,
) (bool, error) {
	return tracing.WithSpan(ctx, arr.Tracer, "ReconcileSchedulerDeployment",
		func(ctx context.Context, span trace.Span) (bool, error) {
			schedulerKubeconfigVolume := arr.createSchedulerKubeconfigVolume(cluster)

			container := arr.createSchedulerContainer(
				ctx,
				hostedControlPlane,
				schedulerKubeconfigVolume,
			)

			volumes := []*corev1ac.VolumeApplyConfiguration{
				schedulerKubeconfigVolume,
			}

			_, ready, err := arr.ReconcileDeployment(
				ctx,
				hostedControlPlane,
				cluster,
				hostedControlPlane.Spec.Deployment.Scheduler.ReplicaCount(1),
				hostedControlPlane.Spec.Deployment.Scheduler.PriorityClassName,
				arr.componentScheduler,
				map[int32][]networkpolicy.IngressNetworkPolicyTarget{},
				map[int32][]networkpolicy.EgressNetworkPolicyTarget{
					arr.apiContainerPort: {
						networkpolicy.NewComponentNetworkPolicyTarget(cluster, arr.componentAPIServer),
					},
				},
				arr.componentAPIServer,
				nil,
				[]slices.Tuple2[*corev1ac.ContainerApplyConfiguration, reconcilers.ContainerOptions]{
					slices.T2(container, reconcilers.ContainerOptions{}),
				},
				volumes,
			)
			return ready, err
		},
	)
}

//+kubebuilder:rbac:groups=core,resources=services,verbs=create;update;patch

func (arr *apiServerResourcesReconciler) ReconcileApiServerService(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	cluster *capiv2.Cluster,
) (string, error) {
	return tracing.WithSpan(ctx, arr.Tracer, "ReconcileApiServerService",
		func(ctx context.Context, span trace.Span) (string, error) {
			apiPort := corev1ac.ServicePort().
				WithName("api").
				WithPort(arr.apiServerServicePort).
				WithTargetPort(arr.apiContainerPortName).
				WithProtocol(corev1.ProtocolTCP)
			legacyAPIPort := corev1ac.ServicePort().
				WithName(arr.apiServerServiceLegacyPortName).
				WithPort(6443).
				WithTargetPort(*apiPort.TargetPort).
				WithProtocol(*apiPort.Protocol)
			if _, ready, err := arr.ReconcileService(
				ctx,
				hostedControlPlane,
				cluster,
				hostedControlPlane.Namespace,
				names.GetKonnectivityServiceName(cluster),
				corev1.ServiceTypeClusterIP,
				true,
				arr.componentAPIServer,
				[]*corev1ac.ServicePortApplyConfiguration{
					corev1ac.ServicePort().
						WithName("konnectivity").
						WithPort(arr.konnectivityServicePort).
						WithTargetPort(arr.konnectivityContainerPortName).
						WithProtocol(corev1.ProtocolTCP),
				},
			); err != nil {
				return "", err
			} else if !ready {
				return "Konnectivity Service is not ready", nil
			}
			if service, ready, err := arr.ReconcileService(
				ctx,
				hostedControlPlane,
				cluster,
				hostedControlPlane.Namespace,
				names.GetServiceName(cluster),
				corev1.ServiceTypeLoadBalancer,
				false,
				arr.componentAPIServer,
				[]*corev1ac.ServicePortApplyConfiguration{
					apiPort,
					legacyAPIPort,
					corev1ac.ServicePort().
						WithName("konnectivity").
						WithPort(arr.konnectivityServicePort).
						WithTargetPort(arr.konnectivityContainerPortName).
						WithProtocol(corev1.ProtocolTCP),
				},
			); err != nil {
				return "", err
			} else if !ready {
				return "Api Server Service is waiting on its IP", nil
			} else {
				legacyIP, err := loadBalancerIP(service)
				if err != nil {
					return "", err
				}
				hostedControlPlane.Status.LegacyIP = legacyIP
			}

			return "", nil
		},
	)
}

func (arr *apiServerResourcesReconciler) createSchedulerKubeconfigVolume(
	cluster *capiv2.Cluster,
) *corev1ac.VolumeApplyConfiguration {
	return corev1ac.Volume().
		WithName("kube-scheduler-kubeconfig").
		WithSecret(corev1ac.SecretVolumeSource().
			WithSecretName(names.GetKubeconfigSecretName(cluster, konstants.KubeScheduler)).
			WithItems(
				corev1ac.KeyToPath().
					WithKey(capisecretutil.KubeconfigDataName).
					WithPath(konstants.SchedulerKubeConfigFileName),
			),
		)
}

func (arr *apiServerResourcesReconciler) createControllerManagerKubeconfigVolume(
	cluster *capiv2.Cluster,
) *corev1ac.VolumeApplyConfiguration {
	return corev1ac.Volume().
		WithName("kube-controller-manager-kubeconfig").
		WithSecret(corev1ac.SecretVolumeSource().
			WithSecretName(names.GetKubeconfigSecretName(cluster, konstants.KubeControllerManager)).
			WithItems(
				corev1ac.KeyToPath().
					WithKey(capisecretutil.KubeconfigDataName).
					WithPath(konstants.ControllerManagerKubeConfigFileName),
			),
		)
}

func (arr *apiServerResourcesReconciler) createKonnectivityKubeconfigVolume(
	cluster *capiv2.Cluster,
) *corev1ac.VolumeApplyConfiguration {
	return corev1ac.Volume().
		WithName("konnectivity-kubeconfig").
		WithSecret(corev1ac.SecretVolumeSource().
			WithSecretName(names.GetKubeconfigSecretName(cluster, arr.konnectivityClientKubeconfigName)).
			WithItems(
				corev1ac.KeyToPath().
					WithKey(capisecretutil.KubeconfigDataName).
					WithPath(arr.konnectivityKubeconfigFileName),
			),
		)
}

func (arr *apiServerResourcesReconciler) createKonnectivityUDSVolume() *corev1ac.VolumeApplyConfiguration {
	return corev1ac.Volume().
		WithName("konnectivity-uds").
		WithEmptyDir(corev1ac.EmptyDirVolumeSource().WithMedium(corev1.StorageMediumMemory))
}

func (arr *apiServerResourcesReconciler) createAuditWebhookConfigVolume(
	cluster *capiv2.Cluster,
) *corev1ac.VolumeApplyConfiguration {
	return corev1ac.Volume().
		WithName("audit-webhook-config").
		WithSecret(corev1ac.SecretVolumeSource().
			WithSecretName(names.GetAuditWebhookSecretName(cluster)).
			WithItems(corev1ac.KeyToPath().
				WithKey(arr.nginxConfigFileName).
				WithPath(arr.nginxConfigFileName),
			),
		)
}

func (arr *apiServerResourcesReconciler) createAuditConfigVolume(
	cluster *capiv2.Cluster,
) *corev1ac.VolumeApplyConfiguration {
	return corev1ac.Volume().
		WithName("audit-config").
		WithSecret(corev1ac.SecretVolumeSource().
			WithSecretName(names.GetAuditWebhookSecretName(cluster)).
			WithItems(corev1ac.KeyToPath().
				WithKey(arr.auditPolicyFileName).
				WithPath(arr.auditPolicyFileName),
				corev1ac.KeyToPath().
					WithKey(arr.auditWebhookConfigFileName).
					WithPath(arr.auditWebhookConfigFileName),
			),
		)
}

func (arr *apiServerResourcesReconciler) createEgressSelectorConfigVolume(
	cluster *capiv2.Cluster,
) *corev1ac.VolumeApplyConfiguration {
	return corev1ac.Volume().
		WithName("konnectivity-config").
		WithConfigMap(corev1ac.ConfigMapVolumeSource().
			WithName(names.GetKonnectivityConfigMapName(cluster)),
		)
}

func (arr *apiServerResourcesReconciler) createAPIServerCertificatesVolume(
	cluster *capiv2.Cluster,
) *corev1ac.VolumeApplyConfiguration {
	return corev1ac.Volume().
		WithName("api-server-certificates").
		WithProjected(corev1ac.ProjectedVolumeSource().
			WithSources(
				corev1ac.VolumeProjection().WithSecret(corev1ac.SecretProjection().
					WithName(names.GetCABundleSecretName(cluster)).
					WithItems(
						corev1ac.KeyToPath().
							WithKey(konstants.CACertName).
							WithPath(konstants.CACertName),
					),
				),
				corev1ac.VolumeProjection().WithSecret(corev1ac.SecretProjection().
					WithName(names.GetFrontProxyCABundleSecretName(cluster)).
					WithItems(
						corev1ac.KeyToPath().
							WithKey(konstants.CACertName).
							WithPath(konstants.FrontProxyCACertName),
					),
				),
				corev1ac.VolumeProjection().WithSecret(corev1ac.SecretProjection().
					WithName(names.GetFrontProxySecretName(cluster)).
					WithItems(
						corev1ac.KeyToPath().
							WithKey(corev1.TLSCertKey).
							WithPath(konstants.FrontProxyClientCertName),
						corev1ac.KeyToPath().
							WithKey(corev1.TLSPrivateKeyKey).
							WithPath(konstants.FrontProxyClientKeyName),
					),
				),
				corev1ac.VolumeProjection().WithSecret(corev1ac.SecretProjection().
					WithName(names.GetServiceAccountSecretName(cluster)).
					WithItems(
						corev1ac.KeyToPath().
							WithKey(corev1.TLSCertKey).
							WithPath(konstants.ServiceAccountPublicKeyName),
						corev1ac.KeyToPath().
							WithKey(corev1.TLSPrivateKeyKey).
							WithPath(konstants.ServiceAccountPrivateKeyName),
					),
				),
				corev1ac.VolumeProjection().WithSecret(corev1ac.SecretProjection().
					WithName(names.GetAPIServerSecretName(cluster)).
					WithItems(
						corev1ac.KeyToPath().
							WithKey(corev1.TLSCertKey).
							WithPath(konstants.APIServerCertName),
						corev1ac.KeyToPath().
							WithKey(corev1.TLSPrivateKeyKey).
							WithPath(konstants.APIServerKeyName),
					),
				),
				corev1ac.VolumeProjection().WithSecret(corev1ac.SecretProjection().
					WithName(names.GetAPIServerKubeletClientSecretName(cluster)).
					WithItems(
						corev1ac.KeyToPath().
							WithKey(corev1.TLSCertKey).
							WithPath(konstants.APIServerKubeletClientCertName),
						corev1ac.KeyToPath().
							WithKey(corev1.TLSPrivateKeyKey).
							WithPath(konstants.APIServerKubeletClientKeyName),
					),
				),
				corev1ac.VolumeProjection().WithSecret(corev1ac.SecretProjection().
					WithName(names.GetEtcdCABundleSecretName(cluster)).
					WithItems(
						corev1ac.KeyToPath().
							WithKey(konstants.CACertName).
							WithPath(konstants.EtcdCACertName),
					),
				),
				corev1ac.VolumeProjection().WithSecret(corev1ac.SecretProjection().
					WithName(names.GetEtcdAPIServerClientCertificateSecretName(cluster)).
					WithItems(
						corev1ac.KeyToPath().
							WithKey(corev1.TLSCertKey).
							WithPath(konstants.APIServerEtcdClientCertName),
						corev1ac.KeyToPath().
							WithKey(corev1.TLSPrivateKeyKey).
							WithPath(konstants.APIServerEtcdClientKeyName),
					),
				),
			),
		)
}

func (arr *apiServerResourcesReconciler) createKonnectivityCertificatesVolume(
	cluster *capiv2.Cluster,
) *corev1ac.VolumeApplyConfiguration {
	return corev1ac.Volume().
		WithName("konnectivity-certificates").
		WithSecret(corev1ac.SecretVolumeSource().
			WithSecretName(names.GetAPIServerSecretName(cluster)),
		)
}

func (arr *apiServerResourcesReconciler) createControllerManagerCertificatesVolume(
	cluster *capiv2.Cluster,
) *corev1ac.VolumeApplyConfiguration {
	return corev1ac.Volume().
		WithName("controller-manager-certificates").
		WithProjected(corev1ac.ProjectedVolumeSource().
			WithSources(
				corev1ac.VolumeProjection().WithSecret(corev1ac.SecretProjection().
					WithName(names.GetCABundleSecretName(cluster)).
					WithItems(
						corev1ac.KeyToPath().
							WithKey(konstants.CACertName).
							WithPath(caBundleCertName),
					),
				),
				corev1ac.VolumeProjection().WithSecret(corev1ac.SecretProjection().
					WithName(names.GetCASecretName(cluster)).
					WithItems(
						corev1ac.KeyToPath().
							WithKey(corev1.TLSCertKey).
							WithPath(konstants.CACertName),
						corev1ac.KeyToPath().
							WithKey(corev1.TLSPrivateKeyKey).
							WithPath(konstants.CAKeyName),
					),
				),
				corev1ac.VolumeProjection().WithSecret(corev1ac.SecretProjection().
					WithName(names.GetFrontProxyCABundleSecretName(cluster)).
					WithItems(
						corev1ac.KeyToPath().
							WithKey(konstants.CACertName).
							WithPath(konstants.FrontProxyCACertName),
					),
				),
				corev1ac.VolumeProjection().WithSecret(corev1ac.SecretProjection().
					WithName(names.GetServiceAccountSecretName(cluster)).
					WithItems(
						corev1ac.KeyToPath().
							WithKey(corev1.TLSPrivateKeyKey).
							WithPath(konstants.ServiceAccountPrivateKeyName),
					),
				),
			),
		)
}

func (arr *apiServerResourcesReconciler) buildAPIServerArgs(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	cluster *capiv2.Cluster,
	apiServerCertificatesVolumeMount *corev1ac.VolumeMountApplyConfiguration,
	egressSelectorConfigVolumeMount *corev1ac.VolumeMountApplyConfiguration,
	auditConfigVolumeMount *corev1ac.VolumeMountApplyConfiguration,
	authenticationConfigVolumeMount *corev1ac.VolumeMountApplyConfiguration,
	apiPort *corev1ac.ContainerPortApplyConfiguration,
) []string {
	certificatesDir := *apiServerCertificatesVolumeMount.MountPath
	egressSelectorConfigDir := *egressSelectorConfigVolumeMount.MountPath
	nodeAddressTypes := slices.Map([]corev1.NodeAddressType{
		corev1.NodeInternalIP,
		corev1.NodeInternalDNS,
		corev1.NodeHostName,
	},
		func(item corev1.NodeAddressType, _ int) string {
			return string(item)
		})

	externalURL := fmt.Sprintf("https://%s", cluster.Spec.ControlPlaneEndpoint.String())
	userArgs := hostedControlPlane.Spec.Deployment.APIServer.Args
	// the first issuer signs new tokens, the others only validate. User issuers go first, so new tokens get the
	// user's one while the external and the legacy issuer keep validating.
	serviceAccountIssuers := slices.Flatten([][]string{
		userArgs[serviceAccountIssuerFlag],
		{externalURL, legacyServiceAccountIssuer},
	})
	args := map[string]string{
		"authentication-config": path.Join(
			*authenticationConfigVolumeMount.MountPath, arr.authenticationConfigFileName,
		),
		"external-hostname":           cluster.Spec.ControlPlaneEndpoint.Host,
		"advertise-address":           hostedControlPlane.Status.LegacyIP,
		"allow-privileged":            strconv.FormatBool(true),
		"authorization-mode":          konstants.ModeNode + "," + konstants.ModeRBAC,
		"client-ca-file":              path.Join(certificatesDir, konstants.CACertName),
		"enable-bootstrap-token-auth": strconv.FormatBool(true),
		// all apiservers share one advertise address, so their lease reconciler would empty the kubernetes
		// endpoints on every graceful shutdown; the "kubernetes service" phase owns them instead
		"endpoint-reconciler-type": "none",
		"egress-selector-config-file": path.Join(
			egressSelectorConfigDir,
			arr.egressSelectorConfigurationFileName,
		),
		"kubelet-client-certificate":         path.Join(certificatesDir, konstants.APIServerKubeletClientCertName),
		"kubelet-client-key":                 path.Join(certificatesDir, konstants.APIServerKubeletClientKeyName),
		"kubelet-preferred-address-types":    strings.Join(nodeAddressTypes, ","),
		"proxy-client-cert-file":             path.Join(certificatesDir, konstants.FrontProxyClientCertName),
		"proxy-client-key-file":              path.Join(certificatesDir, konstants.FrontProxyClientKeyName),
		"requestheader-allowed-names":        konstants.FrontProxyClientCertCommonName,
		"requestheader-client-ca-file":       path.Join(certificatesDir, konstants.FrontProxyCACertName),
		"requestheader-extra-headers-prefix": "X-Remote-Extra-",
		"requestheader-group-headers":        "X-Remote-Group",
		"requestheader-username-headers":     "X-Remote-User",
		"secure-port":                        strconv.Itoa(int(*apiPort.ContainerPort)),
		"service-account-key-file":           path.Join(certificatesDir, konstants.ServiceAccountPublicKeyName),
		"service-account-signing-key-file":   path.Join(certificatesDir, konstants.ServiceAccountPrivateKeyName),
		"service-cluster-ip-range":           arr.serviceCIDR.String(),
		"tls-cert-file":                      path.Join(certificatesDir, konstants.APIServerCertName),
		"tls-private-key-file":               path.Join(certificatesDir, konstants.APIServerKeyName),
		"etcd-servers": fmt.Sprintf("https://%s",
			net.JoinHostPort(names.GetEtcdClientServiceDNSName(cluster), strconv.Itoa(int(arr.etcdServerPort))),
		),
		"etcd-cafile":   path.Join(certificatesDir, konstants.EtcdCACertName),
		"etcd-certfile": path.Join(certificatesDir, konstants.APIServerEtcdClientCertName),
		"etcd-keyfile":  path.Join(certificatesDir, konstants.APIServerEtcdClientKeyName),
	}

	if auditConfig := hostedControlPlane.Spec.Deployment.APIServer.Audit; auditConfig != nil &&
		auditConfigVolumeMount != nil {
		args["audit-policy-file"] = path.Join(
			*auditConfigVolumeMount.MountPath,
			arr.auditPolicyFileName,
		)
		mode := auditConfig.ModeOrDefault()
		if auditConfig.Webhook != nil {
			args["audit-webhook-mode"] = mode
			args["audit-webhook-config-file"] = path.Join(
				*auditConfigVolumeMount.MountPath,
				arr.auditWebhookConfigFileName,
			)
		} else {
			args["audit-log-mode"] = mode
			args["audit-log-path"] = "-"
		}
	}

	// only defaults: controller args win over user args, but these are tuning knobs users may need to change
	defaults := map[string]string{
		shutdownDelayDurationFlag: defaultShutdownDelayDuration.String(),
		serviceAccountJWKSURIFlag: externalURL + "/openid/v1/jwks",
		// the default audience is the first issuer, so old tokens would be rejected if only that one was accepted
		apiAudiencesFlag: strings.Join(serviceAccountIssuers, ","),
	}
	for flag, value := range defaults {
		if _, userSet := userArgs[flag]; !userSet {
			args[flag] = value
		}
	}

	return operatorutil.ArgsToSlice(
		ctx,
		userArgs,
		args,
		operatorutil.ArgOption{Repeated: map[string][]string{serviceAccountIssuerFlag: serviceAccountIssuers}},
	)
}

func (arr *apiServerResourcesReconciler) createKonnectivityContainer(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	konnectivityCertificatesVolume *corev1ac.VolumeApplyConfiguration,
	konnectivityKubeconfigVolume *corev1ac.VolumeApplyConfiguration,
	konnectivityUDSVolumeMount *corev1ac.VolumeMountApplyConfiguration,
) (*corev1ac.ContainerApplyConfiguration, error) {
	konnectivityPort := corev1ac.ContainerPort().
		WithName(arr.konnectivityContainerPortName.String()).
		WithContainerPort(8132).
		WithProtocol(corev1.ProtocolTCP)
	adminPort := corev1ac.ContainerPort().
		WithName("k-admin").
		WithContainerPort(8133).
		WithProtocol(corev1.ProtocolTCP)
	healthPort := corev1ac.ContainerPort().
		WithName("k-health").
		WithContainerPort(8134).
		WithProtocol(corev1.ProtocolTCP)

	konnectivityCertificatesVolumeMount := corev1ac.VolumeMount().
		WithName(*konnectivityCertificatesVolume.Name).
		WithMountPath(kubeadmv1beta4.DefaultCertificatesDir).
		WithReadOnly(true)
	konnectivityKubeconfigVolumeMount := corev1ac.VolumeMount().
		WithName(*konnectivityKubeconfigVolume.Name).
		WithMountPath(konstants.KubernetesDir).
		WithReadOnly(true)

	minorVersion, err := operatorutil.GetMinorVersion(hostedControlPlane)
	if err != nil {
		return nil, fmt.Errorf("failed to get minor version of hosted control plane: %w", err)
	}

	return corev1ac.Container().
		WithName("konnectivity-server").
		WithImage(operatorutil.ResolveKonnectivityImage(
			hostedControlPlane.Spec.Deployment.APIServer.Konnectivity.Image,
			"proxy-server",
			minorVersion,
		)).
		WithImagePullPolicy(hostedControlPlane.Spec.Deployment.APIServer.Konnectivity.ImagePullPolicyOrDefault()).
		WithArgs(arr.buildKonnectivityServerArgs(
			ctx,
			hostedControlPlane,
			konnectivityCertificatesVolumeMount,
			konnectivityKubeconfigVolumeMount,
			konnectivityUDSVolumeMount,
			konnectivityPort, adminPort, healthPort,
		)...).
		WithResources(operatorutil.ResourceRequirementsToResourcesApplyConfiguration(
			hostedControlPlane.Spec.Deployment.APIServer.Konnectivity.Resources,
		)).
		WithPorts(konnectivityPort, adminPort, healthPort).
		WithStartupProbe(operatorutil.CreateStartupProbe(healthPort, "/healthz", corev1.URISchemeHTTP)).
		WithReadinessProbe(operatorutil.CreateReadinessProbe(healthPort, "/healthz", corev1.URISchemeHTTP)).
		WithLivenessProbe(operatorutil.CreateLivenessProbe(healthPort, "/healthz", corev1.URISchemeHTTP)).
		WithVolumeMounts(
			konnectivityCertificatesVolumeMount,
			konnectivityKubeconfigVolumeMount,
			konnectivityUDSVolumeMount,
		), nil
}

func (arr *apiServerResourcesReconciler) createAuditWebhookSidecarContainer(
	ctx context.Context,
	auditConfig *v1alpha1.Audit,
	webhookConfigVolume *corev1ac.VolumeApplyConfiguration,
	tmpVolume *corev1ac.VolumeApplyConfiguration,
) *corev1ac.ContainerApplyConfiguration {
	webhookConfigVolumeMount := corev1ac.VolumeMount().
		WithName(*webhookConfigVolume.Name).
		WithSubPath(arr.nginxConfigFileName).
		WithMountPath(path.Join("/etc/nginx", arr.nginxConfigFileName))
	tmpVolumeMount := corev1ac.VolumeMount().
		WithName(*tmpVolume.Name).
		WithMountPath("/tmp")

	return corev1ac.Container().
		WithName("audit-webhook").
		WithImage(operatorutil.ResolveNginxImage(auditConfig.Webhook.Image)).
		WithImagePullPolicy(auditConfig.Webhook.ImagePullPolicyOrDefault()).
		WithCommand("nginx").
		WithArgs(operatorutil.ArgsToSlice(
			ctx,
			auditConfig.Webhook.Args,
			map[string]string{
				"g": "daemon off;",
				"c": *webhookConfigVolumeMount.MountPath,
			},
			operatorutil.ArgOption{Prefix: new("-"), Delimiter: new(" ")},
		)...).
		WithResources(operatorutil.ResourceRequirementsToResourcesApplyConfiguration(auditConfig.Webhook.Resources)).
		WithRestartPolicy(corev1.ContainerRestartPolicyAlways).
		WithVolumeMounts(webhookConfigVolumeMount, tmpVolumeMount)
}

func (arr *apiServerResourcesReconciler) buildKonnectivityServerArgs(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	konnectivityCertificatesVolumeMount *corev1ac.VolumeMountApplyConfiguration,
	konnectivityKubeconfigVolumeMount *corev1ac.VolumeMountApplyConfiguration,
	konnectivityUDSVolumeMount *corev1ac.VolumeMountApplyConfiguration,
	konnectivityPort *corev1ac.ContainerPortApplyConfiguration,
	adminPort *corev1ac.ContainerPortApplyConfiguration,
	healthPort *corev1ac.ContainerPortApplyConfiguration,
) []string {
	args := map[string]string{
		"agent-namespace":         arr.konnectivityNamespace,
		"agent-service-account":   arr.konnectivityServiceAccount,
		"authentication-audience": arr.konnectivityServerAudience,
		"cluster-cert":            path.Join(*konnectivityCertificatesVolumeMount.MountPath, corev1.TLSCertKey),
		"cluster-key":             path.Join(*konnectivityCertificatesVolumeMount.MountPath, corev1.TLSPrivateKeyKey),
		kubeconfigFlag: path.Join(
			*konnectivityKubeconfigVolumeMount.MountPath,
			arr.konnectivityKubeconfigFileName,
		),
		"enable-lease-controller": strconv.FormatBool(true),
		"admin-port":              strconv.Itoa(int(*adminPort.ContainerPort)),
		"agent-port":              strconv.Itoa(int(*konnectivityPort.ContainerPort)),
		"health-port":             strconv.Itoa(int(*healthPort.ContainerPort)),
		"server-port":             "0",
		"uds-name":                path.Join(*konnectivityUDSVolumeMount.MountPath, arr.konnectivityUDSSocketName),
		"mode":                    "grpc",
		// lets agents keep dialing until they reached every server even if their lease informer is stale
		"server-count": strconv.Itoa(int(hostedControlPlane.Spec.ReplicasOrDefault())),
		// A half-open tunnel (dropped without FIN/RST) keeps counting as a backend until the default 1h ping, and
		// requests routed to it hang until "dial timeout, backstop". Pinging makes the server drop it (after the
		// ping interval plus the fixed 20s ack timeout), so requests go to a live agent or fail fast.
		"keepalive-time": "10s",
	}

	return operatorutil.ArgsToSlice(
		ctx,
		hostedControlPlane.Spec.Deployment.APIServer.Konnectivity.Args,
		args,
	)
}

func (arr *apiServerResourcesReconciler) createAPIServerContainer(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	cluster *capiv2.Cluster,
	apiServerCertificatesVolume *corev1ac.VolumeApplyConfiguration,
	egressSelectorConfigVolume *corev1ac.VolumeApplyConfiguration,
	auditConfigVolume *corev1ac.VolumeApplyConfiguration,
	authenticationConfigVolume *corev1ac.VolumeApplyConfiguration,
	konnectivityUDSVolumeMount *corev1ac.VolumeMountApplyConfiguration,
	additionalVolumeMounts []*corev1ac.VolumeMountApplyConfiguration,
) *corev1ac.ContainerApplyConfiguration {
	apiPort := corev1ac.ContainerPort().
		WithName(arr.apiContainerPortName.String()).
		WithContainerPort(arr.apiContainerPort).
		WithProtocol(corev1.ProtocolTCP)

	apiServerCertificatesVolumeMount := corev1ac.VolumeMount().
		WithName(*apiServerCertificatesVolume.Name).
		WithMountPath(kubeadmv1beta4.DefaultCertificatesDir).
		WithReadOnly(true)
	egressSelectorConfigVolumeMount := corev1ac.VolumeMount().
		WithName(*egressSelectorConfigVolume.Name).
		WithMountPath(arr.egressSelectorConfigMountPath).
		WithReadOnly(true)
	authenticationConfigVolumeMount := corev1ac.VolumeMount().
		WithName(*authenticationConfigVolume.Name).
		WithMountPath(arr.authenticationConfigMountPath).
		WithReadOnly(true)

	volumeMounts := []*corev1ac.VolumeMountApplyConfiguration{
		apiServerCertificatesVolumeMount,
		egressSelectorConfigVolumeMount,
		konnectivityUDSVolumeMount,
		authenticationConfigVolumeMount,
	}

	var auditConfigVolumeMount *corev1ac.VolumeMountApplyConfiguration
	if auditConfigVolume != nil {
		auditConfigVolumeMount = corev1ac.VolumeMount().
			WithName(*auditConfigVolume.Name).
			WithMountPath("/etc/kubernetes/audit").
			WithReadOnly(true)
		volumeMounts = append(volumeMounts, auditConfigVolumeMount)
	}

	volumeMounts = append(volumeMounts, additionalVolumeMounts...)

	return corev1ac.Container().
		WithName(konstants.KubeAPIServer).
		WithImage(operatorutil.ResolveKubernetesComponentImage(
			hostedControlPlane.Spec.Deployment.APIServer.Image,
			"kube-apiserver",
			hostedControlPlane.Spec.Version,
		)).
		WithImagePullPolicy(hostedControlPlane.Spec.Deployment.APIServer.ImagePullPolicyOrDefault()).
		WithCommand("kube-apiserver").
		WithArgs(arr.buildAPIServerArgs(
			ctx, hostedControlPlane, cluster,
			apiServerCertificatesVolumeMount, egressSelectorConfigVolumeMount, auditConfigVolumeMount,
			authenticationConfigVolumeMount,
			apiPort,
		)...).
		WithResources(operatorutil.ResourceRequirementsToResourcesApplyConfiguration(
			hostedControlPlane.Spec.Deployment.APIServer.Resources,
		)).
		WithPorts(apiPort).
		WithStartupProbe(operatorutil.CreateStartupProbe(apiPort, "/readyz", corev1.URISchemeHTTPS)).
		WithReadinessProbe(operatorutil.CreateReadinessProbe(apiPort, "/readyz", corev1.URISchemeHTTPS)).
		WithLivenessProbe(operatorutil.CreateLivenessProbe(apiPort, "/livez", corev1.URISchemeHTTPS)).
		WithVolumeMounts(volumeMounts...)
}

func (arr *apiServerResourcesReconciler) createProbePort(
	port int32,
) *corev1ac.ContainerPortApplyConfiguration {
	containerPort := corev1ac.ContainerPort().
		WithName("probe-port"). // TODO: use konstants.probePort when available
		WithContainerPort(port).
		WithProtocol(corev1.ProtocolTCP)
	return containerPort
}

func (arr *apiServerResourcesReconciler) createSchedulerContainer(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	schedulerKubeconfigVolume *corev1ac.VolumeApplyConfiguration,
) *corev1ac.ContainerApplyConfiguration {
	schedulerKubeconfigVolumeMount := corev1ac.VolumeMount().
		WithName(*schedulerKubeconfigVolume.Name).
		WithMountPath(konstants.KubernetesDir)
	probePort := arr.createProbePort(konstants.KubeSchedulerPort)
	return corev1ac.Container().
		WithName(konstants.KubeScheduler).
		WithImage(operatorutil.ResolveKubernetesComponentImage(
			hostedControlPlane.Spec.Deployment.Scheduler.Image,
			"kube-scheduler",
			hostedControlPlane.Spec.Version,
		)).
		WithImagePullPolicy(hostedControlPlane.Spec.Deployment.Scheduler.ImagePullPolicyOrDefault()).
		WithCommand("kube-scheduler").
		WithArgs(arr.buildSchedulerArgs(ctx, hostedControlPlane, schedulerKubeconfigVolumeMount)...).
		WithPorts(probePort).
		WithResources(operatorutil.ResourceRequirementsToResourcesApplyConfiguration(
			hostedControlPlane.Spec.Deployment.Scheduler.Resources,
		)).
		WithStartupProbe(operatorutil.CreateStartupProbe(probePort, "/readyz", corev1.URISchemeHTTPS)).
		WithReadinessProbe(operatorutil.CreateReadinessProbe(probePort, "/readyz", corev1.URISchemeHTTPS)).
		WithLivenessProbe(operatorutil.CreateLivenessProbe(probePort, "/livez", corev1.URISchemeHTTPS)).
		WithVolumeMounts(schedulerKubeconfigVolumeMount)
}

func (arr *apiServerResourcesReconciler) createControllerManagerContainer(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	cluster *capiv2.Cluster,
	controllerManagerCertificatesVolumeMount *corev1ac.VolumeMountApplyConfiguration,
	controllerManagerKubeconfigVolume *corev1ac.VolumeApplyConfiguration,
) *corev1ac.ContainerApplyConfiguration {
	controllerManagerKubeconfigVolumeMount := corev1ac.VolumeMount().
		WithName(*controllerManagerKubeconfigVolume.Name).
		WithMountPath(konstants.KubernetesDir)
	probePort := arr.createProbePort(konstants.KubeControllerManagerPort)
	return corev1ac.Container().
		WithName(konstants.KubeControllerManager).
		WithImage(operatorutil.ResolveKubernetesComponentImage(
			hostedControlPlane.Spec.Deployment.ControllerManager.Image,
			"kube-controller-manager",
			hostedControlPlane.Spec.Version,
		)).
		WithImagePullPolicy(hostedControlPlane.Spec.Deployment.ControllerManager.ImagePullPolicyOrDefault()).
		WithCommand("kube-controller-manager").
		WithArgs(arr.buildControllerManagerArgs(
			ctx,
			hostedControlPlane,
			cluster,
			controllerManagerCertificatesVolumeMount,
			controllerManagerKubeconfigVolumeMount,
		)...).
		WithResources(operatorutil.ResourceRequirementsToResourcesApplyConfiguration(
			hostedControlPlane.Spec.Deployment.ControllerManager.Resources,
		)).
		WithPorts(probePort).
		WithStartupProbe(operatorutil.CreateStartupProbe(probePort, "/healthz", corev1.URISchemeHTTPS)).
		WithReadinessProbe(operatorutil.CreateReadinessProbe(probePort, "/healthz", corev1.URISchemeHTTPS)).
		WithLivenessProbe(operatorutil.CreateLivenessProbe(probePort, "/healthz", corev1.URISchemeHTTPS)).
		WithVolumeMounts(controllerManagerCertificatesVolumeMount, controllerManagerKubeconfigVolumeMount)
}

func (arr *apiServerResourcesReconciler) buildSchedulerArgs(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	schedulerKubeconfigVolumeMount *corev1ac.VolumeMountApplyConfiguration,
) []string {
	kubeconfigPath := path.Join(*schedulerKubeconfigVolumeMount.MountPath, konstants.SchedulerKubeConfigFileName)

	leaderElect := hostedControlPlane.Spec.Deployment.Scheduler.ReplicaCount(1) > 1
	args := map[string]string{
		"authentication-kubeconfig": kubeconfigPath,
		"authorization-kubeconfig":  kubeconfigPath,
		kubeconfigFlag:              kubeconfigPath,
		"bind-address":              "0.0.0.0",
		"leader-elect":              strconv.FormatBool(leaderElect),
	}

	return operatorutil.ArgsToSlice(
		ctx,
		hostedControlPlane.Spec.Deployment.Scheduler.Args,
		args,
	)
}

func (arr *apiServerResourcesReconciler) buildControllerManagerArgs(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	cluster *capiv2.Cluster,
	controllerManagerCertificatesVolumeMount *corev1ac.VolumeMountApplyConfiguration,
	controllerManagerKubeconfigVolumeMount *corev1ac.VolumeMountApplyConfiguration,
) []string {
	kubeconfigPath := path.Join(
		*controllerManagerKubeconfigVolumeMount.MountPath,
		konstants.ControllerManagerKubeConfigFileName,
	)

	// TODO: use map[string]any as soon as https://github.com/kubernetes-sigs/controller-tools/issues/636 is resolved
	certificatesDir := *controllerManagerCertificatesVolumeMount.MountPath
	enabledControllers := []string{"*", kubenames.BootstrapSignerController, kubenames.TokenCleanerController}
	leaderElect := hostedControlPlane.Spec.Deployment.ControllerManager.ReplicaCount(1) > 1
	args := map[string]string{
		"cluster-cidr":                     arr.podCIDR.String(),
		"authentication-kubeconfig":        kubeconfigPath,
		"authorization-kubeconfig":         kubeconfigPath,
		kubeconfigFlag:                     kubeconfigPath,
		"bind-address":                     "0.0.0.0",
		"leader-elect":                     strconv.FormatBool(leaderElect),
		"cluster-name":                     cluster.Name,
		"client-ca-file":                   path.Join(certificatesDir, konstants.CACertName),
		"cluster-signing-cert-file":        path.Join(certificatesDir, konstants.CACertName),
		"cluster-signing-key-file":         path.Join(certificatesDir, konstants.CAKeyName),
		"controllers":                      strings.Join(enabledControllers, ","),
		"requestheader-client-ca-file":     path.Join(certificatesDir, konstants.FrontProxyCACertName),
		"root-ca-file":                     path.Join(certificatesDir, caBundleCertName),
		"service-account-private-key-file": path.Join(certificatesDir, konstants.ServiceAccountPrivateKeyName),
		"use-service-account-credentials":  strconv.FormatBool(true),
	}

	return operatorutil.ArgsToSlice(
		ctx,
		hostedControlPlane.Spec.Deployment.ControllerManager.Args,
		args,
	)
}

func (arr *apiServerResourcesReconciler) setAuditWebhookPorts(
	auditConfig *v1alpha1.Audit,
	egressPolicyTargets map[int32][]networkpolicy.EgressNetworkPolicyTarget,
) error {
	hostPorts := slices.SliceToMap(auditConfig.Webhook.Targets,
		func(target v1alpha1.AuditWebhookTarget) (*slices.Tuple2[string, int32], error) {
			targetUrl, port, err := arr.convertAuditWebhookTarget(target)
			if err != nil {
				return nil, err
			}
			return new(slices.T2(targetUrl.Hostname(), port)), nil
		})
	if errs := slices.OmitByValues(hostPorts, []error{nil}); len(errs) > 0 {
		return fmt.Errorf("failed to parse audit webhook target servers: %w", errors.Join(slices.Values(errs)...))
	}
	for port := range hostPorts {
		host, port := port.Unpack()
		if _, exists := egressPolicyTargets[port]; !exists {
			egressPolicyTargets[port] = []networkpolicy.EgressNetworkPolicyTarget{
				networkpolicy.NewDNSNetworkPolicyTarget(host),
			}
		} else if !slices.ContainsBy(egressPolicyTargets[port],
			func(networkPolicyTarget networkpolicy.EgressNetworkPolicyTarget) bool {
				dnsNetworkPolicyTarget, ok := networkPolicyTarget.(*networkpolicy.DNSNetworkPolicyTarget)
				return ok && dnsNetworkPolicyTarget.Hostname == host
			}) {
			egressPolicyTargets[port] = append(egressPolicyTargets[port], networkpolicy.NewDNSNetworkPolicyTarget(host))
		}
	}
	return nil
}

func (arr *apiServerResourcesReconciler) convertAuditWebhookTarget(
	target v1alpha1.AuditWebhookTarget,
) (*url.URL, int32, error) {
	serverUrl, err := url.ParseRequestURI(target.Server)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to parse audit webhook target server %q: %w", target.Server, err)
	}
	var port int32
	portString := serverUrl.Port()
	if portString == "" {
		port = 443
	} else {
		_port, err := strconv.ParseInt(portString, 10, 32)
		if err != nil {
			return nil, 0, fmt.Errorf("failed to parse audit webhook target server port %q: %w", portString, err)
		}
		port = int32(_port)
	}
	return serverUrl, port, nil
}

func (arr *apiServerResourcesReconciler) generateWebhookConfigs(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
) (string, string, error) {
	auditConfig := hostedControlPlane.Spec.Deployment.APIServer.Audit
	targetCount := len(auditConfig.Webhook.Targets)
	targetConfigTargetName := "webhook"
	targetServer := auditConfig.Webhook.Targets[0].Server
	userName := "kube-apiserver"
	nginxConfig := ""

	if targetCount > 1 {
		if nginxConfigString, mirrorTargetServer, err := arr.generateNginxConfig(ctx, hostedControlPlane); err != nil {
			return "", "", err
		} else {
			targetServer = mirrorTargetServer
			nginxConfig = nginxConfigString
		}
	}

	targetConfig := api.Config{
		Clusters: map[string]*api.Cluster{
			targetConfigTargetName: {
				Server: targetServer,
			},
		},
		CurrentContext: targetConfigTargetName,
		Contexts: map[string]*api.Context{
			targetConfigTargetName: {
				Cluster:  targetConfigTargetName,
				AuthInfo: userName,
			},
		},
	}

	if targetCount == 1 && auditConfig.Webhook.Targets[0].Authentication != nil {
		token, err := arr.getAuditWebhookAuthenticationToken(
			ctx,
			*auditConfig.Webhook.Targets[0].Authentication,
			hostedControlPlane,
		)
		if err != nil {
			return "", "", fmt.Errorf("failed to get audit webhook authentication token: %w", err)
		}
		targetConfig.AuthInfos = map[string]*api.AuthInfo{
			userName: {
				Token: string(token),
			},
		}
	}

	kubeconfigBytes, err := clientcmd.Write(targetConfig)
	if err != nil {
		return "", "", fmt.Errorf("failed to marshal audit webhook kubeconfig: %w", err)
	}
	return string(kubeconfigBytes), nginxConfig, nil
}

func (arr *apiServerResourcesReconciler) generateNginxConfig(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
) (string, string, error) {
	auditConfig := hostedControlPlane.Spec.Deployment.APIServer.Audit

	type webhookTarget struct {
		Url   string
		Token string
	}

	targets := slices.Associate(auditConfig.Webhook.Targets,
		func(target v1alpha1.AuditWebhookTarget) (webhookTarget, error) {
			var token []byte
			if target.Authentication != nil {
				var err error
				token, err = arr.getAuditWebhookAuthenticationToken(ctx, *target.Authentication, hostedControlPlane)
				if err != nil {
					return webhookTarget{}, err
				}
			}
			return webhookTarget{
				Url:   target.Server,
				Token: string(token),
			}, nil
		})

	if errs := slices.OmitByValues(targets, []error{nil}); len(errs) > 0 {
		return "", "", fmt.Errorf(
			"failed to parse audit webhook target servers: %w",
			errors.Join(slices.Values(errs)...),
		)
	}

	webhookTargets := slices.Keys(targets)
	stdslices.SortFunc(webhookTargets, func(left, right webhookTarget) int {
		return strings.Compare(left.Url, right.Url)
	})
	nginxConfigTemplateData := map[string]any{
		"serverPort": arr.nginxPort,
		"targets":    webhookTargets,
	}

	var nginxConfig bytes.Buffer
	if err := nginxConfigTemplate.Execute(&nginxConfig, nginxConfigTemplateData); err != nil {
		return "", "", fmt.Errorf("failed to template nginx config: %w", err)
	}

	return nginxConfig.String(),
		fmt.Sprintf("http://%s", net.JoinHostPort("localhost", strconv.Itoa(int(arr.nginxPort)))),
		nil
}

func (arr *apiServerResourcesReconciler) getAuditWebhookAuthenticationToken(
	ctx context.Context,
	authentication v1alpha1.AuditWebhookAuthentication,
	hostedControlPlane *v1alpha1.HostedControlPlane,
) ([]byte, error) {
	secretNamespace := ptr.Deref(authentication.SecretNamespace, hostedControlPlane.Namespace)
	secretName := authentication.SecretName
	secret, err := arr.ManagementClusterClient.CoreV1().Secrets(secretNamespace).
		Get(ctx, secretName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf(
			"failed to get audit webhook target authentication secret %s/%s: %w",
			secretNamespace,
			secretName,
			err,
		)
	}
	tokenKey := authentication.TokenKeyOrDefault()
	token, ok := secret.Data[tokenKey]
	if !ok {
		return nil, fmt.Errorf(
			"failed to get audit webhook target authentication token key %s in secret %s/%s: %w",
			tokenKey,
			secretNamespace,
			secretName,
			errWebhookSecretIsMissingKey,
		)
	}
	return token, nil
}

func loadBalancerIP(service *corev1.Service) (string, error) {
	var ips, hostnames []string
	for _, ingress := range service.Status.LoadBalancer.Ingress {
		ips = append(ips, ingress.IP)
		hostnames = append(hostnames, ingress.Hostname)
	}

	addresses, err := operatorutil.ResolveAddresses(ips, hostnames)
	if err != nil {
		return "", fmt.Errorf("load balancer of service %s/%s: %w", service.Namespace, service.Name, err)
	}
	return addresses[0].String(), nil
}
