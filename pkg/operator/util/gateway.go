package util

import (
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/api/v1alpha1"
	"k8s.io/apimachinery/pkg/types"
)

// GatewayConfig describes the shared Gateway used by HostedControlPlanes that don't set spec.gateway.
type GatewayConfig struct {
	Namespace  string
	Name       string
	BaseDomain string
}

// UsesListenerSet reports whether the HostedControlPlane attaches to the shared Gateway through a ListenerSet,
// instead of to a Gateway it names itself.
func UsesListenerSet(hostedControlPlane *v1alpha1.HostedControlPlane) bool {
	return hostedControlPlane.Spec.Gateway == nil
}

// GatewayFor returns the Gateway the control plane is reachable through.
func (c GatewayConfig) GatewayFor(hostedControlPlane *v1alpha1.HostedControlPlane) types.NamespacedName {
	if gateway := hostedControlPlane.Spec.Gateway; gateway != nil {
		return types.NamespacedName{Namespace: gateway.Namespace, Name: gateway.Name}
	}
	return types.NamespacedName{Namespace: c.Namespace, Name: c.Name}
}
