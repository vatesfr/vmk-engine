package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/go-logr/logr"
	"github.com/spf13/cobra"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/vatesfr/vmk-engine/pkg/components/cluster_manager"
	"github.com/vatesfr/vmk-engine/pkg/components/cluster_upgrader"
	eventmanager "github.com/vatesfr/vmk-engine/pkg/components/event_manager"
	"github.com/vatesfr/vmk-engine/pkg/components/management_kubernetes_client"
	versionmanager "github.com/vatesfr/vmk-engine/pkg/components/version_manager"
	"github.com/vatesfr/vmk-engine/pkg/components/webserver"
	"github.com/vatesfr/vmk-engine/pkg/components/webserver/middlewares"
	"github.com/vatesfr/vmk-engine/pkg/components/workload_kubernetes_client"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/homedir"
)

const (
	kubeClientKubeconfig = "kubeconfig"
	apiKeyEnvVar         = "VMK_ENGINE_API_KEY" //nolint:gosec // environment variable name, not a credential
)

func main() {
	// Route controller-runtime logs (e.g. API warnings) through slog instead of its stack-trace fallback.
	ctrllog.SetLogger(logr.FromSlogHandler(slog.Default().Handler()))
	if err := newRootCommand().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type options struct {
	kubeClient string
	kubeconfig string
	namespace  string
	address    string
	port       uint16
	swaggerUI  string
	noAPIKey   bool
	tlsCert    string
	tlsKey     string
	noTLS      bool
}

func newRootCommand() *cobra.Command {
	opts := options{
		kubeClient: kubeClientKubeconfig,
		kubeconfig: filepath.Join(homedir.HomeDir(), ".kube", "config"),
		namespace:  "default",
		address:    "0.0.0.0",
		port:       8080,
		swaggerUI:  webserver.SwaggerUIStoplight,
	}

	cmd := &cobra.Command{
		Use:           "http_server",
		Short:         "Expose Cluster API resources over HTTP",
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
		PreRunE: func(_ *cobra.Command, _ []string) error {
			return opts.validate()
		},
		RunE: func(_ *cobra.Command, _ []string) error {
			return run(opts)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&opts.kubeClient, "kube-client", opts.kubeClient, "Kubernetes client configuration: kubeconfig or in-cluster")
	flags.StringVar(&opts.kubeconfig, "kubeconfig", opts.kubeconfig, "absolute path to the kubeconfig file (with --kube-client=kubeconfig)")
	flags.StringVarP(&opts.namespace, "namespace", "n", opts.namespace, "Kubernetes namespace containing the Cluster API resources")
	flags.StringVar(&opts.address, "address", opts.address, "address on which the HTTP server listens")
	flags.Uint16VarP(&opts.port, "port", "p", opts.port, "port on which the HTTP server listens")
	flags.StringVar(&opts.swaggerUI, "swagger-ui", opts.swaggerUI, "OpenAPI UI: swagger, stoplight or disabled")
	flags.BoolVar(&opts.noAPIKey, "no-api-key", opts.noAPIKey,
		"serve the /kubernetes routes without authentication instead of requiring "+apiKeyEnvVar)
	flags.StringVar(&opts.tlsCert, "tls-cert-file", opts.tlsCert, "PEM certificate served over HTTPS, reloaded when it changes (with --tls-key-file)")
	flags.StringVar(&opts.tlsKey, "tls-key-file", opts.tlsKey, "PEM private key of --tls-cert-file")
	flags.BoolVar(&opts.noTLS, "no-tls", opts.noTLS, "serve plain HTTP instead of requiring --tls-cert-file and --tls-key-file")

	return cmd
}

func (o options) validate() error {
	if o.kubeClient != kubeClientKubeconfig && o.kubeClient != "in-cluster" {
		return fmt.Errorf("invalid --kube-client %q: must be kubeconfig or in-cluster", o.kubeClient)
	}
	if o.kubeClient == kubeClientKubeconfig && o.kubeconfig == "" {
		return fmt.Errorf("--kubeconfig must not be empty when --kube-client=kubeconfig")
	}
	if o.namespace == "" {
		return fmt.Errorf("--namespace must not be empty")
	}
	if o.address == "" {
		return fmt.Errorf("--address must not be empty")
	}
	if o.port == 0 {
		return fmt.Errorf("--port must be greater than zero")
	}
	if !webserver.IsSwaggerUI(o.swaggerUI) {
		return fmt.Errorf("invalid --swagger-ui %q: must be swagger, stoplight or disabled", o.swaggerUI)
	}
	if o.noTLS {
		if o.tlsCert != "" || o.tlsKey != "" {
			return fmt.Errorf("--no-tls cannot be used with --tls-cert-file or --tls-key-file")
		}
	} else if o.tlsCert == "" || o.tlsKey == "" {
		return fmt.Errorf("--tls-cert-file and --tls-key-file are required (use --no-tls to serve plain HTTP)")
	}

	return nil
}

func run(opts options) error {
	apiKey, err := loadAPIKey(opts.noAPIKey)
	if err != nil {
		return err
	}
	if opts.noTLS {
		slog.Warn("--no-tls is set: the API, API key included, is served over plain HTTP")
	} else if _, err := tls.LoadX509KeyPair(opts.tlsCert, opts.tlsKey); err != nil {
		// Fail before the Kubernetes caches sync rather than once the server starts.
		return fmt.Errorf("load TLS certificate: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	restConfig, scheme, err := buildRestConfig(opts.kubeClient, opts.kubeconfig)
	if err != nil {
		return err
	}

	k8sClient, err := newK8sClient(restConfig, scheme)
	if err != nil {
		return err
	}

	informerCache, err := newInformerCache(restConfig, scheme, opts.namespace)
	if err != nil {
		return err
	}
	if err := management_kubernetes_client.RegisterIndexes(ctx, informerCache); err != nil {
		return fmt.Errorf("register UUID indexers: %w", err)
	}
	go func() {
		if err := informerCache.Start(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "informer cache stopped: %v\n", err)
		}
	}()
	if !informerCache.WaitForCacheSync(ctx) {
		return fmt.Errorf("informer cache failed to sync")
	}

	k8sClusterClient := management_kubernetes_client.NewClusterClient(k8sClient, informerCache, opts.namespace)
	k8sSecretClient := management_kubernetes_client.NewSecretClient(informerCache, opts.namespace)
	k8sMachineClient := management_kubernetes_client.NewMachineClient(k8sClient, informerCache, opts.namespace)
	k8sConfigMapClient := management_kubernetes_client.NewConfigMapClient(k8sClient, opts.namespace)
	workloadClient := workload_kubernetes_client.NewWorkloadClient(k8sSecretClient)
	versionManager := versionmanager.NewVersionManager()
	clusterUpgrader := cluster_upgrader.NewClusterUpgrader(ctx, k8sClusterClient, versionManager)
	defer clusterUpgrader.Stop()
	clusterManager := cluster_manager.NewClusterManager(
		k8sClusterClient, k8sSecretClient, k8sMachineClient, k8sConfigMapClient, versionManager,
		workloadClient,
	)
	eventManager := eventmanager.NewEventManager()
	nodeWatcher := workload_kubernetes_client.NewNodeWatcher(ctx, k8sSecretClient)
	stopEvents, err := eventManager.Start(ctx, management_kubernetes_client.NewEventClient(informerCache, opts.namespace, nodeWatcher))
	if err != nil {
		return fmt.Errorf("observe Kubernetes events: %w", err)
	}
	defer stopEvents()

	if err := clusterUpgrader.ResumeClusterUpgrades(ctx); err != nil {
		return fmt.Errorf("resume cluster upgrades: %w", err)
	}

	httpServer := webserver.HttpServer{
		Address:     opts.address,
		Port:        opts.port,
		SwaggerUI:   opts.swaggerUI,
		APIKey:      apiKey,
		TLSCertFile: opts.tlsCert,
		TLSKeyFile:  opts.tlsKey,
	}
	if err := httpServer.Run(ctx, clusterManager, clusterUpgrader, versionManager, eventManager); err != nil {
		return fmt.Errorf("run HTTP server: %w", err)
	}

	return nil
}

// loadAPIKey reads the API key once at startup. It is mandatory unless
// --no-api-key explicitly disables authentication.
func loadAPIKey(noAPIKey bool) (*middlewares.APIKey, error) {
	value := os.Getenv(apiKeyEnvVar)
	if noAPIKey {
		if value != "" {
			return nil, fmt.Errorf("--no-api-key cannot be used when %s is set", apiKeyEnvVar)
		}
		slog.Warn("--no-api-key is set: /kubernetes routes are served without authentication")
		return nil, nil
	}
	apiKey, err := middlewares.NewAPIKey(value)
	if err != nil {
		return nil, fmt.Errorf("invalid %s (use --no-api-key to disable authentication): %w", apiKeyEnvVar, err)
	}
	return apiKey, nil
}

func buildRestConfig(clientType, kubeconfig string) (*rest.Config, *runtime.Scheme, error) {
	var (
		config *rest.Config
		err    error
	)
	if clientType == "in-cluster" {
		config, err = rest.InClusterConfig()
	} else {
		config, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("build Kubernetes %s config: %w", clientType, err)
	}

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return nil, nil, fmt.Errorf("register Kubernetes types: %w", err)
	}
	if err := clusterv1.AddToScheme(scheme); err != nil {
		return nil, nil, fmt.Errorf("register Cluster API types: %w", err)
	}

	return config, scheme, nil
}

func newK8sClient(config *rest.Config, scheme *runtime.Scheme) (client.Client, error) {
	k8sClient, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("create Cluster API client: %w", err)
	}
	return k8sClient, nil
}

func newInformerCache(config *rest.Config, scheme *runtime.Scheme, namespace string) (cache.Cache, error) {
	informerCache, err := cache.New(config, cache.Options{
		Scheme: scheme,
		DefaultNamespaces: map[string]cache.Config{
			namespace: {},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("create informer cache: %w", err)
	}
	return informerCache, nil
}
