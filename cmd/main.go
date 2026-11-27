/*
 * This file is part of the KubeVirt project
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 * Copyright The KubeVirt Authors.
 *
 */

package main

import (
	"crypto/tls"
	"flag"
	"os"
	"strconv"
	"strings"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apiserver/pkg/server/dynamiccertificates"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	cliflag "k8s.io/component-base/cli/flag"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"kubevirt.io/client-go/kubecli"

	"kubevirt.io/virt-template/internal/controller"
	"kubevirt.io/virt-template/internal/metricsauth"
	"kubevirt.io/virt-template/internal/scheme"
	webhookv1alpha1 "kubevirt.io/virt-template/internal/webhook/v1alpha1"
	webhookv1beta1 "kubevirt.io/virt-template/internal/webhook/v1beta1"
	// +kubebuilder:scaffold:imports
)

//nolint:funlen
func main() {
	setupLog := ctrl.Log.WithName("setup")

	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var cipherSuites string
	var minTLSVersion string
	var tlsCurvePreferences string
	var metricsClientCAConfigMap, metricsAllowedClientCN string
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.StringVar(&metricsClientCAConfigMap, "metrics-client-ca-configmap", "",
		"<namespace>/<name> of a ConfigMap whose 'client-ca-file' key holds the CA for metrics client certificates. "+
			"If set, clients with a certificate from this CA and the common name from --metrics-allowed-client-cn "+
			"are allowed without calling the API server. Clients without a certificate still use a bearer token, "+
			"clients with a certificate that does not verify are rejected.")
	flag.StringVar(&metricsAllowedClientCN, "metrics-allowed-client-cn", "",
		"The common name of the metrics client certificate to allow, e.g. "+
			"system:serviceaccount:openshift-monitoring:prometheus-k8s.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")

	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)

	flag.StringVar(&cipherSuites, "tls-cipher-suites", "",
		"Comma-separated list of cipher suites for the server. "+
			"If omitted, the default Go cipher suites will be used. \n"+
			"Preferred values: "+strings.Join(cliflag.PreferredTLSCipherNames(), ", ")+". \n"+
			"Insecure values: "+strings.Join(cliflag.InsecureTLSCipherNames(), ", ")+".")
	flag.StringVar(&minTLSVersion, "tls-min-version", "",
		"Minimum TLS version supported. "+
			"Possible values: "+strings.Join(cliflag.TLSPossibleVersions(), ", "))
	flag.StringVar(&tlsCurvePreferences, "tls-curve-preferences", "",
		"Comma-separated list of numeric Go crypto/tls CurveID values, "+
			"as the allowed key exchange mechanisms for the server. "+
			"The supported values depend on the Go version used. "+
			"See https://pkg.go.dev/crypto/tls#CurveID for values supported for each Go version. "+
			"The order of the list is ignored, and key exchange mechanisms are chosen "+
			"by Go from this list using an internal preference order. "+
			"If omitted, the default Go curves will be used.")
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("Disabling HTTP/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	tlsOpts = appendCipherSuites(setupLog, tlsOpts, cipherSuites)
	tlsOpts = appendMinTLSVersion(setupLog, tlsOpts, minTLSVersion)
	tlsOpts = appendTLSCurvePreferences(setupLog, tlsOpts, tlsCurvePreferences)
	clientCANamespace, clientCAName := parseMetricsClientCAFlags(setupLog,
		metricsClientCAConfigMap, metricsAllowedClientCN, secureMetrics && metricsAddr != "0")

	webhookServer := newWebhookServer(setupLog, tlsOpts, webhookCertPath, webhookCertName, webhookCertKey)

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	cfg := ctrl.GetConfigOrDie()
	clientCA := newMetricsClientCA(setupLog, cfg, clientCANamespace, clientCAName, metricsAllowedClientCN,
		&metricsServerOptions)

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if metricsCertPath != "" {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	discoveryClient := discovery.NewDiscoveryClientForConfigOrDie(cfg)
	cacheByObject, clientDisableFor := controller.ExternalCRDCacheConfig(discoveryClient)

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 scheme.New(),
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "61e1d0f4.kubevirt.io",
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
		Cache: cache.Options{
			ReaderFailOnMissingInformer: true,
			DefaultTransform:            cache.TransformStripManagedFields(),
			ByObject:                    cacheByObject,
		},
		Client: client.Options{
			Cache: &client.CacheOptions{
				DisableFor: clientDisableFor,
			},
		},
	})
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	if clientCA != nil {
		if err = mgr.Add(metricsauth.ClientCARunnable(clientCA.Run)); err != nil {
			setupLog.Error(err, "Failed to add the metrics client CA controller")
			os.Exit(1)
		}
	}

	virtClient, err := kubecli.GetKubevirtClientFromRESTConfig(mgr.GetConfig())
	if err != nil {
		setupLog.Error(err, "Failed to create virtClient")
		os.Exit(1)
	}

	if err := (&controller.VirtualMachineTemplateReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "VirtualMachineTemplate")
		os.Exit(1)
	}

	if err := mgr.Add(&controller.VMTRAvailabilityController{
		Manager:         mgr,
		VirtClient:      virtClient,
		DiscoveryClient: discoveryClient,
	}); err != nil {
		setupLog.Error(err, "Failed to add VMTR availability controller")
		os.Exit(1)
	}
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		setupWebhooks(setupLog, mgr)
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("Starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "Failed to run manager")
		os.Exit(1)
	}
}

func newWebhookServer(setupLog logr.Logger, tlsOpts []func(*tls.Config), certPath, certName, certKey string,
) webhook.Server {
	webhookServerOptions := webhook.Options{
		TLSOpts: tlsOpts,
	}

	if certPath != "" {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", certPath, "webhook-cert-name", certName, "webhook-cert-key", certKey)

		webhookServerOptions.CertDir = certPath
		webhookServerOptions.CertName = certName
		webhookServerOptions.KeyName = certKey
	}

	return webhook.NewServer(webhookServerOptions)
}

func setupWebhooks(setupLog logr.Logger, mgr ctrl.Manager) {
	if err := webhookv1alpha1.SetupVirtualMachineTemplateWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create webhook", "webhook", "VirtualMachineTemplate v1alpha1")
		os.Exit(1)
	}
	if err := webhookv1beta1.SetupVirtualMachineTemplateWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create webhook", "webhook", "VirtualMachineTemplate v1beta1")
		os.Exit(1)
	}
}

func appendCipherSuites(setupLog logr.Logger, tlsOpts []func(*tls.Config), cipherSuites string) []func(*tls.Config) {
	if cipherSuites == "" {
		return tlsOpts
	}

	split := strings.Split(cipherSuites, ",")
	cipherSuiteIDs, err := cliflag.TLSCipherSuites(split)
	if err != nil {
		setupLog.Error(err, "failed to parse TLS cipher suites")
		os.Exit(1)
	}

	setCipherSuites := func(c *tls.Config) {
		setupLog.Info("setting tls cipher suites to " + strings.Join(split, ", "))
		c.CipherSuites = cipherSuiteIDs
	}
	return append(tlsOpts, setCipherSuites)
}

func appendMinTLSVersion(setupLog logr.Logger, tlsOpts []func(*tls.Config), minTLSVersion string) []func(*tls.Config) {
	if minTLSVersion == "" {
		return tlsOpts
	}

	minTLSVersionID, err := cliflag.TLSVersion(minTLSVersion)
	if err != nil {
		setupLog.Error(err, "failed to parse TLS min version")
		os.Exit(1)
	}

	setMinTLSVersion := func(c *tls.Config) {
		setupLog.Info("setting tls min version to " + minTLSVersion)
		c.MinVersion = minTLSVersionID
	}
	return append(tlsOpts, setMinTLSVersion)
}

func appendTLSCurvePreferences(
	setupLog logr.Logger, tlsOpts []func(*tls.Config), tlsCurvePreferences string,
) []func(*tls.Config) {
	if tlsCurvePreferences == "" {
		return tlsOpts
	}

	split := strings.Split(tlsCurvePreferences, ",")
	curveIDs := make([]int32, 0, len(split))
	for _, s := range split {
		id, err := strconv.ParseInt(strings.TrimSpace(s), 10, 32)
		if err != nil {
			setupLog.Error(err, "failed to parse TLS curve preferences")
			os.Exit(1)
		}
		curveIDs = append(curveIDs, int32(id))
	}

	curvePreferences, err := cliflag.TLSCurvePreferences(curveIDs)
	if err != nil {
		setupLog.Error(err, "invalid TLS curve preferences")
		os.Exit(1)
	}

	setCurvePreferences := func(c *tls.Config) {
		setupLog.Info("setting tls curve preferences to " + tlsCurvePreferences)
		c.CurvePreferences = curvePreferences
	}
	return append(tlsOpts, setCurvePreferences)
}

// parseMetricsClientCAFlags returns the namespace and name of the metrics client CA ConfigMap, or
// empty strings if it is not set. It exits if the flags are inconsistent. secureServing tells if
// metrics are served over HTTPS.
func parseMetricsClientCAFlags(setupLog logr.Logger, configMap, allowedCN string, secureServing bool,
) (namespace, name string) {
	if configMap == "" && allowedCN == "" {
		return "", ""
	}
	namespace, name, ok := strings.Cut(configMap, "/")
	if !ok || len(validation.IsDNS1123Label(namespace)) != 0 || len(validation.IsDNS1123Subdomain(name)) != 0 ||
		allowedCN == "" || !secureServing {
		setupLog.Error(nil, "--metrics-client-ca-configmap=<namespace>/<name> and --metrics-allowed-client-cn "+
			"must be set together, with --metrics-secure and --metrics-bind-address", "configmap", configMap, "cn", allowedCN)
		os.Exit(1)
	}
	return namespace, name
}

// newMetricsClientCA makes the metrics server also accept client certificates from the CA in the
// ConfigMap namespace/name with the common name allowedCN. It returns the controller that keeps the
// CA up to date, or nil if name is empty.
func newMetricsClientCA(setupLog logr.Logger, cfg *rest.Config, namespace, name, allowedCN string,
	metricsServerOptions *metricsserver.Options,
) *dynamiccertificates.ConfigMapCAController {
	// parseMetricsClientCAFlags returns an empty name when the flags are unset.
	if name == "" {
		return nil
	}
	kubeClient, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		setupLog.Error(err, "Failed to create Kubernetes client")
		os.Exit(1)
	}
	clientCA, err := dynamiccertificates.NewDynamicCAFromConfigMapController(
		"metrics-client-ca", namespace, name, "client-ca-file", kubeClient,
	)
	if err != nil {
		setupLog.Error(err, "Failed to create the metrics client CA controller")
		os.Exit(1)
	}
	metricsServerOptions.TLSOpts = append(metricsServerOptions.TLSOpts, metricsauth.RequestClientCert)
	metricsServerOptions.FilterProvider = metricsauth.FilterProvider(clientCA.VerifyOptions, allowedCN,
		metricsServerOptions.FilterProvider)
	return clientCA
}
