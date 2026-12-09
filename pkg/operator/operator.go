// Package operator contains the main entrypoint for the operator.
package operator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"

	cmclient "github.com/cert-manager/cert-manager/pkg/client/clientset/versioned"
	ciliumclient "github.com/cilium/cilium/pkg/k8s/client/clientset/versioned"
	"github.com/go-logr/logr"
	monitoringclient "github.com/prometheus-operator/prometheus-operator/pkg/client/versioned"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/api"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/api/v1alpha1"
	webhookv1alpha1 "github.com/teutonet/cluster-api-provider-hosted-control-plane/api/v1alpha1/webhook"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/hostedcontrolplane"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/operator/etc"
	operatorutil "github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/operator/util"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/operator/util/emit"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/reconcilers/alias"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/reconcilers/etcd_cluster/etcd_client"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/reconcilers/etcd_cluster/s3_client"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/reconcilers/etcd_cluster/volume_stats"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/reconcilers/workload"
	"github.com/teutonet/cluster-api-provider-hosted-control-plane/pkg/util/logging"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.38.0"
	"google.golang.org/grpc/grpclog"
	"k8s.io/client-go/kubernetes"
	capiv2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	gwclient "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned"
)

const (
	hostedControlPlaneControllerName = "hcp-controller"
)

//+kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
//+kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create

func Start(ctx context.Context, version string, operatorConfig etc.Config) (retErr error) {
	ctx = configureLogging(ctx, operatorConfig.LogFormat, operatorConfig.LogLevel)

	scheme, err := hostedcontrolplane.NewScheme()
	if err != nil {
		return fmt.Errorf("failed to create scheme: %w", err)
	}
	options := ctrl.Options{
		Scheme:                        scheme,
		LeaderElectionReleaseOnCancel: true,
		Metrics: server.Options{
			BindAddress:    "0.0.0.0:8080",
			FilterProvider: filters.WithAuthenticationAndAuthorization,
		},
		HealthProbeBindAddress: ":8081",
		WebhookServer: webhook.NewServer(webhook.Options{
			Port:    9443,
			CertDir: operatorConfig.WebhookCertDir,
		}),
	}

	config, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("failed to get Kubernetes client config: %w", err)
	}
	tracingWrapper := func(rt http.RoundTripper) http.RoundTripper {
		return otelhttp.NewTransport(rt)
	}
	config.Wrap(tracingWrapper)

	options.LeaderElection = operatorConfig.LeaderElection
	options.LeaderElectionID = api.GroupName

	mgr, err := ctrl.NewManager(config, options)
	if err != nil {
		return fmt.Errorf("failed to construct manager: %w", err)
	}

	if err := mgr.AddReadyzCheck("webhook", mgr.GetWebhookServer().StartedChecker()); err != nil {
		return fmt.Errorf("failed to create readieness check: %w", err)
	}
	if err := mgr.AddHealthzCheck("webhook", mgr.GetWebhookServer().StartedChecker()); err != nil {
		return fmt.Errorf("failed to create health check: %w", err)
	}

	tracerProvider, err := setupTracerProvider(ctx, hostedControlPlaneControllerName, version)
	if err != nil {
		return err
	}
	defer func() {
		if err := tracerProvider.Shutdown(ctx); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("shutting down trace provider: %w", err))
		}
	}()

	if err := setupControllers(ctx, mgr,
		operatorConfig.MaxConcurrentReconciles,
		operatorConfig.ControllerNamespace,
		operatorConfig.ReconcileFilter,
		operatorConfig.ManagementClusterOIDC,
		operatorutil.GatewayConfig{
			Namespace:  operatorConfig.GatewayNamespace,
			Name:       operatorConfig.GatewayName,
			BaseDomain: operatorConfig.GatewayBaseDomain,
		},
		tracerProvider, tracingWrapper,
	); err != nil {
		return err
	}

	emit.Info(ctx, emit.SinkLogger, nil, "OperatorStarting", "OperatorStart", "Starting operator", "version", version)
	if err := mgr.Start(ctx); err != nil {
		return fmt.Errorf("failed to start manager: %w", err)
	}

	return nil
}

func configureLogging(ctx context.Context, format etc.LogFormat, logLevel slog.Leveler) context.Context {
	var stdoutHandler slog.Handler
	var stderrHandler slog.Handler

	handlerOptions := &slog.HandlerOptions{
		Level: logLevel,
	}

	switch format {
	case etc.JSON:
		stdoutHandler = slog.NewJSONHandler(os.Stdout, handlerOptions)
		stderrHandler = slog.NewJSONHandler(os.Stderr, handlerOptions)
	case etc.TEXT:
		stdoutHandler = slog.NewTextHandler(os.Stdout, handlerOptions)
		stderrHandler = slog.NewTextHandler(os.Stderr, handlerOptions)
	}

	handler := logging.NewTracingLoggingHandler(
		logging.NewDeduplicatingLoggingHandler(
			logging.NewSplittingLoggingHandler(
				stdoutHandler,
				stderrHandler,
			),
		),
	)

	// Disable gRPC logging as it is noisy and we log errors as usual.
	grpclog.SetLoggerV2(grpclog.NewLoggerV2(io.Discard, io.Discard, io.Discard))

	logrLogger := logr.FromSlogHandler(handler)
	log.SetLogger(logrLogger)
	return logr.NewContextWithSlogLogger(logr.NewContext(ctx, logrLogger), slog.New(handler))
}

func setupControllers(
	ctx context.Context,
	mgr manager.Manager,
	maxConcurrentReconciles int,
	controllerNamespace string,
	reconcileFilter string,
	managementClusterOIDC bool,
	gatewayConfig operatorutil.GatewayConfig,
	tracerProvider *trace.TracerProvider,
	tracingWrapper func(rt http.RoundTripper) http.RoundTripper,
) error {
	predicateLogger, err := logr.FromContext(ctx)
	if err != nil {
		return fmt.Errorf("failed to get logger from context: %w", err)
	}
	predicateLogger = predicateLogger.WithValues("controller", hostedControlPlaneControllerName)

	kubernetesClient, err := kubernetes.NewForConfig(mgr.GetConfig())
	if err != nil {
		return fmt.Errorf("failed to create kubernetes client: %w", err)
	}

	managementClusterClient := alias.ManagementClusterClient{
		Interface: kubernetesClient,
	}

	certManagerClient, err := cmclient.NewForConfig(mgr.GetConfig())
	if err != nil {
		return fmt.Errorf("failed to create cert-manager client: %w", err)
	}

	gatewayClient, err := gwclient.NewForConfig(mgr.GetConfig())
	if err != nil {
		return fmt.Errorf("failed to create gateway client: %w", err)
	}

	monitoringClient, err := monitoringclient.NewForConfig(mgr.GetConfig())
	if err != nil {
		return fmt.Errorf("failed to create prometheus operator client: %w", err)
	}

	if err := hostedcontrolplane.NewHostedControlPlaneReconciler(
		client.WithFieldOwner(mgr.GetClient(), hostedControlPlaneControllerName),
		&managementClusterClient,
		certManagerClient,
		gatewayClient,
		monitoringClient,
		func(ctx context.Context) (ciliumclient.Interface, error) {
			return workload.GetCiliumClient(kubernetesClient, mgr.GetConfig())
		},
		func(
			ctx context.Context,
			managementClusterClient *alias.ManagementClusterClient,
			cluster *capiv2.Cluster,
			controllerUsername string,
		) (*alias.WorkloadClusterClient, ciliumclient.Interface, error) {
			return workload.GetWorkloadClusterClient(
				ctx,
				tracingWrapper,
				managementClusterClient,
				cluster,
				controllerUsername,
			)
		},
		func(
			ctx context.Context,
			managementClusterClient *alias.ManagementClusterClient,
			hostedControlPlane *v1alpha1.HostedControlPlane,
			cluster *capiv2.Cluster,
			serverPort int32,
		) (etcd_client.EtcdClient, error) {
			return etcd_client.NewEtcdClient(
				ctx,
				tracerProvider,
				managementClusterClient,
				hostedControlPlane,
				cluster,
				serverPort,
			)
		},
		func(
			ctx context.Context,
			managementClusterClient *alias.ManagementClusterClient,
			hostedControlPlane *v1alpha1.HostedControlPlane,
			cluster *capiv2.Cluster,
		) (s3_client.S3Client, error) {
			return s3_client.NewS3Client(
				ctx,
				tracerProvider,
				managementClusterClient,
				hostedControlPlane,
				cluster,
			)
		},
		volume_stats.NewEtcdVolumeStatsProvider(&managementClusterClient),
		mgr.GetEventRecorder(hostedControlPlaneControllerName),
		controllerNamespace,
		reconcileFilter,
		managementClusterOIDC,
		gatewayConfig,
	).SetupWithManager(mgr, maxConcurrentReconciles, predicateLogger); err != nil {
		return fmt.Errorf("failed to setup controller: %w", err)
	}
	if err := webhookv1alpha1.SetupWebhookWithManager(mgr); err != nil {
		return fmt.Errorf("failed to setup webhook for HostedControlPlane: %w", err)
	}
	return nil
}

func setupTracerProvider(ctx context.Context, serviceName string, version string) (*trace.TracerProvider, error) {
	var exporter trace.SpanExporter
	if _, isSet := os.LookupEnv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"); isSet {
		otlpclient := otlptracegrpc.NewClient()

		var err error
		exporter, err = otlptrace.New(ctx, otlpclient)
		if err != nil {
			return nil, fmt.Errorf("failed to create otlptrace exporter: %w", err)
		}
	} else {
		exporter = &tracetest.NoopExporter{}
	}
	applicationResource, err := newResource(serviceName, version)
	if err != nil {
		return nil, fmt.Errorf("failed to create otlp applicationResource: %w", err)
	}
	tp := trace.NewTracerProvider(
		trace.WithBatcher(exporter),
		trace.WithResource(applicationResource),
	)
	otel.SetTracerProvider(tp)
	return tp, nil
}

func newResource(serviceName string, version string) (*resource.Resource, error) {
	defaultResource := resource.Default()
	serviceResource, err := resource.Merge(
		defaultResource,
		resource.NewWithAttributes(
			defaultResource.SchemaURL(),
			semconv.ServiceName(serviceName),
			semconv.ServiceVersion(version),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to merge resources: %w", err)
	}

	return serviceResource, nil
}
