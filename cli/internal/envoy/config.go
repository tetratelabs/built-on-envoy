// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package envoy

import (
	"cmp"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"

	accesslogv3 "github.com/envoyproxy/go-control-plane/envoy/config/accesslog/v3"
	bootstrapv3 "github.com/envoyproxy/go-control-plane/envoy/config/bootstrap/v3"
	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpointv3 "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	streamv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/access_loggers/stream/v3"
	dymhttpv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/dynamic_modules/v3"
	routerv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/router/v3"
	hcmv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	tlsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"
	httpv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/upstreams/http/v3"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"sigs.k8s.io/yaml"

	"github.com/tetratelabs/built-on-envoy/cli/internal/extensions"
	"github.com/tetratelabs/built-on-envoy/cli/internal/xdg"
)

// ConfigGenerationParams holds parameters for generating the Envoy config.
type ConfigGenerationParams struct {
	// Logger is used for logging during config generation.
	Logger *slog.Logger
	// AdminAddress is the host:port for Envoy admin interface (e.g. "127.0.0.1:9901").
	AdminAddress string
	// ListenerAddress is the IP address where Envoy listens for incoming traffic.
	// If empty, Envoy listens on all interfaces (0.0.0.0).
	ListenerAddress string
	// ListenerPort is the port where Envoy listens for incoming traffic.
	ListenerPort uint32
	// Dirs provides access to XDG directories for locating extension resources.
	Dirs *xdg.Directories
	// Extensions to generate the config for
	Extensions []*extensions.Manifest
	// Configs specifies optional JSON config strings for each extension (by index).
	Configs []string
	// FilterTypes specifies optional filter type overrides for each extension (by index).
	// When non-empty for a given extension position, it overrides the manifest's filterTypes.
	FilterTypes []string
	// NativeHTTPFiltersBefore specifies optional YAML/JSON native HTTP filter overrides
	// for each extension (by index). When non-empty for a given extension position, it
	// replaces the manifest's nativeHttpFilters.before.
	NativeHTTPFiltersBefore []string
	// NativeHTTPFiltersAfter specifies optional YAML/JSON native HTTP filter overrides
	// for each extension (by index). When non-empty for a given extension position, it
	// replaces the manifest's nativeHttpFilters.after.
	NativeHTTPFiltersAfter []string
	// Clusters specifies additional Envoy cluster (with TLS) from short names to include in the configuration.
	Clusters []string
	// ClustersInsecure specifies additional Envoy cluster (without TLS) from short names to include in the configuration.
	ClustersInsecure []string
	// ClustersJSON specifies additional Envoy cluster JSON strings to include in the configuration.
	ClustersJSON []string
	// TestUpstreamHost specifies the hostname for the test upstream cluster. Defaults to "httpbin.org".
	// Mutually exclusive with TestUpstreamCluster.
	TestUpstreamHost string
	// TestUpstreamCluster specifies the name of an existing configured cluster to use as the test upstream.
	// The cluster must exist in the generated configuration (from extensions or --cluster/--cluster-insecure/--cluster-json flags).
	// Mutually exclusive with TestUpstreamHost.
	TestUpstreamCluster string
	// ListenerTLSCert is the path to a PEM-encoded certificate chain used to terminate TLS on the listener.
	// Must be set together with ListenerTLSKey. When empty, the listener serves plain text traffic.
	ListenerTLSCert string
	// ListenerTLSKey is the path to the PEM-encoded private key for ListenerTLSCert.
	ListenerTLSKey string
}

const defaultTestUpstreamHost = "httpbin.org"

// GeneratedConfigResources holds the generated Envoy resources for an extension.
type GeneratedConfigResources struct {
	// HTTPFilters are the generated HTTP filters to be included in the Envoy configuration.
	HTTPFilters []*hcmv3.HttpFilter
	// NetworkFilters are the generated network filters to be included in the Envoy listener filter chain.
	NetworkFilters []*listenerv3.Filter
	// ListenerFilters are the generated (TCP) listener filters to be included in the Envoy listener.
	ListenerFilters []*listenerv3.ListenerFilter
	// UDPListenerFilters are the generated UDP listener filters; they must be hosted on a listener
	// whose socket address protocol is UDP, so they are tracked separately from ListenerFilters.
	UDPListenerFilters []*listenerv3.ListenerFilter
	// HeaderFormatter is the optional HTTP/1 stateful header formatter. Envoy takes at most one.
	HeaderFormatter *corev3.TypedExtensionConfig
	// Clusters are the generated clusters to be included in the Envoy configuration.
	Clusters []*clusterv3.Cluster
}

// ConfigRenderer is a function type that renders the Envoy configuration based on the provided parameters and generated resources.
type ConfigRenderer func(*ConfigGenerationParams, *GeneratedConfigResources) (string, error)

// RenderConfig renders the Envoy configuration with the given parameters.
// The output is a YAML string that is passed to func-e to run Envoy.
func RenderConfig(params *ConfigGenerationParams, renderer ConfigRenderer) (string, error) {
	gen, err := generateConfig(params)
	if err != nil {
		return "", fmt.Errorf("failed to generate config resources: %w", err)
	}
	rendered, err := renderer(params, &gen)
	if err != nil {
		return "", fmt.Errorf("failed to render config: %w", err)
	}
	params.Logger.Debug("generated Envoy config", "config", rendered)
	return rendered, nil
}

// FullConfigRenderer is a default ConfigRenderer that generates the full Envoy configuration with listeners, clusters, and admin interface.
func FullConfigRenderer(params *ConfigGenerationParams, gen *GeneratedConfigResources) (string, error) {
	params.Logger.Info("rendering full Envoy config")

	var (
		clusterName string
		hostRewrite string
		newCluster  *clusterv3.Cluster
	)

	if params.TestUpstreamCluster != "" {
		// Validate the named cluster exists in the generated resources.
		found := false
		for _, c := range gen.Clusters {
			if c.Name == params.TestUpstreamCluster {
				found = true
				break
			}
		}
		if !found {
			return "", fmt.Errorf("cluster %q specified via --test-upstream-cluster does not exist; configure it with --cluster, --cluster-insecure, or --cluster-json", params.TestUpstreamCluster)
		}
		clusterName = params.TestUpstreamCluster
	} else {
		testUpstreamHost := params.TestUpstreamHost
		if testUpstreamHost == "" {
			testUpstreamHost = defaultTestUpstreamHost
		}
		var err error
		newCluster, err = buildTestUpstreamCluster("test-upstream", testUpstreamHost, 443, true)
		if err != nil {
			return "", fmt.Errorf("failed to build test upstream cluster: %w", err)
		}
		clusterName = "test-upstream"
		hostRewrite = testUpstreamHost
	}

	var listenerTLS *corev3.TransportSocket
	if params.ListenerTLSCert != "" || params.ListenerTLSKey != "" {
		var err error
		listenerTLS, err = buildDownstreamTLSTransportSocket(params.ListenerTLSCert, params.ListenerTLSKey)
		if err != nil {
			return "", fmt.Errorf("failed to build listener TLS config: %w", err)
		}
	}

	cfg, skipped, err := buildFullConfig(params.AdminAddress, cmp.Or(params.ListenerAddress, "0.0.0.0"), params.ListenerPort, clusterName, hostRewrite, newCluster, gen.HTTPFilters, gen.NetworkFilters, gen.ListenerFilters, gen.UDPListenerFilters, gen.HeaderFormatter, gen.Clusters, listenerTLS)
	if err != nil {
		return "", fmt.Errorf("failed to build config: %w", err)
	}
	for _, sc := range skipped {
		params.Logger.Warn(sc.reason, "cluster", sc.name)
	}
	cfgYaml, err := ProtoToYaml(cfg)
	if err != nil {
		return "", fmt.Errorf("failed to convert config to YAML: %w", err)
	}
	return string(cfgYaml), nil
}

// MinimalConfigRenderer is a ConfigRenderer that generates a minimal Envoy configuration containing only the generated HTTP filters and clusters.
func MinimalConfigRenderer(params *ConfigGenerationParams, gen *GeneratedConfigResources) (string, error) {
	params.Logger.Info("rendering minimal Envoy config")

	httpFilterConfigs, err := protoListToAny(gen.HTTPFilters)
	if err != nil {
		return "", fmt.Errorf("failed to serialize filter configs: %w", err)
	}
	networkFilterConfigs, err := protoListToAny(gen.NetworkFilters)
	if err != nil {
		return "", fmt.Errorf("failed to serialize network filter configs: %w", err)
	}
	listenerFilterConfigs, err := protoListToAny(gen.ListenerFilters)
	if err != nil {
		return "", fmt.Errorf("failed to serialize listener filter configs: %w", err)
	}
	udpListenerFilterConfigs, err := protoListToAny(gen.UDPListenerFilters)
	if err != nil {
		return "", fmt.Errorf("failed to serialize UDP listener filter configs: %w", err)
	}
	var headerFormatterConfigs []any
	if gen.HeaderFormatter != nil {
		headerFormatterConfigs, err = protoListToAny([]*corev3.TypedExtensionConfig{gen.HeaderFormatter})
		if err != nil {
			return "", fmt.Errorf("failed to serialize header formatter config: %w", err)
		}
	}
	clusterConfigs, err := protoListToAny(gen.Clusters)
	if err != nil {
		return "", fmt.Errorf("failed to serialize cluster configs: %w", err)
	}

	payload := map[string]any{}
	if len(httpFilterConfigs) > 0 {
		payload["http_filters"] = httpFilterConfigs
	}
	if len(networkFilterConfigs) > 0 {
		payload["network_filters"] = networkFilterConfigs
	}
	if len(listenerFilterConfigs) > 0 {
		payload["listener_filters"] = listenerFilterConfigs
	}
	if len(udpListenerFilterConfigs) > 0 {
		payload["udp_listener_filters"] = udpListenerFilterConfigs
	}
	if len(headerFormatterConfigs) > 0 {
		payload["header_formatter"] = headerFormatterConfigs[0]
	}
	if len(clusterConfigs) > 0 {
		payload["clusters"] = clusterConfigs
	}
	cfgYaml, err := yaml.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("failed to marshal config to YAML: %w", err)
	}

	return string(cfgYaml), nil
}

// generateConfig generates the Envoy configuration resources for the given extensions and parameters.
func generateConfig(params *ConfigGenerationParams) (GeneratedConfigResources, error) {
	httpFilters := make([]*hcmv3.HttpFilter, 0, len(params.Extensions))
	networkFilters := make([]*listenerv3.Filter, 0)
	listenerFilters := make([]*listenerv3.ListenerFilter, 0)
	udpListenerFilters := make([]*listenerv3.ListenerFilter, 0)
	clusters := make([]*clusterv3.Cluster, 0)
	var headerFormatter *corev3.TypedExtensionConfig
	for i, ext := range params.Extensions {
		var config string
		if i < len(params.Configs) {
			config = params.Configs[i]
		}

		// If the extension manifest defines more than one filter type, we require the user to explicitly set what
		// filter to enable for the extension.
		if len(ext.FilterTypes) > 1 {
			// Apply --filter-type override: if provided for this position, replace the manifest's
			// FilterTypes with a single-element slice containing the specified type.
			if i < len(params.FilterTypes) && params.FilterTypes[i] != "" {
				if !slices.Contains(ext.FilterTypes, extensions.FilterType(params.FilterTypes[i])) {
					return GeneratedConfigResources{}, fmt.Errorf("invalid filter type override %q for extension %q: not one of the manifest-defined filter types %v",
						params.FilterTypes[i], ext.Name, ext.FilterTypes)
				}
				// Create a copy of the extension when overwritingthe fields to avoid mutating the original manifest
				extCopy := *ext
				extCopy.FilterTypes = []extensions.FilterType{extensions.FilterType(params.FilterTypes[i])}
				ext = &extCopy
			} else {
				return GeneratedConfigResources{},
					fmt.Errorf("extension %q defines multiple filter types but no filter-type override was provided for its position; filter types: %v",
						ext.Name, ext.FilterTypes)
			}
		}

		resources, err := GenerateFilterConfig(params.Logger, ext, params.Dirs, config)
		if err != nil {
			return GeneratedConfigResources{}, fmt.Errorf("failed to generate filter config for extension %q: %w", ext.Name, err)
		}
		// Native HTTP filters declared by the manifest (or overridden via
		// --native-http-filter-before) run before the extension's own
		// generated filters, so a later filter can consume metadata or
		// filter state populated by the native one.
		var nativeBefore []*hcmv3.HttpFilter
		if i < len(params.NativeHTTPFiltersBefore) && params.NativeHTTPFiltersBefore[i] != "" {
			nativeBefore, err = parseNativeHTTPFiltersBeforeOverride(params.NativeHTTPFiltersBefore[i])
			if err != nil {
				return GeneratedConfigResources{}, fmt.Errorf("failed to parse --native-http-filter-before for extension %q: %w", ext.Name, err)
			}
		} else {
			nativeBefore, err = parseNativeHTTPFiltersBefore(ext)
			if err != nil {
				return GeneratedConfigResources{}, fmt.Errorf("failed to parse nativeHttpFilters.before for extension %q: %w", ext.Name, err)
			}
		}
		httpFilters = append(httpFilters, nativeBefore...)
		httpFilters = append(httpFilters, resources.HTTPFilters...)

		var nativeAfter []*hcmv3.HttpFilter
		if i < len(params.NativeHTTPFiltersAfter) && params.NativeHTTPFiltersAfter[i] != "" {
			nativeAfter, err = parseNativeHTTPFiltersAfterOverride(params.NativeHTTPFiltersAfter[i])
			if err != nil {
				return GeneratedConfigResources{}, fmt.Errorf("failed to parse --native-http-filter-after for extension %q: %w", ext.Name, err)
			}
		} else {
			nativeAfter, err = parseNativeHTTPFiltersAfter(ext)
			if err != nil {
				return GeneratedConfigResources{}, fmt.Errorf("failed to parse nativeHttpFilters.after for extension %q: %w", ext.Name, err)
			}
		}
		httpFilters = append(httpFilters, nativeAfter...)

		networkFilters = append(networkFilters, resources.NetworkFilters...)
		listenerFilters = append(listenerFilters, resources.ListenerFilters...)
		udpListenerFilters = append(udpListenerFilters, resources.UDPListenerFilters...)
		clusters = append(clusters, resources.Clusters...)
		if resources.HeaderFormatter != nil {
			if headerFormatter != nil {
				return GeneratedConfigResources{}, fmt.Errorf("extension %q: only one header formatter can be enabled, %q is already set",
					ext.Name, headerFormatter.Name)
			}
			headerFormatter = resources.HeaderFormatter
		}
	}

	for i, clusterSpec := range params.Clusters {
		cluster, err := parseCluster(clusterSpec, true)
		if err != nil {
			return GeneratedConfigResources{}, fmt.Errorf("failed to parse --cluster[%d]: %w", i, err)
		}
		clusters = append(clusters, cluster)
	}

	for i, clusterSpec := range params.ClustersInsecure {
		cluster, err := parseCluster(clusterSpec, false)
		if err != nil {
			return GeneratedConfigResources{}, fmt.Errorf("failed to parse --cluster-insecure[%d]: %w", i, err)
		}
		clusters = append(clusters, cluster)
	}

	for i, clusterSpec := range params.ClustersJSON {
		cluster, err := parseJSONCluster(clusterSpec)
		if err != nil {
			return GeneratedConfigResources{}, fmt.Errorf("failed to parse --cluster-json[%d]: %w", i, err)
		}
		clusters = append(clusters, cluster)
	}

	return GeneratedConfigResources{
		HTTPFilters:        httpFilters,
		NetworkFilters:     networkFilters,
		ListenerFilters:    listenerFilters,
		UDPListenerFilters: udpListenerFilters,
		HeaderFormatter:    headerFormatter,
		Clusters:           clusters,
	}, nil
}

// parseJSONCluster parses a cluster specification in JSON format.
func parseJSONCluster(spec string) (*clusterv3.Cluster, error) {
	var cluster clusterv3.Cluster
	if err := protojson.Unmarshal([]byte(spec), &cluster); err != nil {
		return nil, fmt.Errorf("invalid JSON cluster spec: %w", err)
	}
	return &cluster, nil
}

// parseNativeHTTPFiltersOverride parses a YAML/JSON string (or @filepath)
// into a list of HCM HttpFilter protos. The input is expected to be a YAML/JSON
// list of objects, each with at least a "name" and "typed_config" field.
func parseNativeHTTPFiltersOverride(raw string) ([]*hcmv3.HttpFilter, error) {
	data := raw
	if strings.HasPrefix(raw, "@") {
		b, err := os.ReadFile(raw[1:])
		if err != nil {
			return nil, fmt.Errorf("read file %q: %w", raw[1:], err)
		}
		data = string(b)
	}
	jsonData, err := yaml.YAMLToJSON([]byte(data))
	if err != nil {
		return nil, fmt.Errorf("YAML to JSON: %w", err)
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(jsonData, &entries); err != nil {
		return nil, fmt.Errorf("unmarshal filter list: %w", err)
	}
	out := make([]*hcmv3.HttpFilter, 0, len(entries))
	for i, entry := range entries {
		filter := &hcmv3.HttpFilter{}
		if err := protojson.Unmarshal(entry, filter); err != nil {
			return nil, fmt.Errorf("entry[%d]: %w", i, err)
		}
		if err := rejectTerminalDynamicModule(filter); err != nil {
			return nil, fmt.Errorf("entry[%d]: %w", i, err)
		}
		out = append(out, filter)
	}
	return out, nil
}

// parseNativeHTTPFiltersBeforeOverride delegates to parseNativeHTTPFiltersOverride.
func parseNativeHTTPFiltersBeforeOverride(raw string) ([]*hcmv3.HttpFilter, error) {
	return parseNativeHTTPFiltersOverride(raw)
}

// parseNativeHTTPFiltersAfterOverride delegates to parseNativeHTTPFiltersOverride.
func parseNativeHTTPFiltersAfterOverride(raw string) ([]*hcmv3.HttpFilter, error) {
	return parseNativeHTTPFiltersOverride(raw)
}

// parseNativeHTTPFiltersFromManifest converts manifest nativeHttpFilters entries
// (already decoded by yaml.v3 into map[string]any) into HCM HttpFilter protos.
// Each entry is JSON-marshaled then protojson-unmarshaled so the embedded
// typed_config @type is resolved against the proto type registry. The label
// parameter ("before" or "after") is used in error messages.
func parseNativeHTTPFiltersFromManifest(entries []map[string]any, label string) ([]*hcmv3.HttpFilter, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	out := make([]*hcmv3.HttpFilter, 0, len(entries))
	for i, entry := range entries {
		raw, err := json.Marshal(entry)
		if err != nil {
			return nil, fmt.Errorf("%s[%d]: marshal entry: %w", label, i, err)
		}
		filter := &hcmv3.HttpFilter{}
		if err := protojson.Unmarshal(raw, filter); err != nil {
			return nil, fmt.Errorf("%s[%d]: %w", label, i, err)
		}
		if err := rejectTerminalDynamicModule(filter); err != nil {
			return nil, fmt.Errorf("%s[%d]: %w", label, i, err)
		}
		out = append(out, filter)
	}
	return out, nil
}

func parseNativeHTTPFiltersBefore(m *extensions.Manifest) ([]*hcmv3.HttpFilter, error) {
	if m.NativeHTTPFilters == nil {
		return nil, nil
	}
	return parseNativeHTTPFiltersFromManifest(m.NativeHTTPFilters.Before, "before")
}

func parseNativeHTTPFiltersAfter(m *extensions.Manifest) ([]*hcmv3.HttpFilter, error) {
	if m.NativeHTTPFilters == nil {
		return nil, nil
	}
	return parseNativeHTTPFiltersFromManifest(m.NativeHTTPFilters.After, "after")
}

// rejectTerminalDynamicModule rejects an envoy.filters.http.dynamic_modules
// HttpFilter whose typed_config sets terminal_filter = true. Such a filter
// would conflict with the router that BOE always appends last.
func rejectTerminalDynamicModule(f *hcmv3.HttpFilter) error {
	if f.GetName() != "envoy.filters.http.dynamic_modules" {
		return nil
	}
	typedConfig := f.GetTypedConfig()
	if typedConfig == nil {
		return nil
	}
	dm := &dymhttpv3.DynamicModuleFilter{}
	if err := typedConfig.UnmarshalTo(dm); err != nil {
		return fmt.Errorf("unmarshal dynamic_modules typed_config: %w", err)
	}
	if dm.GetTerminalFilter() {
		return fmt.Errorf("envoy.filters.http.dynamic_modules with terminal_filter=true is not supported in nativeHttpFilters")
	}
	return nil
}

// parseCluster parses a cluster specification:
// - in short format "host:tlsPort" that generates a STRICT_DNS cluster with TLS.
// - in short format "host:port" that generates a STRICT_DNS cluster without TLS.
// The cluster name is derived as "host:tlsPort" or "host:port".
func parseCluster(shortSpec string, tls bool) (*clusterv3.Cluster, error) {
	host, portStr, err := net.SplitHostPort(shortSpec)
	if err != nil {
		portFormat := "tlsPort"
		if !tls {
			portFormat = "port"
		}
		return nil, fmt.Errorf("invalid cluster spec %q: must be in the format host:%s", shortSpec, portFormat)
	}

	port, err := strconv.ParseUint(portStr, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("invalid port in cluster short format: %w", err)
	}
	// The cluster name is the host and port combined, e.g. "example.com:443"
	// we can reuse shortSpec as the name since it is already in the correct format.
	return buildTestUpstreamCluster(shortSpec, host, uint32(port), tls)
}

// buildFullConfig creates the EnvoyConfiguration based on the provided parameters.
//
// testUpstreamClusterName is the name of the cluster to route traffic to.
// testUpstreamHostRewrite, if non-empty, is used for the host header rewrite in the route.
// newCluster, if non-nil, is a new cluster to prepend to the static cluster list.
//
// Note we won't generate a "bootstrap" configuration but normal Envoy config. However,
// using the Bootstrap struct is convenient as a wrapper as it is already a `proto.Message`
// and allows us to use the proto marshalling functions. Otherwise, we would have to create a wrapper
// proto on our own, or marshal the config manually.
// TODO(nacx): Is there a wrapper for `admin` and `static_resources` we could use other than Bootstrap?
func buildFullConfig(adminAddress, listenerAddress string, listenerPort uint32, testUpstreamClusterName, testUpstreamHostRewrite string, newCluster *clusterv3.Cluster, httpFilters []*hcmv3.HttpFilter, networkFilters []*listenerv3.Filter, listenerFilters []*listenerv3.ListenerFilter, udpListenerFilters []*listenerv3.ListenerFilter, headerFormatter *corev3.TypedExtensionConfig, clusters []*clusterv3.Cluster, listenerTLS *corev3.TransportSocket) (*bootstrapv3.Bootstrap, []skippedCluster, error) {
	adminHost, adminPortStr, err := net.SplitHostPort(adminAddress)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid admin address %q: %w", adminAddress, err)
	}
	adminPort, err := strconv.ParseUint(adminPortStr, 10, 32)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid admin port in %q: %w", adminAddress, err)
	}

	hcm, err := buildHTTPConnectionManager(httpFilters, headerFormatter, testUpstreamClusterName, testUpstreamHostRewrite)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to build HTTP connection manager: %w", err)
	}

	hcmAny, err := anypb.New(hcm)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal HTTP connection manager to Any: %w", err)
	}

	networkFilters = append(networkFilters, &listenerv3.Filter{
		Name: "envoy.filters.network.http_connection_manager",
		ConfigType: &listenerv3.Filter_TypedConfig{
			TypedConfig: hcmAny,
		},
	})

	listener := &listenerv3.Listener{
		Name: "main",
		Address: &corev3.Address{
			Address: &corev3.Address_SocketAddress{
				SocketAddress: &corev3.SocketAddress{
					Address: listenerAddress,
					PortSpecifier: &corev3.SocketAddress_PortValue{
						PortValue: listenerPort,
					},
				},
			},
		},
		FilterChains: []*listenerv3.FilterChain{
			{
				Filters:         networkFilters,
				TransportSocket: listenerTLS,
			},
		},
		ListenerFilters: listenerFilters,
	}

	listeners := []*listenerv3.Listener{listener}

	// UDP listener filters (e.g. a DNS interception filter) must be hosted on a listener whose
	// socket address protocol is UDP with a udp_listener_config set. We bind it on the same port
	// number as the main TCP listener; TCP and UDP listeners on the same port are distinct sockets.
	if len(udpListenerFilters) > 0 {
		listeners = append(listeners, &listenerv3.Listener{
			Name: "udp",
			Address: &corev3.Address{
				Address: &corev3.Address_SocketAddress{
					SocketAddress: &corev3.SocketAddress{
						Protocol: corev3.SocketAddress_UDP,
						Address:  listenerAddress,
						PortSpecifier: &corev3.SocketAddress_PortValue{
							PortValue: listenerPort,
						},
					},
				},
			},
			UdpListenerConfig: &listenerv3.UdpListenerConfig{},
			ListenerFilters:   udpListenerFilters,
		})
	}

	admin := &bootstrapv3.Admin{
		Address: &corev3.Address{
			Address: &corev3.Address_SocketAddress{
				SocketAddress: &corev3.SocketAddress{
					Address: adminHost,
					PortSpecifier: &corev3.SocketAddress_PortValue{
						PortValue: uint32(adminPort),
					},
				},
			},
		},
	}

	allClusters := prependCluster(newCluster, clusters)
	skipped, err := setUpstreamHeaderFormatter(allClusters, headerFormatter)
	if err != nil {
		return nil, nil, err
	}

	return &bootstrapv3.Bootstrap{
		Node: &corev3.Node{
			Id:      "boe",
			Cluster: "boe",
		},
		Admin: admin,
		StaticResources: &bootstrapv3.Bootstrap_StaticResources{
			Listeners: listeners,
			Clusters:  allClusters,
		},
	}, skipped, nil
}

// buildHTTPConnectionManager creates the HTTP connection manager configuration.
// testUpstreamClusterName is the cluster to route all traffic to.
// testUpstreamHostRewrite, if non-empty, sets the host header rewrite for the route.
func buildHTTPConnectionManager(filters []*hcmv3.HttpFilter, headerFormatter *corev3.TypedExtensionConfig, testUpstreamClusterName, testUpstreamHostRewrite string) (*hcmv3.HttpConnectionManager, error) {
	// Build the router filter
	router := &routerv3.Router{}
	routerAny, err := anypb.New(router)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal router filter to Any: %w", err)
	}

	// Build the stdout access log
	stdoutLog := &streamv3.StdoutAccessLog{}
	stdoutLogAny, err := anypb.New(stdoutLog)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal stdout access log to Any: %w", err)
	}

	httpFilters := append([]*hcmv3.HttpFilter{}, filters...)
	httpFilters = append(httpFilters, &hcmv3.HttpFilter{
		Name: "envoy.filters.http.router",
		ConfigType: &hcmv3.HttpFilter_TypedConfig{
			TypedConfig: routerAny,
		},
	})

	return &hcmv3.HttpConnectionManager{
		StatPrefix: "ingress_http",
		AccessLog: []*accesslogv3.AccessLog{
			{
				Name: "envoy.access_loggers.stdout",
				ConfigType: &accesslogv3.AccessLog_TypedConfig{
					TypedConfig: stdoutLogAny,
				},
			},
		},
		HttpProtocolOptions: &corev3.Http1ProtocolOptions{
			AcceptHttp_10:   true,
			HeaderKeyFormat: headerKeyFormat(headerFormatter),
		},
		HttpFilters: httpFilters,
		RouteSpecifier: &hcmv3.HttpConnectionManager_RouteConfig{
			RouteConfig: &routev3.RouteConfiguration{
				Name: "default_route",
				VirtualHosts: []*routev3.VirtualHost{
					{
						Name:    "default_service",
						Domains: []string{"*"},
						Routes: []*routev3.Route{
							{
								Match: &routev3.RouteMatch{
									PathSpecifier: &routev3.RouteMatch_Prefix{
										Prefix: "/",
									},
								},
								Action: buildRouteAction(testUpstreamClusterName, testUpstreamHostRewrite),
							},
						},
					},
				},
			},
		},
	}, nil
}

// buildRouteAction creates a route action that forwards traffic to the given cluster.
// If hostRewrite is non-empty, it sets the host header rewrite for the route.
func buildRouteAction(clusterName, hostRewrite string) *routev3.Route_Route {
	routeAction := &routev3.RouteAction{
		ClusterSpecifier: &routev3.RouteAction_Cluster{
			Cluster: clusterName,
		},
	}
	if hostRewrite != "" {
		routeAction.HostRewriteSpecifier = &routev3.RouteAction_HostRewriteLiteral{
			HostRewriteLiteral: hostRewrite,
		}
	}
	return &routev3.Route_Route{Route: routeAction}
}

// headerKeyFormat wraps the header formatter for Http1ProtocolOptions, or returns nil if there is none.
func headerKeyFormat(f *corev3.TypedExtensionConfig) *corev3.Http1ProtocolOptions_HeaderKeyFormat {
	if f == nil {
		return nil
	}
	return &corev3.Http1ProtocolOptions_HeaderKeyFormat{
		HeaderFormat: &corev3.Http1ProtocolOptions_HeaderKeyFormat_StatefulFormatter{StatefulFormatter: f},
	}
}

// skippedCluster is an HTTP/1 cluster that didn't get the header formatter, so responses from it
// aren't formatted the way the extension asks.
type skippedCluster struct {
	name   string
	reason string
}

// setUpstreamHeaderFormatter sets the header formatter on each HTTP/1 cluster, so responses written
// back to the client are formatted too. The HCM copy only covers requests sent upstream.
// It returns the clusters it had to leave alone so the caller can warn about them.
func setUpstreamHeaderFormatter(clusters []*clusterv3.Cluster, f *corev3.TypedExtensionConfig) ([]skippedCluster, error) {
	if f == nil {
		return nil, nil
	}
	var skipped []skippedCluster
	for _, c := range clusters {
		opts := &httpv3.HttpProtocolOptions{}
		if optsAny, ok := c.GetTypedExtensionProtocolOptions()[httpProtocolOptionsKey]; ok {
			if err := optsAny.UnmarshalTo(opts); err != nil {
				return nil, fmt.Errorf("cluster %q: failed to read HTTP protocol options: %w", c.GetName(), err)
			}
		} else {
			if hasLegacyHTTPProtocolSettings(c) {
				if !legacyHTTP2Only(c) {
					skipped = append(skipped, skippedCluster{
						c.GetName(),
						"cluster uses legacy HTTP protocol fields; header formatter not applied to its responses",
					})
				}
				continue
			}
			opts.UpstreamProtocolOptions = &httpv3.HttpProtocolOptions_ExplicitHttpConfig_{
				ExplicitHttpConfig: &httpv3.HttpProtocolOptions_ExplicitHttpConfig{
					ProtocolConfig: &httpv3.HttpProtocolOptions_ExplicitHttpConfig_HttpProtocolOptions{
						HttpProtocolOptions: &corev3.Http1ProtocolOptions{},
					},
				},
			}
		}
		h1 := http1Options(opts)
		// HTTP/2 or HTTP/3 only clusters have nothing to format, so they're skipped quietly.
		if h1 == nil {
			continue
		}
		if h1.GetHeaderKeyFormat() != nil {
			skipped = append(skipped, skippedCluster{
				c.GetName(),
				"cluster already sets a header key format; keeping it for its responses",
			})
			continue
		}
		h1.HeaderKeyFormat = headerKeyFormat(f)
		updated, err := anypb.New(opts)
		if err != nil {
			return nil, fmt.Errorf("cluster %q: failed to marshal HTTP protocol options: %w", c.GetName(), err)
		}
		if c.TypedExtensionProtocolOptions == nil {
			c.TypedExtensionProtocolOptions = map[string]*anypb.Any{}
		}
		c.TypedExtensionProtocolOptions[httpProtocolOptionsKey] = updated
	}
	return skipped, nil
}

// http1Options returns the HTTP/1 settings Envoy uses when it talks HTTP/1 to the upstream, creating
// them if needed. It returns nil when the options pin HTTP/2 or HTTP/3.
func http1Options(opts *httpv3.HttpProtocolOptions) *corev3.Http1ProtocolOptions {
	switch p := opts.GetUpstreamProtocolOptions().(type) {
	case *httpv3.HttpProtocolOptions_ExplicitHttpConfig_:
		return p.ExplicitHttpConfig.GetHttpProtocolOptions()
	case *httpv3.HttpProtocolOptions_UseDownstreamProtocolConfig:
		if p.UseDownstreamProtocolConfig.HttpProtocolOptions == nil {
			p.UseDownstreamProtocolConfig.HttpProtocolOptions = &corev3.Http1ProtocolOptions{}
		}
		return p.UseDownstreamProtocolConfig.HttpProtocolOptions
	case *httpv3.HttpProtocolOptions_AutoConfig:
		if p.AutoConfig.HttpProtocolOptions == nil {
			p.AutoConfig.HttpProtocolOptions = &corev3.Http1ProtocolOptions{}
		}
		return p.AutoConfig.HttpProtocolOptions
	default:
		return nil
	}
}

// hasLegacyHTTPProtocolSettings reports whether the cluster sets its HTTP settings with the older
// cluster-level fields. Envoy ignores those once typed options exist, so adding ours would silently
// drop them (an HTTP/2 cluster would fall back to HTTP/1). Such clusters are left alone.
func hasLegacyHTTPProtocolSettings(c *clusterv3.Cluster) bool {
	//nolint:staticcheck // Reading deprecated fields on purpose to avoid overriding them.
	return c.GetHttp2ProtocolOptions() != nil ||
		c.GetHttpProtocolOptions() != nil ||
		c.GetCommonHttpProtocolOptions() != nil ||
		c.GetUpstreamHttpProtocolOptions() != nil ||
		c.GetProtocolSelection() != clusterv3.Cluster_USE_CONFIGURED_PROTOCOL
}

// legacyHTTP2Only reports whether a cluster using the older fields talks only HTTP/2 upstream.
// HTTP/2 has no header casing to format, so skipping it needs no warning.
func legacyHTTP2Only(c *clusterv3.Cluster) bool {
	//nolint:staticcheck // Reading deprecated fields on purpose.
	return c.GetHttp2ProtocolOptions() != nil &&
		c.GetProtocolSelection() == clusterv3.Cluster_USE_CONFIGURED_PROTOCOL
}

// prependCluster prepends c to clusters if c is non-nil, otherwise returns clusters unchanged.
func prependCluster(c *clusterv3.Cluster, clusters []*clusterv3.Cluster) []*clusterv3.Cluster {
	if c == nil {
		return clusters
	}
	return append([]*clusterv3.Cluster{c}, clusters...)
}

func buildTestUpstreamCluster(name string, hostname string, port uint32, tls bool) (*clusterv3.Cluster, error) {
	cluster := &clusterv3.Cluster{
		Name: name,
		ClusterDiscoveryType: &clusterv3.Cluster_Type{
			Type: clusterv3.Cluster_STRICT_DNS,
		},
		DnsLookupFamily: clusterv3.Cluster_V4_ONLY,
		LoadAssignment: &endpointv3.ClusterLoadAssignment{
			ClusterName: name,
			Endpoints: []*endpointv3.LocalityLbEndpoints{
				{
					LbEndpoints: []*endpointv3.LbEndpoint{
						{
							HostIdentifier: &endpointv3.LbEndpoint_Endpoint{
								Endpoint: &endpointv3.Endpoint{
									Address: &corev3.Address{
										Address: &corev3.Address_SocketAddress{
											SocketAddress: &corev3.SocketAddress{
												Address: hostname,
												PortSpecifier: &corev3.SocketAddress_PortValue{
													PortValue: port,
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	if !tls {
		return cluster, nil
	}

	// Add TLS context
	tlsContext := &tlsv3.UpstreamTlsContext{Sni: hostname}
	tlsContextAny, err := anypb.New(tlsContext)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal TLS context to Any: %w", err)
	}
	cluster.TransportSocket = &corev3.TransportSocket{
		Name: "envoy.transport_sockets.tls",
		ConfigType: &corev3.TransportSocket_TypedConfig{
			TypedConfig: tlsContextAny,
		},
	}
	return cluster, nil
}

// buildDownstreamTLSTransportSocket builds a TLS transport socket to terminate TLS on the listener
// using the given certificate chain and private key files.
func buildDownstreamTLSTransportSocket(certFile, keyFile string) (*corev3.TransportSocket, error) {
	if certFile == "" || keyFile == "" {
		return nil, fmt.Errorf("both the listener certificate and key must be provided")
	}
	tlsContext := &tlsv3.DownstreamTlsContext{
		CommonTlsContext: &tlsv3.CommonTlsContext{
			TlsCertificates: []*tlsv3.TlsCertificate{
				{
					CertificateChain: &corev3.DataSource{Specifier: &corev3.DataSource_Filename{Filename: certFile}},
					PrivateKey:       &corev3.DataSource{Specifier: &corev3.DataSource_Filename{Filename: keyFile}},
				},
			},
			AlpnProtocols: []string{"h2", "http/1.1"},
		},
	}
	tlsContextAny, err := anypb.New(tlsContext)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal TLS context to Any: %w", err)
	}
	return &corev3.TransportSocket{
		Name: "envoy.transport_sockets.tls",
		ConfigType: &corev3.TransportSocket_TypedConfig{
			TypedConfig: tlsContextAny,
		},
	}, nil
}

// ProtoToYaml converts a proto Message to YAML
func ProtoToYaml(msg proto.Message) ([]byte, error) {
	marshaler := protojson.MarshalOptions{
		UseProtoNames:   true,
		EmitUnpopulated: false,
	}

	jsonBytes, err := marshaler.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal bootstrap to JSON: %w", err)
	}

	yamlBytes, err := yaml.JSONToYAML(jsonBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to convert JSON to YAML: %w", err)
	}

	return yamlBytes, nil
}

// protoListToAny converts a list of proto messages to a list of interface{} by marshaling to JSON and unmarshaling back.
func protoListToAny[T proto.Message](items []T) ([]any, error) {
	marshaler := protojson.MarshalOptions{UseProtoNames: true}
	out := make([]any, 0, len(items))
	for _, item := range items {
		raw, err := marshaler.Marshal(item)
		if err != nil {
			return nil, err
		}
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			return nil, err
		}
		out = append(out, decoded)
	}

	return out, nil
}
