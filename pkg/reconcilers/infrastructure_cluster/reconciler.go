package infrastructure_cluster

import (
	"context"
	"errors"
	"fmt"
	"strings"

	slices "github.com/samber/lo"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/api/v1alpha1"
	operatorutil "github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/operator/util"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/util/tracing"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	capiv2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/external"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"
)

type InfrastructureClusterReconciler interface {
	SyncControlPlaneEndpoint(
		ctx context.Context,
		hostedControlPlane *v1alpha1.HostedControlPlane,
		cluster *capiv2.Cluster,
	) (string, error)
}

func NewInfrastructureClusterReconciler(
	client client.Client,
	gatewayConfig operatorutil.GatewayConfig,
	apiServerServicePort int32,
) InfrastructureClusterReconciler {
	return &infrastructureClusterReconciler{
		client:               client,
		gatewayConfig:        gatewayConfig,
		apiServerServicePort: apiServerServicePort,
		tracer:               tracing.GetTracer("infrastructureCluster"),
	}
}

type infrastructureClusterReconciler struct {
	client               client.Client
	gatewayConfig        operatorutil.GatewayConfig
	apiServerServicePort int32
	tracer               string
}

var _ InfrastructureClusterReconciler = &infrastructureClusterReconciler{}

var (
	errGatewayMissingListener = errors.New("gateway is missing a TLS listener with a wildcard hostname")
	errMissingBaseDomain      = errors.New(
		"the hosted control plane has no spec.gateway and the operator has no GATEWAY_BASE_DOMAIN configured",
	)
)

// controlPlaneHost returns the hostname the control plane is reachable on. With spec.gateway it is derived from the
// wildcard listener of that Gateway, otherwise from the operator's base domain.
func (i *infrastructureClusterReconciler) controlPlaneHost(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	cluster *capiv2.Cluster,
) (string, error) {
	if operatorutil.UsesListenerSet(hostedControlPlane) {
		if i.gatewayConfig.BaseDomain == "" {
			return "", errMissingBaseDomain
		}
		return fmt.Sprintf("%s.%s.%s", cluster.Name, cluster.Namespace, i.gatewayConfig.BaseDomain), nil
	}

	gateway := &gwv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: hostedControlPlane.Spec.Gateway.Namespace,
			Name:      hostedControlPlane.Spec.Gateway.Name,
		},
	}
	if err := i.client.Get(ctx, client.ObjectKeyFromObject(gateway), gateway); err != nil {
		return "", fmt.Errorf("failed to get gateway: %w", err)
	}

	listener, found := slices.Find(gateway.Spec.Listeners, func(listener gwv1.Listener) bool {
		return listener.Protocol == gwv1.TLSProtocolType && listener.Hostname != nil &&
			strings.HasPrefix(string(*listener.Hostname), "*.")
	})
	if !found {
		return "", fmt.Errorf(
			"no tls listener with wildcard hostname found in gateway %s/%s: %w",
			gateway.Namespace, gateway.Name,
			errGatewayMissingListener,
		)
	}

	return fmt.Sprintf("%s.%s.%s",
		cluster.Name, cluster.Namespace, strings.TrimPrefix(string(*listener.Hostname), "*."),
	), nil
}

//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=*,verbs=get;patch
//+kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways,verbs=get
//+kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get

func (i *infrastructureClusterReconciler) SyncControlPlaneEndpoint(
	ctx context.Context,
	hostedControlPlane *v1alpha1.HostedControlPlane,
	cluster *capiv2.Cluster,
) (string, error) {
	return tracing.WithSpan(ctx, i.tracer, "SyncControlPlaneEndpoint",
		func(ctx context.Context, span trace.Span) (string, error) {
			gateway := i.gatewayConfig.GatewayFor(hostedControlPlane)
			span.SetAttributes(
				attribute.String("gateway.namespace", gateway.Namespace),
				attribute.String("gateway.name", gateway.Name),
			)

			host, err := i.controlPlaneHost(ctx, hostedControlPlane, cluster)
			if err != nil {
				return "", err
			}

			endpoint := capiv2.APIEndpoint{
				Host: host,
				Port: i.apiServerServicePort,
			}

			infraCluster, err := external.GetObjectFromContractVersionedRef(
				ctx, i.client, cluster.Spec.InfrastructureRef, cluster.Namespace,
			)
			if err != nil {
				return "", fmt.Errorf("failed to get infrastructure cluster object from reference: %w", err)
			}

			patchHelper, err := patch.NewHelper(infraCluster, i.client)
			if err != nil {
				return "", fmt.Errorf("failed to create patch helper: %w", err)
			}

			if err := unstructured.SetNestedMap(infraCluster.Object, map[string]interface{}{
				"host": endpoint.Host,
				"port": int64(endpoint.Port),
			}, "spec", "controlPlaneEndpoint"); err != nil {
				return "", fmt.Errorf("failed to set control plane endpoint: %w", err)
			}

			if err = patchHelper.Patch(ctx, infraCluster); err != nil {
				return "", fmt.Errorf("failed to patch infrastructure cluster: %w", err)
			}

			if cluster.Spec.ControlPlaneEndpoint.IsZero() ||
				cluster.Spec.ControlPlaneEndpoint.Host != endpoint.Host ||
				cluster.Spec.ControlPlaneEndpoint.Port != endpoint.Port {
				return "control plane endpoint is not yet set", nil
			}

			return "", nil
		},
	)
}
