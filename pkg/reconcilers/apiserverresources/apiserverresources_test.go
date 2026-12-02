package apiserverresources

import (
	"context"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	slices "github.com/samber/lo"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/api/v1alpha1"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/importcycle"
	operatorutil "github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/operator/util"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/operator/util/names"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/reconcilers"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/reconcilers/alias"
	. "github.com/teutonet/cluster-api-provider-hosted-control-plane/test"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	apiserverv1 "k8s.io/apiserver/pkg/apis/apiserver/v1"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/kubernetes/fake"
	konstants "k8s.io/kubernetes/cmd/kubeadm/app/constants"
	"k8s.io/kubernetes/pkg/controller/certificates/rootcacertpublisher"
	capiv2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/yaml"
)

func TestApiServerResourcesReconciler_extractAdditionalVolumesAndMounts(t *testing.T) {
	g, _, _ := G(t)
	reconciler := &apiServerResourcesReconciler{}

	configMapMountName := "custom-config"
	configMapMountPath := "/etc/custom"
	configMapName := "custom-config-map"
	secretMountName := "custom-secret"
	secretMountPath := "/etc/secret"
	secretName := "custom-secret"
	hostedControlPlane := &v1alpha1.HostedControlPlane{
		Spec: v1alpha1.HostedControlPlaneSpec{
			HostedControlPlaneInlineSpec: v1alpha1.HostedControlPlaneInlineSpec{
				Deployment: v1alpha1.HostedControlPlaneDeployment{
					APIServer: v1alpha1.APIServerPod{
						Mounts: map[string]v1alpha1.Mount{
							configMapMountName: {
								Path: configMapMountPath,
								ConfigMap: &corev1.ConfigMapVolumeSource{
									LocalObjectReference: corev1.LocalObjectReference{
										Name: configMapName,
									},
								},
							},
							secretMountName: {
								Path: secretMountPath,
								Secret: &corev1.SecretVolumeSource{
									SecretName: secretName,
								},
							},
						},
					},
				},
			},
		},
	}

	volumes, volumeMounts := reconciler.extractAdditionalVolumesAndMounts(
		hostedControlPlane.Spec.Deployment.APIServer.Mounts,
	)

	g.Expect(volumes).To(HaveLen(2))

	g.Expect(volumeMounts).To(HaveLen(2))

	volumeMap := slices.SliceToMap(volumes,
		func(vol *corev1ac.VolumeApplyConfiguration) (string, *corev1ac.VolumeApplyConfiguration) {
			return *vol.Name, vol
		},
	)

	mountMap := slices.SliceToMap(volumeMounts,
		func(mount *corev1ac.VolumeMountApplyConfiguration) (string, *corev1ac.VolumeMountApplyConfiguration) {
			return *mount.Name, mount
		},
	)

	configVolume, exists := volumeMap[configMapMountName]
	g.Expect(exists).To(BeTrue())

	g.Expect(configVolume.ConfigMap).NotTo(BeNil())
	g.Expect(*configVolume.ConfigMap.Name).To(Equal(configMapName))

	configMount, exists := mountMap[configMapMountName]
	g.Expect(exists).To(BeTrue())

	g.Expect(*configMount.MountPath).To(Equal(configMapMountPath))

	secretVolume, exists := volumeMap[secretMountName]
	g.Expect(exists).To(BeTrue())

	g.Expect(secretVolume.Secret).NotTo(BeNil())
	g.Expect(*secretVolume.Secret.SecretName).To(Equal(secretName))

	secretMount, exists := mountMap[secretMountName]
	g.Expect(exists).To(BeTrue())

	g.Expect(secretMount).NotTo(BeNil())
	g.Expect(*secretMount.MountPath).To(Equal(secretMountPath))
}

func TestApiServerResourcesReconciler_ResourceLifecycle_MountConfiguration(t *testing.T) {
	reconciler := &apiServerResourcesReconciler{}

	tests := []struct {
		name                string
		mounts              map[string]v1alpha1.Mount
		expectedVolumeCount int
		expectedMountCount  int
		description         string
	}{
		{
			name:                "empty mounts - should handle gracefully",
			mounts:              map[string]v1alpha1.Mount{},
			expectedVolumeCount: 0,
			expectedMountCount:  0,
			description:         "Empty mount configuration should not create volumes",
		},
		{
			name: "mixed mount types - should handle all types",
			mounts: map[string]v1alpha1.Mount{
				"config-mount": {
					Path: "/etc/config",
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "my-config",
						},
					},
				},
				"secret-mount": {
					Path: "/etc/secret",
					Secret: &corev1.SecretVolumeSource{
						SecretName: "my-secret",
					},
				},
			},
			expectedVolumeCount: 2,
			expectedMountCount:  2,
			description:         "Should handle ConfigMap and Secret mount types correctly",
		},
		{
			name: "mount with invalid path - should still extract resources",
			mounts: map[string]v1alpha1.Mount{
				"weird-mount": {
					Path: "", // Empty path
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "config",
						},
					},
				},
			},
			expectedVolumeCount: 1,
			expectedMountCount:  1,
			description:         "Should handle mounts with invalid paths without failing",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g, _, _ := G(t)
			volumes, mounts := reconciler.extractAdditionalVolumesAndMounts(tt.mounts)

			g.Expect(volumes).To(HaveLen(tt.expectedVolumeCount))

			g.Expect(mounts).To(HaveLen(tt.expectedMountCount))

			g.Expect(volumes).To(HaveLen(len(mounts)))

			volumeNames := make(map[string]bool)
			for _, vol := range volumes {
				volumeNames[*vol.Name] = true
			}

			for _, mount := range mounts {
				g.Expect(volumeNames).To(HaveKey(*mount.Name))
			}
		})
	}
}

func TestReconcileAuthenticationConfig_StableOIDCProviderOrder(t *testing.T) {
	g, _, _ := G(t)

	ctx := context.Background()
	namespace := "test-ns"

	fakeClient := fake.NewClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      rootcacertpublisher.RootCACertConfigMapName,
		},
		Data: map[string]string{
			konstants.CACertName: "fake-root-ca-cert",
		},
	})

	r := &apiServerResourcesReconciler{
		ManagementResourceReconciler: reconcilers.ManagementResourceReconciler{
			ManagementClusterClient: &alias.ManagementClusterClient{Interface: fakeClient},
		},
		authenticationConfigFileName: "config.yaml",
		managementClusterOIDC:        true,
	}

	hcp := &v1alpha1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "test-hcp", UID: "test-uid"},
		Spec: v1alpha1.HostedControlPlaneSpec{
			Version: "1.32.0",
			HostedControlPlaneInlineSpec: v1alpha1.HostedControlPlaneInlineSpec{
				OIDCProviders: map[string]v1alpha1.OIDCProvider{
					"https://provider-a.example.com": {
						CertificateAuthority: "ca-a",
						ClaimMappings: v1alpha1.OIDCClaimMappings{
							Username: "claims.sub",
							Groups:   "claims.groups",
						},
						Audiences: []string{"aud-a"},
					},
					"https://provider-b.example.com": {
						CertificateAuthority: "ca-b",
						ClaimMappings:        v1alpha1.OIDCClaimMappings{Username: "claims.sub"},
						Audiences:            []string{"aud-b1", "aud-b2"},
					},
					"https://provider-c.example.com": {
						CertificateAuthority: "ca-c",
						ClaimMappings:        v1alpha1.OIDCClaimMappings{Username: `"prefix:" + claims.sub`},
						Audiences:            []string{"aud-c"},
						ClaimValidationRules: []v1alpha1.OIDCClaimValidationRule{
							{Expression: "claims.iss == 'https://provider-c.example.com'", Message: "issuer mismatch"},
						},
					},
					"https://provider-d.example.com": {
						CertificateAuthority: "ca-d",
						ClaimMappings:        v1alpha1.OIDCClaimMappings{Username: "claims.email"},
						Audiences:            []string{"aud-d"},
					},
					"https://provider-e.example.com": {
						CertificateAuthority: "ca-e",
						ClaimMappings:        v1alpha1.OIDCClaimMappings{Username: "claims.sub"},
						Audiences:            []string{"aud-e"},
					},
				},
			},
		},
	}

	cluster := &capiv2.Cluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "test-cluster"},
	}

	configMapName := names.GetAuthenticationConfigMapName(cluster)

	reconcileAndGetYAML := func(g Gomega) string {
		g.Expect(r.reconcileAuthenticationConfig(ctx, hcp, cluster)).To(Succeed())
		cm, err := fakeClient.CoreV1().ConfigMaps(namespace).Get(ctx, configMapName, metav1.GetOptions{})
		g.Expect(err).NotTo(HaveOccurred())
		return cm.Data[r.authenticationConfigFileName]
	}

	firstYAML := reconcileAndGetYAML(g)

	for range 50 {
		g.Expect(reconcileAndGetYAML(g)).To(Equal(firstYAML))
	}
}

func TestReconcileAuthenticationConfig_ManagementClusterOIDC(t *testing.T) {
	namespace := "test-ns"
	customIssuer := "https://sso.example.com"

	hcp := &v1alpha1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "test-hcp", UID: "test-uid"},
		Spec: v1alpha1.HostedControlPlaneSpec{
			Version: "1.35.0",
			HostedControlPlaneInlineSpec: v1alpha1.HostedControlPlaneInlineSpec{
				OIDCProviders: map[string]v1alpha1.OIDCProvider{
					customIssuer: {
						ClaimMappings: v1alpha1.OIDCClaimMappings{Username: "claims.email"},
						Audiences:     []string{"my-cluster"},
					},
				},
			},
		},
	}
	cluster := &capiv2.Cluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "test-cluster"},
	}
	rootCAConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      rootcacertpublisher.RootCACertConfigMapName,
		},
		Data: map[string]string{
			konstants.CACertName: "fake-root-ca-cert",
		},
	}

	tests := []struct {
		name                  string
		managementClusterOIDC bool
		withoutOIDCProviders  bool
		objects               []runtime.Object
		expectedIssuers       []string
	}{
		{
			name:                  "enabled adds the management cluster issuer",
			managementClusterOIDC: true,
			objects:               []runtime.Object{rootCAConfigMap},
			expectedIssuers:       []string{importcycle.LocalClusterOIDCEndpoint, customIssuer},
		},
		{
			name:                  "disabled only keeps the configured issuers and does not need the root CA",
			managementClusterOIDC: false,
			expectedIssuers:       []string{customIssuer},
		},
		{
			name:                  "disabled without configured issuers renders an empty jwt list",
			managementClusterOIDC: false,
			withoutOIDCProviders:  true,
			expectedIssuers:       []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g, _, _ := G(t)
			ctx := context.Background()
			fakeClient := fake.NewClientset(tt.objects...)

			r := &apiServerResourcesReconciler{
				ManagementResourceReconciler: reconcilers.ManagementResourceReconciler{
					ManagementClusterClient: &alias.ManagementClusterClient{Interface: fakeClient},
				},
				authenticationConfigFileName: "config.yaml",
				managementClusterOIDC:        tt.managementClusterOIDC,
			}

			hostedControlPlane := hcp.DeepCopy()
			if tt.withoutOIDCProviders {
				hostedControlPlane.Spec.OIDCProviders = nil
			}

			g.Expect(r.reconcileAuthenticationConfig(ctx, hostedControlPlane, cluster)).To(Succeed())

			cm, err := fakeClient.CoreV1().ConfigMaps(namespace).
				Get(ctx, names.GetAuthenticationConfigMapName(cluster), metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())

			authConfig := &apiserverv1.AuthenticationConfiguration{}
			g.Expect(yaml.Unmarshal([]byte(cm.Data[r.authenticationConfigFileName]), authConfig)).To(Succeed())
			g.Expect(slices.Map(authConfig.JWT, func(jwt apiserverv1.JWTAuthenticator, _ int) string {
				return jwt.Issuer.URL
			})).To(Equal(tt.expectedIssuers))
		})
	}
}

func TestBuildKonnectivityServerArgs_Keepalive(t *testing.T) {
	g, ctx, _ := G(t)
	reconciler := &apiServerResourcesReconciler{}

	args := reconciler.buildKonnectivityServerArgs(
		ctx,
		&v1alpha1.HostedControlPlane{},
		corev1ac.VolumeMount().WithMountPath("/pki"),
		corev1ac.VolumeMount().WithMountPath("/kube"),
		corev1ac.VolumeMount().WithMountPath("/uds"),
		corev1ac.ContainerPort().WithContainerPort(8132),
		corev1ac.ContainerPort().WithContainerPort(8133),
		corev1ac.ContainerPort().WithContainerPort(8134),
	)

	g.Expect(args).To(ContainElement("--keepalive-time=10s"))
}

func TestBuildKonnectivityServerArgs_ServerCount(t *testing.T) {
	tests := []struct {
		name     string
		replicas *int32
		expected string
	}{
		{name: "defaults to the default replica count", expected: "--server-count=2"},
		{name: "follows spec.replicas", replicas: new(int32(3)), expected: "--server-count=3"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g, ctx, _ := G(t)
			reconciler := &apiServerResourcesReconciler{}
			hostedControlPlane := &v1alpha1.HostedControlPlane{}
			hostedControlPlane.Spec.Replicas = tt.replicas

			args := reconciler.buildKonnectivityServerArgs(
				ctx,
				hostedControlPlane,
				corev1ac.VolumeMount().WithMountPath("/pki"),
				corev1ac.VolumeMount().WithMountPath("/kube"),
				corev1ac.VolumeMount().WithMountPath("/uds"),
				corev1ac.ContainerPort().WithContainerPort(8132),
				corev1ac.ContainerPort().WithContainerPort(8133),
				corev1ac.ContainerPort().WithContainerPort(8134),
			)

			g.Expect(args).To(ContainElement(tt.expected))
		})
	}
}

func TestBuildAPIServerArgs_ShutdownDelay(t *testing.T) {
	const flag = "--shutdown-delay-duration"

	tests := []struct {
		name     string
		userArgs map[string]v1alpha1.ArgValue
		expected string
	}{
		{name: "delays the listener shutdown by default", expected: flag + "=10s"},
		{
			name:     "keeps a user supplied delay",
			userArgs: map[string]v1alpha1.ArgValue{"shutdown-delay-duration": {"0s"}},
			expected: flag + "=0s",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g, ctx, _ := G(t)
			reconciler := &apiServerResourcesReconciler{}
			hostedControlPlane := &v1alpha1.HostedControlPlane{}
			hostedControlPlane.Spec.Deployment.APIServer.Args = tt.userArgs
			cluster := &capiv2.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: "test-ns", Name: "test-cluster"}}

			args := reconciler.buildAPIServerArgs(
				ctx,
				hostedControlPlane,
				cluster,
				corev1ac.VolumeMount().WithMountPath("/pki"),
				corev1ac.VolumeMount().WithMountPath("/egress"),
				nil,
				corev1ac.VolumeMount().WithMountPath("/authn"),
				corev1ac.ContainerPort().WithContainerPort(6443),
			)

			shutdownDelayArgs := slices.Filter(args, func(arg string, _ int) bool {
				return strings.HasPrefix(arg, flag)
			})
			g.Expect(shutdownDelayArgs).To(ConsistOf(tt.expected))
		})
	}
}

func TestReconcileApiServerService_KonnectivityServicePublishesNotReadyAddresses(t *testing.T) {
	g, ctx, _ := G(t)

	namespace := "test-ns"
	fakeClient := fake.NewClientset()
	r := &apiServerResourcesReconciler{
		ManagementResourceReconciler: reconcilers.ManagementResourceReconciler{
			ManagementClusterClient: &alias.ManagementClusterClient{Interface: fakeClient},
		},
		apiServerServicePort:           443,
		apiServerServiceLegacyPortName: "legacy-api",
		konnectivityServicePort:        8132,
		componentAPIServer:             "api-server",
		apiContainerPortName:           intstr.FromString("api"),
		konnectivityContainerPortName:  intstr.FromString("konnectivity"),
	}
	hostedControlPlane := &v1alpha1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "test-hcp", UID: "test-uid"},
	}
	cluster := &capiv2.Cluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "test-cluster"},
	}

	notReadyReason, err := r.ReconcileApiServerService(ctx, hostedControlPlane, cluster)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(notReadyReason).To(Equal("Api Server Service is waiting on its IP"))

	konnectivityService, err := fakeClient.CoreV1().Services(namespace).
		Get(ctx, names.GetKonnectivityServiceName(cluster), metav1.GetOptions{})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(konnectivityService.Spec.ClusterIP).To(Equal(corev1.ClusterIPNone))
	g.Expect(konnectivityService.Spec.PublishNotReadyAddresses).To(BeTrue())
	g.Expect(konnectivityService.Spec.Selector).To(Equal(names.GetControlPlaneLabels(cluster, "api-server")))
	g.Expect(konnectivityService.Spec.Ports).To(ConsistOf(
		HaveField("Port", int32(8132)),
	))
}

func TestBuildAPIServerArgs_ServiceAccountIssuers(t *testing.T) {
	const (
		issuerFlag    = "--service-account-issuer="
		audiencesFlag = "--api-audiences="
		jwksURIFlag   = "--service-account-jwks-uri="
		external      = "https://api.example.com:443"
		legacy        = "https://kubernetes.default.svc"
	)

	tests := []struct {
		name              string
		userArgs          map[string]v1alpha1.ArgValue
		expectedIssuers   []string
		expectedAudiences string
		expectedJWKSURI   string
	}{
		{
			name:              "defaults to the external url and the legacy url",
			expectedIssuers:   []string{external, legacy},
			expectedAudiences: external + "," + legacy,
			expectedJWKSURI:   external + "/openid/v1/jwks",
		},
		{
			name:     "a single user issuer is put in front",
			userArgs: map[string]v1alpha1.ArgValue{"service-account-issuer": {"https://issuer.example.com"}},
			expectedIssuers: []string{
				"https://issuer.example.com", external, legacy,
			},
			expectedAudiences: "https://issuer.example.com," + external + "," + legacy,
			expectedJWKSURI:   external + "/openid/v1/jwks",
		},
		{
			name: "several user issuers keep their order and are put in front",
			userArgs: map[string]v1alpha1.ArgValue{
				"service-account-issuer": {"https://z.example.com", "https://a.example.com"},
			},
			expectedIssuers: []string{
				"https://z.example.com", "https://a.example.com", external, legacy,
			},
			expectedAudiences: "https://z.example.com,https://a.example.com," + external + "," + legacy,
			expectedJWKSURI:   external + "/openid/v1/jwks",
		},
		{
			name: "user audiences and jwks uri win",
			userArgs: map[string]v1alpha1.ArgValue{
				"service-account-issuer":   {"https://issuer.example.com"},
				"api-audiences":            {"custom"},
				"service-account-jwks-uri": {"https://issuer.example.com/openid/v1/jwks"},
			},
			expectedIssuers:   []string{"https://issuer.example.com", external, legacy},
			expectedAudiences: "custom",
			expectedJWKSURI:   "https://issuer.example.com/openid/v1/jwks",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g, ctx, _ := G(t)
			reconciler := &apiServerResourcesReconciler{}
			hostedControlPlane := &v1alpha1.HostedControlPlane{}
			hostedControlPlane.Spec.Deployment.APIServer.Args = tt.userArgs
			cluster := &capiv2.Cluster{
				ObjectMeta: metav1.ObjectMeta{Namespace: "test-ns", Name: "test-cluster"},
				Spec: capiv2.ClusterSpec{
					ControlPlaneEndpoint: capiv2.APIEndpoint{Host: "api.example.com", Port: 443},
				},
			}

			args := reconciler.buildAPIServerArgs(
				ctx,
				hostedControlPlane,
				cluster,
				corev1ac.VolumeMount().WithMountPath("/pki"),
				corev1ac.VolumeMount().WithMountPath("/egress"),
				nil,
				corev1ac.VolumeMount().WithMountPath("/authn"),
				corev1ac.ContainerPort().WithContainerPort(6443),
			)

			withPrefix := func(prefix string) []string {
				return slices.FilterMap(args, func(arg string, _ int) (string, bool) {
					return strings.CutPrefix(arg, prefix)
				})
			}
			g.Expect(withPrefix(issuerFlag)).To(Equal(tt.expectedIssuers))
			g.Expect(withPrefix(audiencesFlag)).To(ConsistOf(tt.expectedAudiences))
			g.Expect(withPrefix(jwksURIFlag)).To(ConsistOf(tt.expectedJWKSURI))
		})
	}
}

func TestLoadBalancerIP(t *testing.T) {
	ingress := func(ip string, hostname string) corev1.LoadBalancerIngress {
		return corev1.LoadBalancerIngress{IP: ip, Hostname: hostname}
	}

	tests := []struct {
		name     string
		ingress  []corev1.LoadBalancerIngress
		expected string
		wantErr  bool
	}{
		{name: "ip", ingress: []corev1.LoadBalancerIngress{ingress("192.0.2.10", "")}, expected: "192.0.2.10"},
		{
			name:     "nip.io hostname",
			ingress:  []corev1.LoadBalancerIngress{ingress("", "192.0.2.10.nip.io")},
			expected: "192.0.2.10",
		},
		{name: "other hostname", ingress: []corev1.LoadBalancerIngress{ingress("", "lb.example.com")}, wantErr: true},
		{name: "malformed ip", ingress: []corev1.LoadBalancerIngress{ingress("999.1.1.1", "")}, wantErr: true},
		{name: "no ingress", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g, _, _ := G(t)
			service := &corev1.Service{Status: corev1.ServiceStatus{
				LoadBalancer: corev1.LoadBalancerStatus{Ingress: tt.ingress},
			}}

			ip, err := loadBalancerIP(service)

			if tt.wantErr {
				g.Expect(err).To(MatchError(operatorutil.ErrNoIPAddress))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(ip).To(Equal(tt.expected))
		})
	}
}
