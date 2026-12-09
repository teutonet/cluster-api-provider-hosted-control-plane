package util

import (
	"testing"

	. "github.com/onsi/gomega"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/api/v1alpha1"
	. "github.com/teutonet/cluster-api-provider-hosted-control-plane/test"
	"k8s.io/apimachinery/pkg/types"
)

func TestGatewayConfig_GatewayFor(t *testing.T) {
	config := GatewayConfig{Namespace: "ingress", Name: "ingress-controller", BaseDomain: "example.com"}

	t.Run("without spec.gateway the default Gateway is used", func(t *testing.T) {
		g, _, _ := G(t)
		hostedControlPlane := &v1alpha1.HostedControlPlane{}

		g.Expect(UsesListenerSet(hostedControlPlane)).To(BeTrue())
		g.Expect(config.GatewayFor(hostedControlPlane)).
			To(Equal(types.NamespacedName{Namespace: "ingress", Name: "ingress-controller"}))
	})

	t.Run("spec.gateway overrides the default Gateway", func(t *testing.T) {
		g, _, _ := G(t)
		hostedControlPlane := &v1alpha1.HostedControlPlane{}
		hostedControlPlane.Spec.Gateway = &v1alpha1.GatewayReference{Namespace: "own", Name: "own-gateway"}

		g.Expect(UsesListenerSet(hostedControlPlane)).To(BeFalse())
		g.Expect(config.GatewayFor(hostedControlPlane)).
			To(Equal(types.NamespacedName{Namespace: "own", Name: "own-gateway"}))
	})
}
