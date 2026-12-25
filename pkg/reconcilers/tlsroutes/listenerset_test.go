package tlsroutes

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"
	. "github.com/onsi/gomega/gstruct"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/api/v1alpha1"
	operatorutil "github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/operator/util"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/operator/util/names"
	. "github.com/teutonet/cluster-api-provider-hosted-control-plane/test"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	capiv2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/gateway-api/pkg/client/clientset/versioned/fake"
)

func listenerSetTestObjects() (*v1alpha1.HostedControlPlane, *capiv2.Cluster) {
	hostedControlPlane := &v1alpha1.HostedControlPlane{
		TypeMeta: metav1.TypeMeta{
			Kind:       "HostedControlPlane",
			APIVersion: "controlplane.cluster.x-k8s.io/v1alpha1",
		},
		ObjectMeta: metav1.ObjectMeta{Name: "test-hcp", Namespace: "default"},
		Spec:       v1alpha1.HostedControlPlaneSpec{Version: "v1.28.0"},
	}
	cluster := &capiv2.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"},
		Spec: capiv2.ClusterSpec{
			ControlPlaneEndpoint: capiv2.APIEndpoint{Host: "test-cluster.default.example.com", Port: 443},
		},
	}
	return hostedControlPlane, cluster
}

func newListenerSetTestReconciler(objects ...runtime.Object) *tlsRoutesReconciler {
	return &tlsRoutesReconciler{
		gatewayClient: fake.NewClientset(objects...),
		gatewayConfig: operatorutil.GatewayConfig{
			Namespace:  "ingress",
			Name:       "ingress-controller",
			BaseDomain: "example.com",
		},
		apiServerServicePort:    443,
		konnectivityServicePort: 8132,
	}
}

func TestTLSRoutesReconciler_ListenerSet(t *testing.T) {
	g, _, _ := G(t)
	hostedControlPlane, cluster := listenerSetTestObjects()
	reconciler := newListenerSetTestReconciler()

	listenerSet := reconciler.createListenerSet(cluster, hostedControlPlane)

	g.Expect(*listenerSet.Name).To(Equal(names.GetListenerSetName(cluster)))
	g.Expect(*listenerSet.Namespace).To(Equal(cluster.Namespace))
	g.Expect(listenerSet.OwnerReferences).To(HaveLen(1))
	g.Expect(*listenerSet.OwnerReferences[0].Name).To(Equal(hostedControlPlane.Name))
	g.Expect(listenerSet.Spec.ParentRef).To(PointTo(MatchFields(IgnoreExtras, Fields{
		"Name":      PointTo(Equal(gwv1.ObjectName("ingress-controller"))),
		"Namespace": PointTo(Equal(gwv1.Namespace("ingress"))),
	})))
	g.Expect(listenerSet.Spec.Listeners).To(ConsistOf(
		MatchFields(IgnoreExtras, Fields{
			"Name":     PointTo(Equal(gwv1.SectionName("apiserver"))),
			"Hostname": PointTo(Equal(gwv1.Hostname("test-cluster.default.example.com"))),
			"Port":     PointTo(Equal(int32(443))),
			"Protocol": PointTo(Equal(gwv1.TLSProtocolType)),
			"TLS":      PointTo(HaveField("Mode", PointTo(Equal(gwv1.TLSModePassthrough)))),
		}),
		MatchFields(IgnoreExtras, Fields{
			"Name":     PointTo(Equal(gwv1.SectionName("konnectivity"))),
			"Hostname": PointTo(Equal(gwv1.Hostname("konnectivity.test-cluster.default.example.com"))),
			"Port":     PointTo(Equal(int32(443))),
			"Protocol": PointTo(Equal(gwv1.TLSProtocolType)),
			"TLS":      PointTo(HaveField("Mode", PointTo(Equal(gwv1.TLSModePassthrough)))),
		}),
	))
	for _, listener := range listenerSet.Spec.Listeners {
		g.Expect(listener.AllowedRoutes.Namespaces.From).To(PointTo(Equal(gwv1.NamespacesFromSame)))
		g.Expect(listener.AllowedRoutes.Kinds).To(ConsistOf(
			HaveField("Kind", PointTo(Equal(gwv1.Kind("TLSRoute")))),
		))
	}
}

func TestTLSRoutesReconciler_ParentRef(t *testing.T) {
	t.Run("without spec.gateway routes attach to the ListenerSet", func(t *testing.T) {
		g, _, _ := G(t)
		hostedControlPlane, cluster := listenerSetTestObjects()
		reconciler := newListenerSetTestReconciler()

		route := reconciler.createTLSRoute(
			names.GetTLSRouteName(cluster), cluster, hostedControlPlane,
			cluster.Spec.ControlPlaneEndpoint.Host, names.GetServiceName(cluster), 443,
		)

		g.Expect(route.Spec.ParentRefs).To(ConsistOf(MatchFields(IgnoreExtras, Fields{
			"Group":     PointTo(Equal(gwv1.Group("gateway.networking.k8s.io"))),
			"Kind":      PointTo(Equal(gwv1.Kind("ListenerSet"))),
			"Name":      PointTo(Equal(gwv1.ObjectName(names.GetListenerSetName(cluster)))),
			"Namespace": BeNil(),
		})))
	})

	t.Run("with spec.gateway routes attach to that Gateway", func(t *testing.T) {
		g, _, _ := G(t)
		hostedControlPlane, cluster := listenerSetTestObjects()
		hostedControlPlane.Spec.Gateway = &v1alpha1.GatewayReference{Name: "own-gateway", Namespace: "own"}
		reconciler := newListenerSetTestReconciler()

		route := reconciler.createTLSRoute(
			names.GetTLSRouteName(cluster), cluster, hostedControlPlane,
			cluster.Spec.ControlPlaneEndpoint.Host, names.GetServiceName(cluster), 443,
		)

		g.Expect(route.Spec.ParentRefs).To(ConsistOf(MatchFields(IgnoreExtras, Fields{
			"Kind":      BeNil(),
			"Name":      PointTo(Equal(gwv1.ObjectName("own-gateway"))),
			"Namespace": PointTo(Equal(gwv1.Namespace("own"))),
		})))
	})
}

func TestTLSRoutesReconciler_ReconcileWaitsForListenerSet(t *testing.T) {
	hostedControlPlane, cluster := listenerSetTestObjects()

	listenerSet := func(conditions ...metav1.Condition) *gwv1.ListenerSet {
		return &gwv1.ListenerSet{
			ObjectMeta: metav1.ObjectMeta{Name: names.GetListenerSetName(cluster), Namespace: cluster.Namespace},
			Status:     gwv1.ListenerSetStatus{Conditions: conditions},
		}
	}
	accepted := metav1.Condition{
		Type:   string(gwv1.ListenerSetConditionAccepted),
		Status: metav1.ConditionTrue,
	}
	programmed := metav1.Condition{
		Type:   string(gwv1.ListenerSetConditionProgrammed),
		Status: metav1.ConditionTrue,
	}

	t.Run("not accepted yet", func(t *testing.T) {
		g, _, _ := G(t)
		reconciler := newListenerSetTestReconciler(listenerSet(programmed))

		message, err := reconciler.ReconcileTLSRoutes(context.Background(), hostedControlPlane, cluster)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(message).To(Equal("ListenerSet not ready"))
		routes, err := reconciler.gatewayClient.GatewayV1().TLSRoutes(cluster.Namespace).
			List(context.Background(), metav1.ListOptions{})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(routes.Items).To(BeEmpty())
	})

	t.Run("accepted creates the routes", func(t *testing.T) {
		g, _, _ := G(t)
		reconciler := newListenerSetTestReconciler(listenerSet(accepted, programmed))

		message, err := reconciler.ReconcileTLSRoutes(context.Background(), hostedControlPlane, cluster)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(message).To(Equal("Api Server TLS route not ready"))
		routes, err := reconciler.gatewayClient.GatewayV1().TLSRoutes(cluster.Namespace).
			List(context.Background(), metav1.ListOptions{})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(routes.Items).To(HaveLen(1))
	})

	t.Run("spec.gateway creates no ListenerSet", func(t *testing.T) {
		g, _, _ := G(t)
		ownGateway := hostedControlPlane.DeepCopy()
		ownGateway.Spec.Gateway = &v1alpha1.GatewayReference{Name: "own-gateway", Namespace: "own"}
		reconciler := newListenerSetTestReconciler()

		_, err := reconciler.ReconcileTLSRoutes(context.Background(), ownGateway, cluster)

		g.Expect(err).NotTo(HaveOccurred())
		listenerSets, err := reconciler.gatewayClient.GatewayV1().ListenerSets(cluster.Namespace).
			List(context.Background(), metav1.ListOptions{})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(listenerSets.Items).To(BeEmpty())
	})
}

func TestTLSRoutesReconciler_ListenerSetRemovedWhenSpecGatewayIsSet(t *testing.T) {
	hostedControlPlane, cluster := listenerSetTestObjects()
	hostedControlPlane.Spec.Gateway = &v1alpha1.GatewayReference{Name: "own-gateway", Namespace: "own"}

	staleListenerSet := &gwv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Name: names.GetListenerSetName(cluster), Namespace: cluster.Namespace},
	}
	route := func(name string, accepted bool) *gwv1.TLSRoute {
		status := metav1.ConditionFalse
		if accepted {
			status = metav1.ConditionTrue
		}
		return &gwv1.TLSRoute{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace},
			Status: gwv1.TLSRouteStatus{RouteStatus: gwv1.RouteStatus{Parents: []gwv1.RouteParentStatus{{
				ParentRef: gwv1.ParentReference{Name: "own-gateway"},
				Conditions: []metav1.Condition{
					{Type: string(gwv1.RouteConditionAccepted), Status: status},
				},
			}}}},
		}
	}
	listenerSets := func(g Gomega, reconciler *tlsRoutesReconciler) []gwv1.ListenerSet {
		list, err := reconciler.gatewayClient.GatewayV1().ListenerSets(cluster.Namespace).
			List(context.Background(), metav1.ListOptions{})
		g.Expect(err).NotTo(HaveOccurred())
		return list.Items
	}

	t.Run("deleted once both routes are accepted by the Gateway", func(t *testing.T) {
		g, _, _ := G(t)
		reconciler := newListenerSetTestReconciler(
			staleListenerSet.DeepCopy(),
			route(names.GetTLSRouteName(cluster), true),
			route(names.GetKonnectivityTLSRouteName(cluster), true),
		)

		message, err := reconciler.ReconcileTLSRoutes(context.Background(), hostedControlPlane, cluster)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(message).To(BeEmpty())
		g.Expect(listenerSets(g, reconciler)).To(BeEmpty())
	})

	t.Run("kept while the routes are not accepted by the Gateway yet", func(t *testing.T) {
		g, _, _ := G(t)
		reconciler := newListenerSetTestReconciler(
			staleListenerSet.DeepCopy(),
			route(names.GetTLSRouteName(cluster), true),
			route(names.GetKonnectivityTLSRouteName(cluster), false),
		)

		message, err := reconciler.ReconcileTLSRoutes(context.Background(), hostedControlPlane, cluster)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(message).To(Equal("konnectivity TLS route not ready"))
		g.Expect(listenerSets(g, reconciler)).To(HaveLen(1))
	})

	t.Run("nothing to delete is fine", func(t *testing.T) {
		g, _, _ := G(t)
		reconciler := newListenerSetTestReconciler(
			route(names.GetTLSRouteName(cluster), true),
			route(names.GetKonnectivityTLSRouteName(cluster), true),
		)

		message, err := reconciler.ReconcileTLSRoutes(context.Background(), hostedControlPlane, cluster)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(message).To(BeEmpty())
	})
}
