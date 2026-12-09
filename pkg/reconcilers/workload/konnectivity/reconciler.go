package konnectivity

import (
	"context"
	"fmt"
	"math"
	"net/netip"
	"path"
	"strconv"

	ciliumclient "github.com/cilium/cilium/pkg/k8s/client/clientset/versioned"
	"github.com/go-logr/logr"
	slices "github.com/samber/lo"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/api/v1alpha1"
	operatorutil "github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/operator/util"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/operator/util/names"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/reconcilers"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/reconcilers/alias"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/reconcilers/monitoring"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/util/networkpolicy"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/util/tracing"
	"go.opentelemetry.io/otel/trace"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	rbacv1ac "k8s.io/client-go/applyconfigurations/rbac/v1"
	serviceaccountAdmission "k8s.io/kubernetes/plugin/pkg/admission/serviceaccount"
	capiv2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"
	gwclient "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned"
)

type KonnectivityReconciler interface {
	ReconcileKonnectivity(
		ctx context.Context,
		hostedControlPlane *v1alpha1.HostedControlPlane,
		cluster *capiv2.Cluster,
	) (string, error)
}

func NewKonnectivityReconciler(
	managementClusterClient *alias.WorkloadClusterClient,
	ciliumClient ciliumclient.Interface,
	gatewayClient gwclient.Interface,
	gatewayConfig operatorutil.GatewayConfig,
	konnectivityNamespace string,
	konnectivityServiceAccount string,
	konnectivityServerAudience string,
	konnectivityServicePort int32,
	metricsScrapingEnabled bool,
) KonnectivityReconciler {
	return &konnectivityReconciler{ //nolint:gosec // service account names, not credentials
		WorkloadResourceReconciler: reconcilers.WorkloadResourceReconciler{
			WorkloadClusterClient: managementClusterClient,
			CiliumClient:          ciliumClient,
			Tracer:                tracing.GetTracer("konnectivity"),
		},
		gatewayClient:                       gatewayClient,
		gatewayConfig:                       gatewayConfig,
		konnectivityServerAudience:          konnectivityServerAudience,
		konnectivityServicePort:             konnectivityServicePort,
		metricsScrapingEnabled:              metricsScrapingEnabled,
		konnectivityNamespace:               konnectivityNamespace,
		konnectivityServiceAccountName:      konnectivityServiceAccount,
		konnectivityServiceAccountTokenName: "konnectivity-agent-token",
	}
}

type konnectivityReconciler struct {
	reconcilers.WorkloadResourceReconciler
	gatewayClient                       gwclient.Interface
	gatewayConfig                       operatorutil.GatewayConfig
	konnectivityNamespace               string
	konnectivityServerAudience          string
	konnectivityServicePort             int32
	metricsScrapingEnabled              bool
	konnectivityServiceAccountName      string
	konnectivityServiceAccountTokenName string
}

var _ KonnectivityReconciler = &konnectivityReconciler{}

func (kr *konnectivityReconciler) ReconcileKonnectivity(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	cluster *capiv2.Cluster,
) (string, error) {
	return tracing.WithSpan(ctx, kr.Tracer, "ReconcileKonnectivity",
		func(ctx context.Context, span trace.Span) (string, error) {
			phases := []struct {
				Name      string
				Reconcile func(context.Context) (string, error)
			}{
				{
					Name:      "RBAC",
					Reconcile: kr.reconcileKonnectivityRBAC,
				},
				{
					Name: "Deployment",
					Reconcile: func(ctx context.Context) (string, error) {
						return kr.reconcileKonnectivityDeployment(ctx, hostedControlPlane, cluster)
					},
				},
			}

			logger := logr.FromContextAsSlogLogger(ctx)
			for _, phase := range phases {
				notReadyReason, err := tracing.WithSpan(ctx, kr.Tracer, phase.Name,
					func(ctx context.Context, _ trace.Span) (string, error) {
						return phase.Reconcile(logr.NewContextWithSlogLogger(ctx, logger.With("phase", phase.Name)))
					},
				)
				if err != nil {
					return "", fmt.Errorf("failed to reconcile konnectivity phase %s: %w", phase.Name, err)
				} else if notReadyReason != "" {
					return notReadyReason, nil
				}
			}

			return "", nil
		},
	)
}

func (kr *konnectivityReconciler) reconcileKonnectivityRBAC(ctx context.Context) (string, error) {
	return tracing.WithSpan(ctx, kr.Tracer, "reconcileKonnectivityRBAC",
		func(ctx context.Context, span trace.Span) (string, error) {
			serviceAccount := corev1ac.ServiceAccount(
				kr.konnectivityServiceAccountName,
				kr.konnectivityNamespace,
			)

			_, err := kr.WorkloadClusterClient.CoreV1().
				ServiceAccounts(*serviceAccount.Namespace).
				Apply(ctx, serviceAccount, operatorutil.ApplyOptions)
			if err != nil {
				return "", fmt.Errorf("failed to apply konnectivity agent service account: %w", err)
			}

			role := rbacv1ac.Role(kr.konnectivityServiceAccountName, kr.konnectivityNamespace).
				WithRules(
					rbacv1ac.PolicyRule().
						WithAPIGroups("coordination.k8s.io").
						WithResources("leases").
						WithVerbs("watch", "list"),
				)
			_, err = kr.WorkloadClusterClient.RbacV1().Roles(*role.Namespace).
				Apply(ctx, role, operatorutil.ApplyOptions)
			if err != nil {
				return "", fmt.Errorf("failed to apply konnectivity agent role: %w", err)
			}

			roleBinding := rbacv1ac.RoleBinding(kr.konnectivityServiceAccountName, kr.konnectivityNamespace).
				WithRoleRef(
					rbacv1ac.RoleRef().
						WithAPIGroup(rbacv1.GroupName).
						WithKind("Role").
						WithName(*role.Name),
				).
				WithSubjects(
					rbacv1ac.Subject().
						WithKind(*serviceAccount.Kind).
						WithName(*serviceAccount.Name).
						WithNamespace(*serviceAccount.Namespace),
				)

			_, err = kr.WorkloadClusterClient.RbacV1().RoleBindings(*roleBinding.Namespace).
				Apply(ctx, roleBinding, operatorutil.ApplyOptions)
			if err != nil {
				if apierrors.IsInvalid(err) {
					if err := kr.WorkloadClusterClient.RbacV1().RoleBindings(*roleBinding.Namespace).
						Delete(ctx, *roleBinding.Name, metav1.DeleteOptions{}); err != nil {
						return "", fmt.Errorf(
							"failed to delete invalid konnectivity agent role binding %s/%s: %w",
							*roleBinding.Namespace,
							*roleBinding.Name,
							err,
						)
					}
					return "konnectivity agent role binding needs to be recreated", nil
				}
				return "", fmt.Errorf("failed to apply konnectivity agent role binding: %w", err)
			}

			clusterRoleBinding := rbacv1ac.ClusterRoleBinding(kr.konnectivityServerAudience).
				WithRoleRef(
					rbacv1ac.RoleRef().
						WithAPIGroup(rbacv1.GroupName).
						WithKind("ClusterRole").
						WithName("system:auth-delegator"),
				).
				WithSubjects(
					rbacv1ac.Subject().
						WithKind(*serviceAccount.Kind).
						WithName(*serviceAccount.Name).
						WithNamespace(*serviceAccount.Namespace),
				)

			_, err = kr.WorkloadClusterClient.RbacV1().ClusterRoleBindings().
				Apply(ctx, clusterRoleBinding, operatorutil.ApplyOptions)
			if err != nil {
				if apierrors.IsInvalid(err) {
					if err := kr.WorkloadClusterClient.RbacV1().ClusterRoleBindings().
						Delete(ctx, *clusterRoleBinding.Name, metav1.DeleteOptions{}); err != nil {
						return "", fmt.Errorf(
							"failed to delete invalid konnectivity agent cluster role binding %s: %w",
							*clusterRoleBinding.Name,
							err,
						)
					}
					return "konnectivity agent cluster role binding needs to be recreated", nil
				}
				return "", fmt.Errorf(
					"failed to apply konnectivity agent cluster role binding %s: %w",
					*clusterRoleBinding.Name,
					err,
				)
			}

			return "", nil
		},
	)
}

func (kr *konnectivityReconciler) reconcileKonnectivityDeployment(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	cluster *capiv2.Cluster,
) (string, error) {
	return tracing.WithSpan(ctx, kr.Tracer, "reconcileKonnectivityDeployment",
		func(ctx context.Context, span trace.Span) (string, error) {
			serviceAccountTokenVolume := corev1ac.Volume().
				WithName(kr.konnectivityServiceAccountName).
				WithProjected(corev1ac.ProjectedVolumeSource().
					WithSources(
						corev1ac.VolumeProjection().
							WithServiceAccountToken(corev1ac.ServiceAccountTokenProjection().
								WithAudience(kr.konnectivityServerAudience).
								WithExpirationSeconds(3600).
								WithPath(kr.konnectivityServiceAccountTokenName),
							),
					).
					WithDefaultMode(420),
				)
			serviceAccountTokenVolumeMount := corev1ac.VolumeMount().
				WithName(*serviceAccountTokenVolume.Name).
				WithMountPath("/var/run/secrets/tokens").
				WithReadOnly(true)
			healthPort := corev1ac.ContainerPort().
				WithName("health").
				WithContainerPort(monitoring.KonnectivityAgentMetricsPort).
				WithProtocol(corev1.ProtocolTCP)

			container, err := kr.newKonnectivityContainer(
				ctx,
				hostedControlPlane,
				cluster,
				serviceAccountTokenVolumeMount,
				healthPort,
			)
			if err != nil {
				return "", err
			}

			nodes, err := kr.WorkloadClusterClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
			if err != nil {
				return "", fmt.Errorf("failed to list nodes: %w", err)
			}

			gatewayName := kr.gatewayConfig.GatewayFor(hostedControlPlane)
			gateway, err := kr.gatewayClient.GatewayV1().
				Gateways(gatewayName.Namespace).
				Get(ctx, gatewayName.Name, metav1.GetOptions{})
			if err != nil {
				return "", fmt.Errorf("failed to get gateway: %w", err)
			}
			gatewayAddresses, err := gatewayIPs(gateway)
			if err != nil {
				return "", err
			}

			_, ready, err := kr.ReconcileDeployment(
				ctx,
				kr.konnectivityNamespace,
				"konnectivity-agent",
				false,
				int32(
					math.Min(
						math.Max(1, float64(len(nodes.Items))),
						float64(hostedControlPlane.Spec.KonnectivityClient.ReplicaCount(2)),
					),
				),
				konnectivityPodOptions(kr.konnectivityServiceAccountName),
				names.GetControlPlaneLabels(cluster, monitoring.KonnectivityAgentComponent),
				kr.metricsIngressPolicyTargets(),
				konnectivityEgressTargets(kr.konnectivityServicePort, gatewayAddresses),
				[]slices.Tuple2[*corev1ac.ContainerApplyConfiguration, reconcilers.ContainerOptions]{
					slices.T2(container, reconcilers.ContainerOptions{
						NeedsServiceAccount: true,
					}),
				},
				[]*corev1ac.VolumeApplyConfiguration{serviceAccountTokenVolume},
			)
			if err != nil {
				return "", fmt.Errorf("failed to reconcile konnectivity agent deployment: %w", err)
			}
			if !ready {
				return "konnectivity agent deployment not ready", nil
			}

			return "", nil
		},
	)
}

// metricsIngressPolicyTargets allows the scraping of the metrics through the pod proxy of the apiserver, which
// connects from a konnectivity agent.
func (kr *konnectivityReconciler) metricsIngressPolicyTargets() map[int32][]networkpolicy.IngressNetworkPolicyTarget {
	targets := map[int32][]networkpolicy.IngressNetworkPolicyTarget{}
	if kr.metricsScrapingEnabled {
		targets[monitoring.KonnectivityAgentMetricsPort] = []networkpolicy.IngressNetworkPolicyTarget{
			monitoring.NewKonnectivityAgentNetworkPolicyTarget(kr.konnectivityNamespace),
		}
	}
	return targets
}

func (kr *konnectivityReconciler) buildKonnectivityClientArgs(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	cluster *capiv2.Cluster,
	serviceAccountTokenVolumeMount *corev1ac.VolumeMountApplyConfiguration,
	healthPort *corev1ac.ContainerPortApplyConfiguration,
) []string {
	args := map[string]string{
		"admin-server-port": "8133",
		"ca-cert": path.Join(
			serviceaccountAdmission.DefaultAPITokenMountPath,
			corev1.ServiceAccountRootCAKey,
		),
		"health-server-port":  strconv.Itoa(int(*healthPort.ContainerPort)),
		"logtostderr":         "true",
		"proxy-server-host":   names.GetKonnectivityServerHost(cluster),
		"proxy-server-port":   strconv.Itoa(int(kr.konnectivityServicePort)),
		"agent-id":            "$(NODE_NAME)",
		"count-server-leases": "true",
		// The agent only dials while it has fewer connections than servers, picking a random server per attempt, so
		// a short sync interval shortens the window in which a freshly rolled apiserver has no agent. The cap bounds
		// the backoff after failed connects, and "max" keeps the agent dialing even when its lease informer lags
		// behind the server count reported by the servers (e.g. right after the whole control plane restarted).
		"sync-interval":       "250ms",
		"sync-interval-cap":   "2s",
		"server-count-source": "max",
		// A tunnel that dies without a FIN/RST reaching the agent (gateway/LB hiccup) stays in the agent's client set,
		// so the agent counts it as a connection, never dials a replacement and the server on the other end is left
		// without agents. Without pings that is only noticed after the 1h default. The konnectivity server rejects
		// pings more frequent than every 30s, so stay clearly above that.
		"keepalive-time": "35s",
		"service-account-token-path": path.Join(
			*serviceAccountTokenVolumeMount.MountPath,
			kr.konnectivityServiceAccountTokenName,
		),
	}
	return operatorutil.ArgsToSlice(
		ctx,
		hostedControlPlane.Spec.KonnectivityClient.Args,
		args,
	)
}

func konnectivityPodOptions(serviceAccountName string) reconcilers.PodOptions {
	return reconcilers.PodOptions{
		ServiceAccountName: serviceAccountName,
		PriorityClassName:  "system-cluster-critical",
		// The agent only needs the external konnectivity hostname, so it resolves it through the node resolver
		// instead of CoreDNS: otherwise a broken CoreDNS keeps the agents from reconnecting, which in turn breaks
		// everything that needs the tunnel (logs, exec, aggregated APIs) while CoreDNS is the thing to be debugged.
		DNSPolicy: corev1.DNSDefault,
		Tolerations: []*corev1ac.TolerationApplyConfiguration{
			corev1ac.Toleration().
				WithKey("CriticalAddonsOnly").
				WithOperator(corev1.TolerationOpExists),
		},
	}
}

func konnectivityEgressTargets(
	konnectivityServicePort int32,
	gatewayIPs []netip.Addr,
) map[int32][]networkpolicy.EgressNetworkPolicyTarget {
	return map[int32][]networkpolicy.EgressNetworkPolicyTarget{
		0: { // needs to proxy to any port in the whole cluster
			networkpolicy.NewClusterNetworkPolicyTarget(),
		},
		// The node resolver is outside the cluster, same as for CoreDNS itself.
		53: {
			networkpolicy.NewWorldNetworkPolicyTarget(),
		},
		// A FQDN rule can't be used here: Cilium only learns the addresses from DNS answers it proxied, and the
		// agent no longer asks the kube-dns pods, so the gateway's addresses are pinned instead.
		konnectivityServicePort: slices.Map(gatewayIPs,
			func(ip netip.Addr, _ int) networkpolicy.EgressNetworkPolicyTarget {
				return networkpolicy.NewCIDRNetworkPolicyTarget(netip.PrefixFrom(ip, ip.BitLen()).String())
			},
		),
	}
}

// gatewayIPs returns the addresses the gateway is reachable on.
func gatewayIPs(gateway *gwv1.Gateway) ([]netip.Addr, error) {
	var ips, hostnames []string
	for _, address := range gateway.Status.Addresses {
		switch {
		case address.Type == nil || *address.Type == gwv1.IPAddressType:
			ips = append(ips, address.Value)
		case *address.Type == gwv1.HostnameAddressType:
			hostnames = append(hostnames, address.Value)
		}
	}

	addresses, err := operatorutil.ResolveAddresses(ips, hostnames)
	if err != nil {
		return nil, fmt.Errorf("gateway %s/%s: %w", gateway.Namespace, gateway.Name, err)
	}
	return addresses, nil
}

func (kr *konnectivityReconciler) newKonnectivityContainer(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	cluster *capiv2.Cluster,
	serviceAccountTokenVolumeMount *corev1ac.VolumeMountApplyConfiguration,
	healthPort *corev1ac.ContainerPortApplyConfiguration,
) (*corev1ac.ContainerApplyConfiguration, error) {
	minorVersion, err := operatorutil.GetMinorVersion(hostedControlPlane)
	if err != nil {
		return nil, fmt.Errorf("failed to get minor version of hosted control plane: %w", err)
	}

	return corev1ac.Container().
		WithName("konnectivity-agent").
		WithTerminationMessagePolicy(corev1.TerminationMessageFallbackToLogsOnError).
		WithImage(operatorutil.ResolveKonnectivityImage(
			hostedControlPlane.Spec.KonnectivityClient.Image,
			"proxy-agent",
			minorVersion,
		)).
		WithImagePullPolicy(hostedControlPlane.Spec.KonnectivityClient.ImagePullPolicyOrDefault()).
		WithArgs(kr.buildKonnectivityClientArgs(
			ctx,
			hostedControlPlane,
			cluster,
			serviceAccountTokenVolumeMount,
			healthPort,
		)...).
		WithEnv(corev1ac.EnvVar().
			WithName("NODE_NAME").
			WithValueFrom(corev1ac.EnvVarSource().
				WithFieldRef(corev1ac.ObjectFieldSelector().
					WithFieldPath("spec.nodeName"),
				),
			),
		).
		WithResources(operatorutil.ResourceRequirementsToResourcesApplyConfiguration(
			hostedControlPlane.Spec.KonnectivityClient.Resources,
		)).
		WithStartupProbe(operatorutil.CreateStartupProbe(healthPort, "/readyz", corev1.URISchemeHTTP)).
		WithReadinessProbe(operatorutil.CreateReadinessProbe(healthPort, "/readyz", corev1.URISchemeHTTP)).
		WithLivenessProbe(operatorutil.CreateLivenessProbe(healthPort, "/healthz", corev1.URISchemeHTTP)).
		WithPorts(healthPort).
		WithVolumeMounts(serviceAccountTokenVolumeMount), nil
}
