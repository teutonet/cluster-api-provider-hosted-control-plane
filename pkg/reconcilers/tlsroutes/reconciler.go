package tlsroutes

import (
	"context"

	slices "github.com/samber/lo"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/api/v1alpha1"
	operatorutil "github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/operator/util"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/operator/util/names"
	errorsUtil "github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/util/errors"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/util/tracing"
	"go.opentelemetry.io/otel/trace"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	capiv2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"
	gwv1ac "sigs.k8s.io/gateway-api/applyconfiguration/apis/v1"
	gwclient "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned"
)

type TLSRoutesReconciler interface {
	ReconcileTLSRoutes(
		ctx context.Context,
		hostedControlPlane *v1alpha1.HostedControlPlane,
		cluster *capiv2.Cluster,
	) (string, error)
}

func NewTLSRoutesReconciler(
	gatewayClient gwclient.Interface,
	gatewayConfig operatorutil.GatewayConfig,
	apiServerServicePort int32,
	konnectivityServicePort int32,
) TLSRoutesReconciler {
	return &tlsRoutesReconciler{
		gatewayClient:           gatewayClient,
		gatewayConfig:           gatewayConfig,
		apiServerServicePort:    apiServerServicePort,
		konnectivityServicePort: konnectivityServicePort,
		tracer:                  tracing.GetTracer("tlsRoutes"),
	}
}

type tlsRoutesReconciler struct {
	gatewayClient           gwclient.Interface
	gatewayConfig           operatorutil.GatewayConfig
	apiServerServicePort    int32
	konnectivityServicePort int32
	tracer                  string
}

var _ TLSRoutesReconciler = &tlsRoutesReconciler{}

//+kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=tlsroutes,verbs=create;patch
//+kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=listenersets,verbs=create;patch;delete

func (trr *tlsRoutesReconciler) ReconcileTLSRoutes(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	cluster *capiv2.Cluster,
) (string, error) {
	return tracing.WithSpan(ctx, trr.tracer, "ReconcileTLSRoutes",
		func(ctx context.Context, span trace.Span) (string, error) {
			if operatorutil.UsesListenerSet(hostedControlPlane) {
				if ready, err := trr.applyAndCheckListenerSet(
					ctx, trr.createListenerSet(cluster, hostedControlPlane),
				); err != nil {
					return "", err
				} else if !ready {
					return "ListenerSet not ready", nil
				}
			}

			apiServerTLSRoute := trr.createTLSRoute(
				names.GetTLSRouteName(cluster),
				cluster,
				hostedControlPlane,
				cluster.Spec.ControlPlaneEndpoint.Host,
				names.GetServiceName(cluster),
				trr.apiServerServicePort,
			)

			if ready, err := trr.applyAndCheckTLSRoute(ctx, apiServerTLSRoute); err != nil {
				return "", err
			} else if !ready {
				return "Api Server TLS route not ready", nil
			}

			konnectivityTLSRoute := trr.createTLSRoute(
				names.GetKonnectivityTLSRouteName(cluster),
				cluster,
				hostedControlPlane,
				names.GetKonnectivityServerHost(cluster),
				names.GetKonnectivityServiceName(cluster),
				trr.konnectivityServicePort,
			)

			if ready, err := trr.applyAndCheckTLSRoute(ctx, konnectivityTLSRoute); err != nil {
				return "", err
			} else if !ready {
				return "konnectivity TLS route not ready", nil
			}

			if !operatorutil.UsesListenerSet(hostedControlPlane) {
				if err := trr.deleteListenerSet(ctx, cluster); err != nil {
					return "", err
				}
			}

			return "", nil
		},
	)
}

func (trr *tlsRoutesReconciler) createTLSRoute(
	name string,
	cluster *capiv2.Cluster,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	host string,
	serviceName string,
	port int32,
) *gwv1ac.TLSRouteApplyConfiguration {
	return gwv1ac.TLSRoute(name, cluster.Namespace).
		WithLabels(names.GetControlPlaneLabels(cluster, "")).
		WithOwnerReferences(operatorutil.GetOwnerReferenceApplyConfiguration(hostedControlPlane)).
		WithSpec(gwv1ac.TLSRouteSpec().
			WithHostnames(gwv1.Hostname(host)).
			WithParentRefs(trr.parentRef(cluster, hostedControlPlane)).
			WithRules(gwv1ac.TLSRouteRule().
				WithBackendRefs(gwv1ac.BackendRef().
					WithName(gwv1.ObjectName(serviceName)).
					WithPort(port).
					WithWeight(1),
				),
			),
		)
}

func (trr *tlsRoutesReconciler) parentRef(
	cluster *capiv2.Cluster,
	hostedControlPlane *v1alpha1.HostedControlPlane,
) *gwv1ac.ParentReferenceApplyConfiguration {
	if operatorutil.UsesListenerSet(hostedControlPlane) {
		return gwv1ac.ParentReference().
			WithGroup(gwv1.GroupName).
			WithKind("ListenerSet").
			WithName(gwv1.ObjectName(names.GetListenerSetName(cluster)))
	}
	gateway := trr.gatewayConfig.GatewayFor(hostedControlPlane)
	return gwv1ac.ParentReference().
		WithName(gwv1.ObjectName(gateway.Name)).
		WithNamespace(gwv1.Namespace(gateway.Namespace))
}

func (trr *tlsRoutesReconciler) createListenerSet(
	cluster *capiv2.Cluster,
	hostedControlPlane *v1alpha1.HostedControlPlane,
) *gwv1ac.ListenerSetApplyConfiguration {
	gateway := trr.gatewayConfig.GatewayFor(hostedControlPlane)
	return gwv1ac.ListenerSet(names.GetListenerSetName(cluster), cluster.Namespace).
		WithLabels(names.GetControlPlaneLabels(cluster, "")).
		WithOwnerReferences(operatorutil.GetOwnerReferenceApplyConfiguration(hostedControlPlane)).
		WithSpec(gwv1ac.ListenerSetSpec().
			WithParentRef(gwv1ac.ParentGatewayReference().
				WithName(gwv1.ObjectName(gateway.Name)).
				WithNamespace(gwv1.Namespace(gateway.Namespace)),
			).
			WithListeners(
				trr.passthroughListener("apiserver", cluster.Spec.ControlPlaneEndpoint.Host),
				trr.passthroughListener("konnectivity", names.GetKonnectivityServerHost(cluster)),
			),
		)
}

func (trr *tlsRoutesReconciler) passthroughListener(
	name string,
	host string,
) *gwv1ac.ListenerEntryApplyConfiguration {
	return gwv1ac.ListenerEntry().
		WithName(gwv1.SectionName(name)).
		WithHostname(gwv1.Hostname(host)).
		WithPort(trr.apiServerServicePort).
		WithProtocol(gwv1.TLSProtocolType).
		WithTLS(gwv1ac.ListenerTLSConfig().WithMode(gwv1.TLSModePassthrough)).
		WithAllowedRoutes(gwv1ac.AllowedRoutes().
			WithKinds(gwv1ac.RouteGroupKind().
				WithGroup(gwv1.GroupName).
				WithKind("TLSRoute"),
			).
			WithNamespaces(gwv1ac.RouteNamespaces().WithFrom(gwv1.NamespacesFromSame)),
		)
}

// deleteListenerSet removes the ListenerSet of a HostedControlPlane that no longer uses the shared Gateway. It must
// only run once the TLSRoutes are attached to the Gateway of spec.gateway, otherwise the hostnames would be unrouted.
func (trr *tlsRoutesReconciler) deleteListenerSet(ctx context.Context, cluster *capiv2.Cluster) error {
	err := trr.gatewayClient.GatewayV1().ListenerSets(cluster.Namespace).
		Delete(ctx, names.GetListenerSetName(cluster), metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return errorsUtil.IfErrErrorf("failed to delete %s ListenerSet: %w", names.GetListenerSetName(cluster), err)
}

func (trr *tlsRoutesReconciler) applyAndCheckListenerSet(
	ctx context.Context,
	listenerSet *gwv1ac.ListenerSetApplyConfiguration,
) (bool, error) {
	return tracing.WithSpan(ctx, trr.tracer, "ApplyAndCheckListenerSet",
		func(ctx context.Context, span trace.Span) (bool, error) {
			appliedListenerSet, err := trr.gatewayClient.GatewayV1().ListenerSets(*listenerSet.Namespace).
				Apply(ctx, listenerSet, operatorutil.ApplyOptions)
			if err != nil {
				return false, errorsUtil.IfErrErrorf("failed to apply %s ListenerSet: %w", *listenerSet.Name, err)
			}

			return meta.IsStatusConditionTrue(
				appliedListenerSet.Status.Conditions, string(gwv1.ListenerSetConditionAccepted),
			) && meta.IsStatusConditionTrue(
				appliedListenerSet.Status.Conditions, string(gwv1.ListenerSetConditionProgrammed),
			), nil
		},
	)
}

func (trr *tlsRoutesReconciler) applyAndCheckTLSRoute(
	ctx context.Context,
	tlsRoute *gwv1ac.TLSRouteApplyConfiguration,
) (bool, error) {
	return tracing.WithSpan(ctx, trr.tracer, "ApplyAndCheckTLSRoute",
		func(ctx context.Context, span trace.Span) (bool, error) {
			appliedTLSRoute, err := trr.gatewayClient.GatewayV1().TLSRoutes(*tlsRoute.Namespace).
				Apply(ctx, tlsRoute, operatorutil.ApplyOptions)
			if err != nil {
				return false, errorsUtil.IfErrErrorf("failed to apply %s TLSRoute: %w", *tlsRoute.Name, err)
			}

			if !slices.ContainsBy(appliedTLSRoute.Status.Parents, func(parent gwv1.RouteParentStatus) bool {
				return parent.ParentRef.Name == *tlsRoute.Spec.ParentRefs[0].Name &&
					slices.ContainsBy(parent.Conditions, func(condition metav1.Condition) bool {
						return condition.Type == string(gwv1.RouteConditionAccepted) &&
							condition.Status == metav1.ConditionTrue
					})
			}) {
				return false, nil
			}

			return true, nil
		},
	)
}
