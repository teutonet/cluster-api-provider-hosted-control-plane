package infrastructure_cluster

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/api/v1alpha1"
	operatorutil "github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/operator/util"
	. "github.com/teutonet/cluster-api-provider-hosted-control-plane/test"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	capiv2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestInfrastructureClusterReconciler_ControlPlaneHost(t *testing.T) {
	cluster := &capiv2.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}}
	newHostedControlPlane := func(gateway *v1alpha1.GatewayReference) *v1alpha1.HostedControlPlane {
		return &v1alpha1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "default"},
			Spec: v1alpha1.HostedControlPlaneSpec{
				HostedControlPlaneInlineSpec: v1alpha1.HostedControlPlaneInlineSpec{Gateway: gateway},
			},
		}
	}
	newReconciler := func(baseDomain string, gateways ...*gwv1.Gateway) *infrastructureClusterReconciler {
		scheme := runtime.NewScheme()
		_ = gwv1.Install(scheme)
		builder := fake.NewClientBuilder().WithScheme(scheme)
		for _, gateway := range gateways {
			builder = builder.WithObjects(gateway)
		}
		return &infrastructureClusterReconciler{
			client: builder.Build(),
			gatewayConfig: operatorutil.GatewayConfig{
				Namespace:  "ingress",
				Name:       "ingress-controller",
				BaseDomain: baseDomain,
			},
			apiServerServicePort: 443,
		}
	}

	t.Run("without spec.gateway the host is built from the base domain", func(t *testing.T) {
		g, _, _ := G(t)

		host, err := newReconciler("example.com").controlPlaneHost(
			context.Background(), newHostedControlPlane(nil), cluster,
		)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(host).To(Equal("test-cluster.default.example.com"))
	})

	t.Run("without spec.gateway and without base domain it fails", func(t *testing.T) {
		g, _, _ := G(t)

		_, err := newReconciler("").controlPlaneHost(context.Background(), newHostedControlPlane(nil), cluster)

		g.Expect(err).To(MatchError(errMissingBaseDomain))
	})

	t.Run("with spec.gateway the host comes from its wildcard listener", func(t *testing.T) {
		g, _, _ := G(t)
		hostname := gwv1.Hostname("*.own.example.org")
		gateway := &gwv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Name: "own-gateway", Namespace: "own"},
			Spec: gwv1.GatewaySpec{Listeners: []gwv1.Listener{
				{Name: "tls", Protocol: gwv1.TLSProtocolType, Hostname: &hostname},
			}},
		}

		host, err := newReconciler("example.com", gateway).controlPlaneHost(
			context.Background(),
			newHostedControlPlane(&v1alpha1.GatewayReference{Name: "own-gateway", Namespace: "own"}),
			cluster,
		)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(host).To(Equal("test-cluster.default.own.example.org"))
	})
}
