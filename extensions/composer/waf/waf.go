// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

// Package waf implements the WAF HTTP filter plugin using Coraza.
package waf

import (
	"errors"
	"net"
	"strconv"
	"strings"
	"time"

	ctypes "github.com/corazawaf/coraza/v3/types"
	"github.com/envoyproxy/envoy/source/extensions/dynamic_modules/sdk/go/shared"

	"github.com/tetratelabs/built-on-envoy/extensions/composer/pkg"
	waf "github.com/tetratelabs/built-on-envoy/extensions/composer/waf/coraza"
	"github.com/tetratelabs/built-on-envoy/extensions/composer/waf/logger"
)

const (
	defaultMetadataNamespace = "io.builtonenvoy.waf"
	metadataKeyBlockRule     = "block_rule"
	metadataKeyBlockPhase    = "block_phase"
	metadataKeyMatchedRules  = "matched_rules"
)

type wafPluginFactory struct {
	shared.EmptyHttpFilterFactory
	config             *waf.SharedWAF
	mode               wafMode
	requestURIPathOnly bool
	metrics            *metrics
	metadata           metadataConfig
}

type perRouteWafPluginConfig struct {
	config             *waf.SharedWAF
	mode               wafMode
	requestURIPathOnly bool
}

func (f *wafPluginFactory) Create(handle shared.HttpFilterHandle) shared.HttpFilter {
	config := f.config
	mode := f.mode
	requestURIPathOnly := f.requestURIPathOnly

	// Check for per-route config and override if present.
	perRouteWafPluginConfig := pkg.GetMostSpecificConfig[*perRouteWafPluginConfig](handle)
	if perRouteWafPluginConfig != nil {
		config = perRouteWafPluginConfig.config
		mode = perRouteWafPluginConfig.mode
		requestURIPathOnly = perRouteWafPluginConfig.requestURIPathOnly
	}

	if config == nil {
		handle.Log(shared.LogLevelInfo, "waf: no config available and use empty filter")
		return &shared.EmptyHttpFilter{}
	}

	return &wafPlugin{
		handle:             handle,
		config:             config,
		mode:               mode,
		requestURIPathOnly: requestURIPathOnly,
		metrics:            f.metrics,
		metadataNamespace:  defaultMetadataNamespace,
		metadata:           f.metadata,
	}
}

type wafPluginConfigFactory struct {
	shared.EmptyHttpFilterConfigFactory
}

func (f *wafPluginConfigFactory) Create(handle shared.HttpFilterConfigHandle, unparsedConfig []byte) (shared.HttpFilterFactory, error) {
	// Installed first: the envoy audit log writer logs through it, and so does the logger of the WAFs whose
	// configuration sets log_to_envoy, so that Envoy is the only writer on its log stream.
	logger.UseEnvoyLog(handle)

	var cfg config
	var wafConfig *waf.SharedWAF
	// Defined first, so that a refusal at any step below is counted.
	loadFailed := newConfigLoadFailedMetric(handle)

	if len(unparsedConfig) > 0 {
		var err error
		if cfg, err = parseConfig(unparsedConfig, logger.GetLogger()); err != nil {
			recordConfigLoadFailed(handle, loadFailed, configLoadFailureConfig)
			return nil, err
		}
		if wafConfig, err = waf.GetOrCreateSharedWAFFromConfig(cfg.engine, wafLogger(cfg.engine)); err != nil {
			recordConfigLoadFailed(handle, loadFailed, sharedWAFFailure(err))
			return nil, err
		}
	}

	if wafConfig == nil {
		handle.Log(shared.LogLevelInfo, "waf: empty filter config")
	}

	factory := &wafPluginFactory{
		config:             wafConfig,
		mode:               cfg.mode,
		requestURIPathOnly: cfg.requestURIPathOnly,
		metrics:            newMetrics(handle, cfg.metrics),
		metadata:           cfg.metadata,
	}
	recordConfigLoaded(handle, loadFailed)
	return factory, nil
}

// wafLogger returns the logger that the WAF built from c logs with: the one its log_to_envoy asks for. What parsing
// the configuration logged went to stderr, because the setting is known only once it is parsed.
func wafLogger(c waf.Config) *logger.Logger {
	if c.LogToEnvoy {
		return logger.GetEnvoyLogger()
	}
	return logger.GetLogger()
}

// sharedWAFFailure returns the waf_config_load_failed reason for an error of
// waf.GetOrCreateSharedWAFFromConfig.
func sharedWAFFailure(err error) configLoadFailure {
	if errors.Is(err, waf.ErrUnsupportedCRSVersion) {
		return configLoadFailureCRSVersion
	}
	return configLoadFailureDirectives
}

// CreatePerRoute gets no filter config handle, so a refused per-route configuration is not counted in
// waf_config_load_failed: Envoy counts it in dynamic_modules.per_route_config_error.
func (f *wafPluginConfigFactory) CreatePerRoute(unparsedConfig []byte) (any, error) {
	// Per-route configurations do not override the metrics and metadata settings, but an invalid metrics
	// or metadata object is rejected here too, as parseConfig does for the whole configuration.
	// A per-route configuration builds its own WAF with its own log_to_envoy, as with crs_version and mode. Before
	// the first Create has installed Envoy's log handle, the logger of log_to_envoy writes to stderr, so a per-route
	// WAF built then logs its build messages there; its rule matches go through Envoy once a handle is installed.
	cfg, err := parseConfig(unparsedConfig, logger.GetLogger())
	if err != nil {
		return nil, err
	}
	wafConfig, err := waf.GetOrCreateSharedWAFFromConfig(cfg.engine, wafLogger(cfg.engine))
	if err != nil {
		return nil, err
	}
	return &perRouteWafPluginConfig{
		config:             wafConfig,
		mode:               cfg.mode,
		requestURIPathOnly: cfg.requestURIPathOnly,
	}, nil
}

// The plugin struct that implements the actual logic.
type wafPlugin struct {
	shared.EmptyHttpFilter
	handle             shared.HttpFilterHandle
	config             *waf.SharedWAF
	mode               wafMode
	requestURIPathOnly bool
	metrics            *metrics
	metadataNamespace  string
	metadata           metadataConfig

	txContext             ctypes.Transaction
	wafElapsed            time.Duration // summed time spent in the waf callbacks (WAF-added latency)
	txDone                bool          // WAF analysis complete and metrics emitted: set by recordTxMetrics, exactly once
	txReleased            bool          // transaction closed and returned to the pool: see releaseTransaction
	protocol              string
	isTunnel              bool
	isSSE                 bool
	requestBodyProcessed  bool
	responseBodyProcessed bool
	authority             string
	isGRPC                bool // the request is gRPC by Envoy's rule, see isGRPCRequest
}

func (p *wafPlugin) getSourceAddress() (string, int) {
	addressAttr, _ := p.handle.GetAttributeString(shared.AttributeIDSourceAddress)
	address := addressAttr.ToUnsafeString()
	if address == "" {
		p.handle.Log(shared.LogLevelDebug, "No source.address attribute")
		// Use a default value if the attribute is not set.
		return "127.0.0.1", 80
	}

	targetIP, targetPortStr, err := net.SplitHostPort(address)
	if err != nil {
		p.handle.Log(shared.LogLevelDebug, "Invalid source.address attribute format")
		return "127.0.0.1", 80
	}
	targetPort, err := strconv.Atoi(targetPortStr)
	if err != nil {
		p.handle.Log(shared.LogLevelDebug, "Invalid source.address port")
		return "127.0.0.1", 80
	}
	return targetIP, targetPort
}

func (p *wafPlugin) getRequestProtocol() string {
	protocolAttr, _ := p.handle.GetAttributeString(shared.AttributeIDRequestProtocol)
	protocol := protocolAttr.ToString()
	if protocol == "" {
		p.handle.Log(shared.LogLevelDebug, "No request.protocol attribute")
		return "HTTP/1.1"
	}
	return protocol
}

func getServerName(host string) string {
	return strings.Clone(host)
}

func (p *wafPlugin) initializeTransaction(headers shared.HeaderMap) {
	if p.txContext != nil {
		return
	}
	id := headers.GetOne("x-request-id").ToString()
	p.txContext = p.config.NewTransactionWithID(id)
	p.metrics.RecordTxCreated(p.handle)
	p.isTunnel = p.checkTunnel(headers)
}

// checkTunnel reports whether the request opens a tunnel, as Envoy calls both an
// upgrade (e.g. WebSocket) and a CONNECT. Envoy passes both to the filter with
// end_stream=false and forwards the stream payload as body data, which ends only
// with the stream, so the WAF must not wait for the end of the request body.
func (p *wafPlugin) checkTunnel(headers shared.HeaderMap) bool {
	if headers.GetOne(":method").ToUnsafeString() == "CONNECT" {
		return true
	}
	connectionHeader := headers.GetOne("connection").ToUnsafeString()
	upgrade := headers.GetOne("upgrade").ToUnsafeString()
	return strings.Contains(strings.ToLower(connectionHeader), "upgrade") &&
		upgrade != ""
}

// hasChunkedBody reports whether an HTTP/1.x request, as this filter sees it,
// carries a body without Content-Length, which means it was sent with
// Transfer-Encoding: chunked. Envoy's connection manager removes that header
// before HTTP filters run, so CRS rules such as 920171 (GET or HEAD with
// Transfer-Encoding) and 920180 (POST without Content-Length or
// Transfer-Encoding) can't see it. Envoy's HTTP/1 codec opens a stream with a
// body only for chunked requests, a Content-Length above 0, and upgrades, and
// it rejects transfer codings other than chunked (501). Upgrade and CONNECT
// requests keep the stream open without a body, so they are left out.
func (p *wafPlugin) hasChunkedBody(headers shared.HeaderMap, method string, endOfStream bool) bool {
	if endOfStream || p.isTunnel || method == "CONNECT" || !strings.HasPrefix(p.protocol, "HTTP/1") {
		return false
	}
	return headers.GetOne("content-length").ToUnsafeString() == "" &&
		headers.GetOne("transfer-encoding").ToUnsafeString() == ""
}

func (p *wafPlugin) checkSSE(headers shared.HeaderMap) bool {
	return strings.Contains(strings.ToLower(headers.GetOne("content-type").ToUnsafeString()),
		"text/event-stream")
}

func (p *wafPlugin) OnRequestHeaders(headers shared.HeaderMap, endOfStream bool) shared.HeadersStatus {
	defer p.trackAndMarkTxDone(time.Now())
	// Save for later use in response processing.
	host := headers.GetOne(":authority").ToString()
	p.protocol = p.getRequestProtocol()
	if authority, _, err := net.SplitHostPort(host); err == nil {
		p.authority = authority
	} else {
		p.authority = host
	}
	p.isGRPC = isGRPCRequest(headers)
	p.initializeTransaction(headers)
	// ModeResponseOnly (deprecated) still creates the transaction above so the
	// response phase can run, but skips all request-phase rule evaluation.
	//nolint:staticcheck // ModeResponseOnly is deprecated but intentionally still handled for backward compatibility.
	if p.txContext.IsRuleEngineOff() || p.mode == modeResponseOnly {
		return shared.HeadersStatusContinue
	}

	srcIP, srcPort := p.getSourceAddress()
	// Destination is not known in this context. Use placeholders.
	dstIP, dstPort := "127.0.0.1", 80

	method := headers.GetOne(":method").ToString()
	// Start from :path (path and query).
	uri := headers.GetOne(":path").ToString()
	switch {
	case uri == "":
		// A classic CONNECT has no :path, and no absolute URL either. Use "//host:port" as net/http
		// does, in both modes: a bare authority does not always parse as a URI (e.g.
		// "10.0.0.1:443"), and "scheme://host:port" is not a valid CONNECT request line
		// for CRS rule 920100.
		uri = "//" + host
	case !p.requestURIPathOnly:
		// Legacy fallback: the request target is the absolute URL, which REQUEST_URI_RAW and REQUEST_LINE hold.
		// Coraza strips the scheme and host from REQUEST_URI.
		// This is currently the default behavior, and it will be flipped to path-only in a future release.
		scheme := headers.GetOne(":scheme").ToString()
		if scheme == "" {
			scheme = "http"
		}
		uri = scheme + "://" + host + uri
	}

	// CRS rules tend to expect Host even with HTTP/2
	p.txContext.AddRequestHeader("Host", host)
	p.txContext.SetServerName(getServerName(host))
	headerMap := headers.GetAll()
	for _, header := range headerMap {
		p.txContext.AddRequestHeader(header[0].ToString(), header[1].ToString())
	}
	if p.hasChunkedBody(headers, method, endOfStream) {
		p.txContext.AddRequestHeader("Transfer-Encoding", "chunked")
	}

	p.txContext.ProcessConnection(srcIP, srcPort, dstIP, dstPort)
	p.txContext.ProcessURI(uri, method, p.protocol)
	interruption := p.txContext.ProcessRequestHeaders()
	if interruption != nil {
		p.blockRequest(interruption, ctypes.PhaseRequestHeaders, "waf_request_headers_blocked")
		return shared.HeadersStatusStop
	}

	// If endOfStream is true or if we won't buffer the body (tunnel), call handleRequestBody to run phase 2 rules.
	// This allows rules in the request body phase to run, even if there is no actual body to process and before sending the headers.
	if endOfStream || p.isTunnel {
		if !p.handleRequestBody() {
			return shared.HeadersStatusStop
		}
		return shared.HeadersStatusContinue
	}
	return shared.HeadersStatusStop
}

func (p *wafPlugin) OnRequestBody(body shared.BodyBuffer, endOfStream bool) shared.BodyStatus {
	defer p.trackAndMarkTxDone(time.Now())
	// Released early (long-lived stream, see trackAndMarkTxDone): nothing left to inspect.
	if p.txReleased {
		return shared.BodyStatusContinue
	}
	if p.txContext == nil {
		p.handle.Log(shared.LogLevelDebug,
			"Request body phase reached without a previously initialized context. Passing through")
		return shared.BodyStatusContinue
	}
	//nolint:staticcheck // ModeResponseOnly is deprecated but intentionally still handled for backward compatibility.
	if p.txContext.IsRuleEngineOff() || p.mode == modeResponseOnly || p.requestBodyProcessed {
		return shared.BodyStatusContinue
	}

	if !p.txContext.IsRequestBodyAccessible() {
		if !p.handleRequestBody() {
			return shared.BodyStatusStopNoBuffer
		}
		return shared.BodyStatusContinue
	}

	// Write the body chunks to the WAF and handle possible interruptions.
	if !p.writeRequestBody(body) {
		return shared.BodyStatusStopNoBuffer
	}

	// Check if writeRequestBody triggered internally ProcessRequestBody due to body limit reached under ProcessPartial.
	if p.requestBodyProcessed {
		// Body limit was reached and it has been inspected without an interruption.
		// Stop buffering and let the rest of the body stream through.
		//
		// Enlarge the buffer limit if needed to accommodate all the body seen so far, which includes the previously
		// buffered body and the newly received body, to avoid hitting the limit again immediately for the remaining body.
		p.enlargeRequestBufferLimitIfNeeded()
		return shared.BodyStatusContinue
	}

	// If endOfStream is true, process the body now.
	if endOfStream {
		if !p.handleRequestBody() {
			return shared.BodyStatusStopNoBuffer
		}

		// If we reached here, it means the saw the end of stream without hitting the body limit under ProcessPartial.
		// In most cases, we needn't enlarge the buffer limit here because the last body segment that caused end of stream
		// will be empty in most cases. However, it would be better to check and enlarge the buffer limit if needed before
		// continuing.
		p.enlargeRequestBufferLimitIfNeeded()
		return shared.BodyStatusContinue
	}

	// In other cases, buffer the body until end of stream.
	return shared.BodyStatusStopAndBuffer
}

func (p *wafPlugin) OnRequestTrailers(_ shared.HeaderMap) shared.TrailersStatus {
	defer p.trackAndMarkTxDone(time.Now())
	// Released early (long-lived stream, see trackAndMarkTxDone): nothing left to inspect.
	if p.txReleased {
		return shared.TrailersStatusContinue
	}
	if p.txContext == nil {
		p.handle.Log(shared.LogLevelDebug,
			"Request trailers phase reached without a previously initialized context. Passing through")
		return shared.TrailersStatusContinue
	}
	//nolint:staticcheck // ModeResponseOnly is deprecated but intentionally still handled for backward compatibility.
	if p.txContext.IsRuleEngineOff() || p.mode == modeResponseOnly || p.requestBodyProcessed {
		return shared.TrailersStatusContinue
	}

	// Has trailers means we never had endOfStream in OnRequestBody. If the body
	// is not yet processed, process it now.
	if !p.handleRequestBody() {
		return shared.TrailersStatusStop
	}
	return shared.TrailersStatusContinue
}

func (p *wafPlugin) OnResponseHeaders(headers shared.HeaderMap, endOfStream bool) shared.HeadersStatus {
	defer p.trackAndMarkTxDone(time.Now())
	// Nil check is performed because the transaction is created only in OnRequestHeaders.
	// A nil txContext here means the request/decode path never ran. It happens when Envoy
	// produces the response without the request traversing this filter (e.g. a downstream
	// error or a local reply generated by a previous filter).
	// Creating a fresh transaction now would start the Coraza lifecycle at the response
	// phase, skipping request-phase initialization (CRS phase 1).
	// It leads to uninitialized TX variables and 403s, replacing the original response code
	// (e.g. 431) with a false positive.
	// Released early (long-lived stream, see trackAndMarkTxDone): nothing left to inspect.
	if p.txReleased {
		return shared.HeadersStatusContinue
	}
	if p.txContext == nil {
		p.handle.Log(shared.LogLevelDebug,
			"Response headers phase reached without a previously initialized context. Passing through")
		return shared.HeadersStatusContinue
	}
	// A response is only known to be SSE from its headers, which can come after the WAF
	// analysis is done (rule engine off, or phase 2 has run in request-only mode). Release
	// such a stream here, as trackAndMarkTxDone does for any other long-lived stream.
	p.isSSE = p.checkSSE(headers)
	if p.txContext.IsRuleEngineOff() || p.mode == modeRequestOnly {
		if p.txDone && p.isSSE && !p.txContext.IsInterrupted() {
			p.releaseTransaction()
		}
		return shared.HeadersStatusContinue
	}

	for _, header := range headers.GetAll() {
		p.txContext.AddResponseHeader(header[0].ToString(), header[1].ToString())
	}
	if p.protocol == "" {
		p.protocol = p.getRequestProtocol()
	}
	codeStr := headers.GetOne(":status").ToUnsafeString()
	if codeStr == "" {
		codeStr = "500"
	}
	code, err := strconv.Atoi(codeStr)
	if err != nil {
		p.handle.Log(shared.LogLevelInfo, "Invalid response status code: %s", codeStr)
		p.blockRequest(nil, ctypes.PhaseResponseHeaders, "waf_internal_error")
		return shared.HeadersStatusStop
	}

	interruption := p.txContext.ProcessResponseHeaders(code, p.protocol)
	if interruption != nil {
		p.blockRequest(interruption, ctypes.PhaseResponseHeaders, "waf_response_headers_blocked")
		return shared.HeadersStatusStop
	}

	// If endOfStream is true or if we are not going to buffer the response body anyway (tunnel or SSE),
	// run handleResponseBody to enforce phase 4 rules. Doing so, response variables already populated
	// are checked, before the headers are sent back.
	if endOfStream || p.isTunnel || p.isSSE {
		if !p.handleResponseBody() {
			return shared.HeadersStatusStop
		}
		return shared.HeadersStatusContinue
	}
	return shared.HeadersStatusStop
}

func (p *wafPlugin) OnResponseBody(body shared.BodyBuffer, endOfStream bool) shared.BodyStatus {
	defer p.trackAndMarkTxDone(time.Now())
	// txContext is nil when the request phase never ran (see OnResponseHeaders).
	// Released early (long-lived stream, see trackAndMarkTxDone): nothing left to inspect.
	if p.txReleased {
		return shared.BodyStatusContinue
	}
	if p.txContext == nil {
		p.handle.Log(shared.LogLevelDebug,
			"Response body phase reached without a previously initialized context. Passing through")
		return shared.BodyStatusContinue
	}
	if p.txContext.IsRuleEngineOff() || p.mode == modeRequestOnly || p.responseBodyProcessed {
		return shared.BodyStatusContinue
	}

	if !p.txContext.IsResponseBodyAccessible() || !p.txContext.IsResponseBodyProcessable() {
		if !p.handleResponseBody() {
			return shared.BodyStatusStopNoBuffer
		}
		return shared.BodyStatusContinue
	}

	// Write the body chunks to the WAF and handle possible interruptions.
	if !p.writeResponseBody(body) {
		return shared.BodyStatusStopNoBuffer
	}

	// Check if writeResponseBody triggered internally ProcessResponseBody due to body limit reached under ProcessPartial.
	if p.responseBodyProcessed {
		// Body limit was reached and it has been inspected without an interruption.
		// Stop buffering and let the rest of the body stream through.
		//
		// Enlarge the buffer limit if needed to accommodate all the body seen so far, which includes the previously
		// buffered body and the newly received body, to avoid hitting the limit again immediately for the remaining body.
		p.enlargeResponseBufferLimitIfNeeded()
		return shared.BodyStatusContinue
	}

	// If endOfStream is true, process the body now.
	if endOfStream {
		if !p.handleResponseBody() {
			return shared.BodyStatusStopNoBuffer
		}

		// If we reached here, it means the saw the end of stream without hitting the body limit under ProcessPartial.
		// In most cases, we needn't enlarge the buffer limit here because the last body segment that caused end of stream
		// will be empty in most cases. However, it would be better to check and enlarge the buffer limit if needed before
		// continuing.
		p.enlargeResponseBufferLimitIfNeeded()
		return shared.BodyStatusContinue
	}

	// In other cases, buffer the body until end of stream.
	return shared.BodyStatusStopAndBuffer
}

func (p *wafPlugin) OnResponseTrailers(_ shared.HeaderMap) shared.TrailersStatus {
	defer p.trackAndMarkTxDone(time.Now())
	// txContext is nil when the request phase never ran (see OnResponseHeaders).
	// Released early (long-lived stream, see trackAndMarkTxDone): nothing left to inspect.
	if p.txReleased {
		return shared.TrailersStatusContinue
	}
	if p.txContext == nil {
		p.handle.Log(shared.LogLevelDebug,
			"Response trailers phase reached without a previously initialized context. Passing through")
		return shared.TrailersStatusContinue
	}
	if p.txContext.IsRuleEngineOff() || p.mode == modeRequestOnly || p.responseBodyProcessed {
		return shared.TrailersStatusContinue
	}

	// Has trailers means we never had endOfStream in OnResponseBody. If the body
	// is not yet processed, process it now.
	if !p.handleResponseBody() {
		return shared.TrailersStatusStop
	}

	return shared.TrailersStatusContinue
}

func (p *wafPlugin) OnStreamComplete() {
	if p.txContext == nil {
		if !p.txReleased {
			p.handle.Log(shared.LogLevelDebug,
				"On Stream complete reached without a previously initialized context. Passing through")
		}
		return
	}
	// Cover any path where the transaction was not marked done at a callback
	// boundary (internal-error blocks, aborted/reset connections): emit the
	// metrics now.
	if !p.txDone {
		p.recordTxMetrics()
	}
	p.releaseTransaction()
}

// releaseTransaction runs ProcessLogging (phase 5 + audit logging), counts the matched rules and sets
// the matched_rules metadata when they are enabled (OnStreamComplete runs before the access log is
// written), closes the transaction, returning it to Coraza's pool, and marks it as released. It is a
// no-op if there is no transaction.
func (p *wafPlugin) releaseTransaction() {
	if p.txContext == nil {
		return
	}
	p.txContext.ProcessLogging()
	matched := p.txContext.MatchedRules()
	p.metrics.RecordMatchedRules(p.handle, p.authority, matched)
	if p.metadata.matchedRules {
		if ids := matchedRuleIDs(matched); ids != "" {
			p.handle.SetMetadata(p.metadataNamespace, metadataKeyMatchedRules, ids)
		}
	}
	if err := p.txContext.Close(); err != nil {
		p.handle.Log(shared.LogLevelDebug, "Failed to close WAF transaction: %v", err.Error())
	}
	p.metrics.RecordTxReleased(p.handle)
	p.txContext = nil
	p.txReleased = true
}

// trackAndMarkTxDone is deferred at the top of every filter callback.
// It accumulates the time spent in each callback (the full overhead introduced
// by the WAF) and, as soon as the WAF analysis is done, marks the transaction
// done, emitting its metrics. The transaction stays live: audit logging
// (phase 5) and closing are deferred to OnStreamComplete, outside the data path,
// except for long-lived streams (tunnels or SSE), whose transaction is released
// right away.
//
// The WAF analysis is done when:
//   - the WAF raised an interruption in any phase
//   - the rule engine is off: every waf callback early-returns on IsRuleEngineOff
//   - phase 4 has run in full mode
//   - phase 2 has run in request-only mode
//
// Internal-error blocks matching none of these conditions (e.g. a body write
// failure) end the stream right away: their metrics are emitted by the
// OnStreamComplete fallback.
func (p *wafPlugin) trackAndMarkTxDone(start time.Time) {
	if p.txContext == nil {
		return
	}
	if p.txDone {
		// The WAF analysis is already done and metrics have been emitted.
		return
	}
	p.wafElapsed += time.Since(start)
	// The following are all scenarios where no further analysis will run:
	if p.txContext.IsInterrupted() || // the WAF raised an interruption
		p.txContext.IsRuleEngineOff() || // rule engine is off
		p.responseBodyProcessed || // phase 4 has run
		(p.mode == modeRequestOnly && p.requestBodyProcessed) { // phase 2 has run in request-only mode
		p.recordTxMetrics()
		// The WAF does not inspect WebSocket frames or SSE events: once the analysis of a
		// long-lived stream (tunnel or SSE) is done its transaction is idle, yet holding it
		// until the stream ends (often hours) keeps alive whatever memory it grew while
		// serving previous requests, as Coraza pools and reuses transactions. Many long-lived
		// streams can therefore pin a large amount of memory, so release it now.
		//
		// This runs ProcessLogging on the data path: negligible with audit logging off, but
		// with it on, the stream waits for the audit log write. Scheduling the release on the
		// worker instead does not avoid that, as the task runs before the headers are flushed.
		//
		// An interrupted stream ends right away and is released by OnStreamComplete.
		if (p.isTunnel || p.isSSE) && !p.txContext.IsInterrupted() {
			p.releaseTransaction()
		}
	}
}

// recordTxMetrics marks the WAF analysis as done and emits the per-transaction
// metrics as soon as the analysis completes rather than at stream end,
// which for long-lived streams can be far later.
func (p *wafPlugin) recordTxMetrics() {
	p.txDone = true
	if !p.txContext.IsRuleEngineOff() {
		p.metrics.RecordTx(p.handle, p.wafElapsed)
	}
}

func (p *wafPlugin) writeRequestBody(body shared.BodyBuffer) bool {
	if body == nil {
		return true
	}
	for _, chunk := range body.GetChunks() {
		chunkBytes := chunk.ToUnsafeBytes()
		interruption, writtenBytes, err := p.txContext.WriteRequestBody(chunkBytes)
		if err != nil {
			p.handle.Log(shared.LogLevelInfo,
				"Failed to write partial request body to WAF: %v", err.Error())
			p.blockRequest(nil, ctypes.PhaseRequestBody, "waf_internal_error")
			return false
		}
		// Write*Body triggers Process*Body when the bodylimit (Sec*BodyLimit) is reached.
		if interruption != nil {
			switch interruption.Status {
			case 413:
				// If SecRequestBodyLimitAction is Reject, Coraza will return an interruption with status 413 Payload Too Large
				// when the request body limit is exceeded.
				p.blockRequest(interruption, ctypes.PhaseRequestBody, "waf_request_body_overflow")
			default:
				// If SecRequestBodyLimitAction is ProcessPartial, Coraza will process the body and
				// eventually return an interruption.
				p.blockRequest(interruption, ctypes.PhaseRequestBody, "waf_request_body_blocked")
			}
			return false
		}
		if writtenBytes < len(chunkBytes) {
			// writtenBytes < chunk length without an interruption means Coraza hit the body limit under ProcessPartial
			// and ran Process*Body internally with no rule match. Mark the body as processed so
			// the remaining data streams through without further buffering.
			p.requestBodyProcessed = true
			return true
		}
	}
	return true
}

func (p *wafPlugin) enlargeRequestBufferLimitIfNeeded() {
	// If the latest received body is previously buffered, it means the body limit is already evaluated and
	// the buffer limit should be large enough, so we don't need to check again.
	if p.handle.ReceivedBufferedRequestBody() {
		return
	}

	// If we are here, it means we just received a new body segment that is not buffered.
	// In this case we need to check if the buffer limit is large enough
	// to accommodate the whole body seen so far, which includes the previously buffered body and the newly
	// received body.

	currentBufferLimit := p.handle.GetBufferLimit()
	currentTotalBodySize := p.handle.BufferedRequestBody().GetSize() + p.handle.ReceivedRequestBody().GetSize()

	if currentTotalBodySize >= currentBufferLimit {
		newBufferLimit := currentTotalBodySize + 32 // add some headroom to avoid hitting the limit again immediately
		p.handle.Log(shared.LogLevelDebug,
			"Enlarging buffer limit from %d to %d to accommodate request body", currentBufferLimit, newBufferLimit)
		p.handle.SetBufferLimit(newBufferLimit)
	}
}

func (p *wafPlugin) enlargeResponseBufferLimitIfNeeded() {
	// If the latest received body is previously buffered, it means the body limit is already evaluated and
	// the buffer limit should be large enough, so we don't need to check again.
	if p.handle.ReceivedBufferedResponseBody() {
		return
	}

	currentBufferLimit := p.handle.GetBufferLimit()
	currentTotalBodySize := p.handle.BufferedResponseBody().GetSize() + p.handle.ReceivedResponseBody().GetSize()

	if currentTotalBodySize >= currentBufferLimit {
		newBufferLimit := currentTotalBodySize + 32 // add some headroom to avoid hitting the limit again immediately
		p.handle.Log(shared.LogLevelDebug,
			"Enlarging buffer limit from %d to %d to accommodate response body", currentBufferLimit, newBufferLimit)
		p.handle.SetBufferLimit(newBufferLimit)
	}
}

func (p *wafPlugin) handleRequestBody() bool {
	p.requestBodyProcessed = true

	interruption, err := p.txContext.ProcessRequestBody()
	if err != nil {
		p.handle.Log(shared.LogLevelInfo, "Failed to process request body in WAF: %v", err.Error())
		p.blockRequest(nil, ctypes.PhaseRequestBody, "waf_internal_error")
		return false
	}
	if interruption != nil {
		p.blockRequest(interruption, ctypes.PhaseRequestBody, "waf_request_body_blocked")
		return false
	}
	return true
}

func (p *wafPlugin) writeResponseBody(body shared.BodyBuffer) bool {
	if body == nil {
		return true
	}
	for _, chunk := range body.GetChunks() {
		chunkBytes := chunk.ToUnsafeBytes()
		interruption, writtenBytes, err := p.txContext.WriteResponseBody(chunkBytes)
		if err != nil {
			p.handle.Log(shared.LogLevelInfo, "Failed to write partial response body to WAF: %v", err.Error())
			p.blockRequest(nil, ctypes.PhaseResponseBody, "waf_internal_error")
			return false
		}
		// Write*Body triggers Process*Body when the bodylimit (Sec*BodyLimit) is reached.
		if interruption != nil {
			switch interruption.Status {
			case 500:
				// If SecResponseBodyLimitAction is Reject, Coraza will return an interruption with status
				// 500 Internal Server Error when the response body limit is exceeded.
				p.blockRequest(interruption, ctypes.PhaseResponseBody, "waf_response_body_overflow")
			default:
				// If SecResponseBodyLimitAction is ProcessPartial, Coraza will process the body and
				// eventually return an interruption.
				p.blockRequest(interruption, ctypes.PhaseResponseBody, "waf_response_body_blocked")
			}
			return false
		}
		if writtenBytes < len(chunkBytes) {
			// writtenBytes < chunk length without an interruption means Coraza hit the body limit under ProcessPartial
			// and ran Process*Body internally with no rule match. Mark the body as processed so
			// the remaining data streams through without further buffering.
			p.responseBodyProcessed = true
			return true
		}
	}
	return true
}

func (p *wafPlugin) handleResponseBody() bool {
	p.responseBodyProcessed = true

	interruption, err := p.txContext.ProcessResponseBody()
	if err != nil {
		p.handle.Log(shared.LogLevelInfo, "Failed to process response body in WAF: %v", err.Error())
		p.blockRequest(nil, ctypes.PhaseResponseBody, "waf_internal_error")
		return false
	}
	if interruption != nil {
		p.blockRequest(interruption, ctypes.PhaseResponseBody, "waf_response_body_blocked")
		return false
	}

	return true
}

// blockRequest is a helper method to send a local response with the appropriate status and body when a request is blocked by the WAF.
func (p *wafPlugin) blockRequest(interruption *ctypes.Interruption, phase ctypes.RulePhase, reason string) {
	var status int

	if interruption == nil {
		// If we have to block the request without a WAF interruption, that means some internal error happened.
		// In this case we record the metrics without the ruleID.
		status = 500
		p.metrics.RecordBlockInternal(p.handle, p.authority, phase)
	} else {
		status = interruption.Status
		if status == 0 {
			status = 403
		}
		p.metrics.RecordBlockedByRule(p.handle, p.authority, phase, interruption.RuleID)
		p.handle.SetMetadata(p.metadataNamespace, metadataKeyBlockRule, interruption.RuleID)
	}
	p.handle.SetMetadata(p.metadataNamespace, metadataKeyBlockPhase, int(phase))

	var headers [][2]string
	if p.isGRPC {
		// Envoy 1.40 and earlier send a dynamic module's local reply to a gRPC client with
		// grpc-status 0 (OK), which envoyproxy/envoy#48565 fixes. Envoy keeps a grpc-status the
		// reply already carries, so set the one Envoy would map the HTTP status to.
		headers = [][2]string{{"grpc-status", strconv.Itoa(httpToGRPCStatus(status))}}
	}
	p.handle.SendLocalResponse(
		uint32(status), //nolint:gosec // status is validated to be non-zero
		headers,
		nil,
		reason,
	)
}

// isGRPCRequest mirrors Envoy's Grpc::Common::isGrpcRequestHeaders: a :path and a content-type of
// exactly application/grpc or application/grpc+<subtype>. application/grpc-web is not gRPC.
func isGRPCRequest(headers shared.HeaderMap) bool {
	if headers.GetOne(":path").ToUnsafeString() == "" {
		return false
	}
	ct := headers.GetOne("content-type").ToUnsafeString()
	const grpcCT = "application/grpc"
	return strings.HasPrefix(ct, grpcCT) && (len(ct) == len(grpcCT) || ct[len(grpcCT)] == '+')
}

// httpToGRPCStatus mirrors Envoy's Grpc::Utility::httpToGrpcStatus, with a 200 kept as OK as
// envoyproxy/envoy#48565 does, so a gRPC client sees the same status with and without that
// change. It can be removed once the oldest supported Envoy has that change.
func httpToGRPCStatus(status int) int {
	switch status {
	case 200:
		return 0 // OK
	case 400:
		return 13 // INTERNAL
	case 401:
		return 16 // UNAUTHENTICATED
	case 403:
		return 7 // PERMISSION_DENIED
	case 404:
		return 12 // UNIMPLEMENTED
	case 429, 502, 503, 504:
		return 14 // UNAVAILABLE
	default:
		return 2 // UNKNOWN
	}
}

// ExtensionName is the name of the extension that will be used in the `run` command to refer to this embedded plugin.
const ExtensionName = "coraza-waf"

var wellKnownHTTPFilterConfigFactories = map[string]shared.HttpFilterConfigFactory{
	ExtensionName: &wafPluginConfigFactory{},
}

// WellKnownHttpFilterConfigFactories returns the map of well-known HTTP filter config factories.
func WellKnownHttpFilterConfigFactories() map[string]shared.HttpFilterConfigFactory { // nolint:revive
	return wellKnownHTTPFilterConfigFactories
}
