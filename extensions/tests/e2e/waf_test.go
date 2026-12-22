// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package integration

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	internaltesting "github.com/tetratelabs/built-on-envoy/internal/testing"
)

func TestWAFSmoke(t *testing.T) {
	internaltesting.SkipIfEnvoyNotSupportedByExtension(t, "composer")

	const config = `{
	"mode": "FULL",
	"request_uri_path_only": true,
	"directives": [
		"SecRuleEngine On",
		"SecRequestBodyAccess On",
		"SecResponseBodyAccess On",
		"SecResponseBodyMimeType application/json text/plain",
		"SecRule &REQUEST_HEADERS:coraza-e2e \"@eq 0\" \"id:100,phase:1,deny,status:424,log,msg:'Coraza E2E - Missing header'\"",
		"SecRule REQUEST_URI \"@streq /admin\" \"id:101,phase:1,t:lowercase,log,deny,status:403\"",
		"SecRule ARGS:payload \"@streq maliciouspayload\" \"id:102,phase:2,t:lowercase,log,deny,status:403\"",
		"SecRule RESPONSE_HEADERS:pass \"@rx leak\" \"id:103,phase:3,t:lowercase,log,deny,status:403\"",
		"SecRule RESPONSE_BODY \"@contains responsebodycode\" \"id:104,phase:4,t:lowercase,log,deny,status:403\"",
		"SecRule ARGS_NAMES|ARGS \"@detectXSS\" \"id:9411,phase:2,t:none,t:utf8toUnicode,t:urlDecodeUni,t:htmlEntityDecode,t:jsDecode,t:cssDecode,t:removeNulls,log,deny,status:403\"",
		"SecRule ARGS_NAMES|ARGS \"@detectSQLi\" \"id:9421,phase:2,t:none,t:utf8toUnicode,t:urlDecodeUni,t:removeNulls,multiMatch,log,deny,status:403\"",
		"SecRule REQUEST_HEADERS:User-Agent \"@pm grabber masscan\" \"id:9131,phase:1,t:none,log,deny,status:403\"",
		"SecRule REQUEST_METHOD \"@streq POST\" \"id:105,phase:1,log,deny,status:411,msg:'Coraza E2E - 920180 logic',chain\"",
		"SecRule &REQUEST_HEADERS:Content-Length \"@eq 0\" \"chain\"",
		"SecRule &REQUEST_HEADERS:Transfer-Encoding \"@eq 0\"",
		"SecRule REQUEST_METHOD \"@rx ^(?:GET|HEAD)$\" \"id:106,phase:1,log,deny,status:406,msg:'Coraza E2E - 920171 logic',chain\"",
		"SecRule &REQUEST_HEADERS:Transfer-Encoding \"!@eq 0\"",
		"SecRule REQUEST_HEADERS:x-phase2 \"@streq block\" \"id:107,phase:2,log,deny,status:403\""
	]
}`

	ports := internaltesting.FreePorts(t, 2)
	proxyPort, adminPort := ports[0], ports[1]

	internaltesting.RunEnvoy(t, cliBin, proxyPort, adminPort,
		"--log-level", "dynamic_modules:debug",
		// Include '%N' in the log format to see the exact Envoy SHA used in the e2e tests.
		"--log-format", "[%Y-%m-%d %T.%e][%t][%l][%n] [%N][%g:%#] %v",
		"--local", "../../composer/waf",
		"--config", config)

	t.Run("allow_request", func(t *testing.T) {
		url := fmt.Sprintf("http://localhost:%d/status/200", proxyPort)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		require.NoError(t, err)
		req.Header.Set("coraza-e2e", "ok")

		internaltesting.RequireEventuallyRequest(t, req, internaltesting.EqualStatus(200))
	})

	t.Run("block_request_headers", func(t *testing.T) {
		url := fmt.Sprintf("http://localhost:%d/status/200", proxyPort)
		internaltesting.RequireEventuallyGet(t, url, internaltesting.EqualStatus(424))

		url = fmt.Sprintf("http://localhost:%d/admin", proxyPort)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		require.NoError(t, err)
		req.Header.Set("coraza-e2e", "ok")
		internaltesting.RequireEventuallyRequest(t, req, internaltesting.EqualStatus(403))
	})

	t.Run("block_request_body", func(t *testing.T) {
		url := fmt.Sprintf("http://localhost:%d/anything", proxyPort)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader("payload=maliciouspayload"))
		require.NoError(t, err)
		req.Header.Set("content-type", "application/x-www-form-urlencoded")
		req.Header.Set("coraza-e2e", "ok")

		internaltesting.RequireEventuallyRequest(t, req, internaltesting.EqualStatus(403))
	})

	// Envoy answers a gRPC request's local reply with HTTP 200, and a gRPC client reads the result
	// from grpc-status: a block must not arrive as 0 (OK). grpc-web is not gRPC for Envoy and keeps
	// the plain 403. A block in the response phases (rules 103 and 104) is sent through Envoy's
	// direct local reply, a different path from a request-phase block.
	for _, tc := range []struct {
		name          string
		path          string
		contentType   string
		forbiddenBody string
		status        int
		grpcStatus    string
	}{
		{"block_grpc_request", "/admin", "application/grpc", "", http.StatusOK, "7"}, // PERMISSION_DENIED, Envoy's mapping of 403
		{"block_grpc_web_request", "/admin", "application/grpc-web", "", http.StatusForbidden, ""},
		{"block_grpc_response_headers", "/response-headers?pass=leak", "application/grpc", "", http.StatusOK, "7"},
		{"block_grpc_response_body", "/anything", "application/grpc", "responsebodycode", http.StatusOK, "7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := fmt.Sprintf("http://localhost:%d%s", proxyPort, tc.path)
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				// One empty gRPC message: no compression flag and a zero length.
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader("\x00\x00\x00\x00\x00"))
				if !assert.NoError(c, err) {
					return
				}
				req.Header.Set("content-type", tc.contentType)
				req.Header.Set("coraza-e2e", "ok")
				if tc.forbiddenBody != "" {
					req.Header.Set("forbidden-body-content", tc.forbiddenBody)
				}
				resp, err := http.DefaultClient.Do(req)
				if !assert.NoError(c, err) {
					return
				}
				defer resp.Body.Close() // nolint:errcheck
				assert.Equal(c, tc.status, resp.StatusCode)
				assert.Equal(c, tc.grpcStatus, resp.Header.Get("grpc-status"))
			}, time.Minute, 200*time.Millisecond)
		})
	}

	// Envoy removes Transfer-Encoding before the WAF runs; the WAF derives it from the framing.
	// Rules 105 and 106 follow the logic of CRS 920180 and 920171.
	sendChunked := func(t *testing.T, method string, status int) {
		url := fmt.Sprintf("http://localhost:%d/anything", proxyPort)
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			// A new request each attempt: the chunked body can be read only once.
			req, err := http.NewRequestWithContext(t.Context(), method, url, io.NopCloser(strings.NewReader("payload=ok")))
			if !assert.NoError(c, err) {
				return
			}
			req.ContentLength = -1 // unknown length: Go sends Transfer-Encoding: chunked
			req.Header.Set("content-type", "application/x-www-form-urlencoded")
			req.Header.Set("coraza-e2e", "ok")
			resp, err := http.DefaultClient.Do(req)
			if !assert.NoError(c, err) {
				return
			}
			defer resp.Body.Close() // nolint:errcheck
			assert.Equal(c, status, resp.StatusCode)
		}, time.Minute, 200*time.Millisecond)
	}

	t.Run("chunked_post_has_transfer_encoding", func(t *testing.T) {
		sendChunked(t, http.MethodPost, http.StatusOK)
	})

	t.Run("chunked_get_has_transfer_encoding", func(t *testing.T) {
		sendChunked(t, http.MethodGet, http.StatusNotAcceptable)
	})

	// Envoy passes a CONNECT request to the WAF with end_stream=false: the tunnel payload follows as
	// body data, which ends only with the tunnel. A phase 2 rule must still run on its headers.
	t.Run("block_connect_request", func(t *testing.T) {
		status := connectStatus(t, proxyPort, "coraza-e2e: ok\r\nx-phase2: block\r\n")
		require.Equal(t, http.StatusForbidden, status)
	})

	t.Run("block_response_headers", func(t *testing.T) {
		url := fmt.Sprintf("http://localhost:%d/response-headers?pass=leak", proxyPort)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		require.NoError(t, err)
		req.Header.Set("coraza-e2e", "ok")
		internaltesting.RequireEventuallyRequest(t, req, internaltesting.EqualStatus(403))
	})

	t.Run("block_response_body", func(t *testing.T) {
		url := fmt.Sprintf("http://localhost:%d/headers", proxyPort)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		require.NoError(t, err)
		req.Header.Set("coraza-e2e", "ok")
		req.Header.Set("forbidden-body-content", "responsebodycode")
		internaltesting.RequireEventuallyRequest(t, req, internaltesting.EqualStatus(403))
	})
}

// auditLogToEnvoyLog is the log of TestWAFLogToEnvoy, kept for CI when the test fails.
const auditLogToEnvoyLog = "testdata/waf/envoy-log-to-envoy.log"

// TestWAFLogToEnvoy runs SecAuditLogType envoy with log_to_envoy: a request's rule match and its audit record are
// both lines of Envoy's log, on the dynamic_modules logger.
func TestWAFLogToEnvoy(t *testing.T) {
	internaltesting.SkipIfEnvoyNotSupportedByExtension(t, "composer")

	const config = `{
	"log_to_envoy": true,
	"directives": [
		"SecRuleEngine On",
		"SecAuditEngine On",
		"SecAuditLogType envoy",
		"SecAuditLogFormat JSON",
		"SecAuditLogParts AHKZ",
		"SecRule ARGS:e2e \"@streq audit\" \"id:4242,phase:1,log,deny,status:403,msg:'Coraza E2E - log to Envoy'\""
	]
}`

	internaltesting.TestCLIOutputFile.Set(t, auditLogToEnvoyLog)
	ports := internaltesting.FreePorts(t, 2)
	internaltesting.RunEnvoy(t, cliBin, ports[0], ports[1],
		// boe's default is all:error; the rule match (no severity) and the audit record are logged at info.
		"--log-level", "dynamic_modules:info",
		"--log-format", "[%Y-%m-%d %T.%e][%t][%l][%n] %v",
		"--local", "../../composer/waf",
		"--config", config)

	url := fmt.Sprintf("http://localhost:%d/status/200?e2e=audit", ports[0])
	internaltesting.RequireEventuallyGet(t, url, internaltesting.EqualStatus(403))

	// Both are logged when the stream completes, which can be after the client has the response.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		// #nosec G304 G703 -- auditLogToEnvoyLog is this test's own log file
		data, err := os.ReadFile(filepath.Clean(auditLogToEnvoyLog))
		if !assert.NoError(c, err) {
			return
		}
		var match, audit bool
		for _, line := range strings.Split(string(data), "\n") {
			loc := dynamicModulesLine.FindStringIndex(line)
			if loc == nil {
				continue
			}
			msg := line[loc[1]:]
			if strings.HasPrefix(msg, "{") && strings.Contains(msg, `[id \"4242\"]`) {
				match = true
			}
			if strings.HasPrefix(msg, "waf-audit {") && strings.Contains(msg, `"id":4242`) {
				audit = true
			}
		}
		assert.True(c, match, "no rule match for 4242 on Envoy's dynamic_modules logger")
		assert.True(c, audit, "no waf-audit record for 4242 on Envoy's dynamic_modules logger")
	}, 30*time.Second, 200*time.Millisecond)
}

// dynamicModulesLine matches the prefix of a line of Envoy's dynamic_modules logger, at info, in the log format of
// TestWAFLogToEnvoy.
var dynamicModulesLine = regexp.MustCompile(`^\[[^\]]+\]\[\d+\]\[info\]\[dynamic_modules\] `)

// connectStatus sends "CONNECT www.example.com:443" with the given raw header lines and returns the
// status of the response. It fails if no response arrives within 10 seconds.
func connectStatus(t *testing.T, proxyPort int, headers string) int {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("localhost:%d", proxyPort), 5*time.Second)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))

	_, err = fmt.Fprintf(conn, "CONNECT www.example.com:443 HTTP/1.1\r\nHost: www.example.com:443\r\n%s\r\n", headers)
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err, "no response to the CONNECT request")
	_ = resp.Body.Close()
	return resp.StatusCode
}

const (
	envoyLogFmt = "testdata/waf/envoy-%s.log" // one per crs_version alias, so a failed run keeps its log
	// ftwLogFmt is the copy of envoyLogFmt that go-ftw reads: see unescapeLogForFTW.
	ftwLogFmt  = "testdata/waf/envoy-%s.ftw.log"
	albedoLogs = "testdata/waf/albedo.log"
	ftwPort    = 1064
	// goFTW is run with "go run" rather than as a tool of tools/go.mod, so it builds with its own
	// go.mod dependencies: ftw-tests-schema needs a go.yaml.in/yaml/v4 release candidate, while
	// other tools require yaml/v4 v4.0.0, which no longer calls its gopkg.in/yaml.v3 Node hooks.
	// Update the version by hand, since Dependabot does not track it.
	// TODO(nacx): Move FTW back to go tools once it is upgraded to use yaml/v4 v4.0.0
	goFTW = "github.com/coreruleset/go-ftw/v2@v2.8.0"
)

// ftwAliases are the crs_version values of the WAF, each with the go-ftw configuration reviewed
// for its CRS version.
var ftwAliases = map[string]string{
	"latest": "testdata/waf/ftw_latest.yaml",
	"lts":    "testdata/waf/ftw_lts.yaml",
}

// TestFTW runs the CRS regression tests against every CRS version embedded in the WAF, selected
// by its alias. Set FTW_CRS_VERSION to an alias to run a single one (and CRS_DIR to use a local
// CRS checkout of its version).
func TestFTW(t *testing.T) {
	internaltesting.SkipIfEnvoyNotSupportedByExtension(t, "composer")

	aliases := slices.Sorted(maps.Keys(ftwAliases))
	if only := os.Getenv("FTW_CRS_VERSION"); only != "" {
		require.Contains(t, aliases, only, "FTW_CRS_VERSION must be one of the crs_version aliases")
		aliases = []string{only}
	}
	if os.Getenv("CRS_DIR") != "" {
		require.Len(t, aliases, 1, "CRS_DIR requires FTW_CRS_VERSION")
	}
	embedded := embeddedCRSVersions(t)
	require.Len(t, embedded, len(ftwAliases), "every embedded CRS version needs an alias in ftwAliases")

	albedoPort := startAlbedo(t)

	// This env var is used in the tests RunEnvoy to automatically configure "albedo" the test upstream cluster.
	internaltesting.TestUpstreamClusterInsecure.Set(t, "localhost:"+strconv.Itoa(albedoPort))

	for _, alias := range aliases {
		t.Run("CRS "+alias, func(t *testing.T) {
			ftwConf, crsVersion := ftwConfig(t, alias, embedded)
			runFTW(t, alias, crsVersion, ftwConf)
		})
	}
}

func runFTW(t *testing.T, alias, crsVersion, ftwConf string) {
	crsDir := requireCoreRuleSet(t, crsVersion)
	envoyLog := fmt.Sprintf(envoyLogFmt, alias)
	internaltesting.TestCLIOutputFile.Set(t, envoyLog) // Write CLI output to this file in addition to the in-mem buffers.
	ports := internaltesting.FreePorts(t, 1)

	config := fmt.Sprintf(`{
	"mode": "FULL",
	"crs_version": %q,
	"directives": [
		"Include @coraza.conf",
		"Include @ftw.conf",
		"Include @crs-setup.conf",
		"Include @owasp_crs/*.conf"
	]
}`, alias)

	internaltesting.RunEnvoy(t, cliBin, ftwPort, ports[0],
		"--log-level", "dynamic_modules:debug",
		// Include '%N' in the log format to see the exact Envoy SHA used in the e2e tests.
		"--log-format", "[%Y-%m-%d %T.%e][%t][%l][%n] [%N][%g:%#] %v",
		"--local", "../../composer/waf",
		"--config", config)
	requireLoadedCRSVersion(t, envoyLog, alias, crsVersion)
	ftwLog := fmt.Sprintf(ftwLogFmt, alias)
	unescapeLogForFTW(t, envoyLog, ftwLog)

	cmdArgs := []string{
		"run", goFTW,
		"run",
		"-d", crsDir,
		"-l", ftwLog,
		"--config", ftwConf,
		"--show-failures-only",
		"--read-timeout=30s",
		"--wait-for-timeout=0",
		"--max-marker-log-lines=2000",
		"--max-marker-retries=500",
	}
	if runtime.GOOS == "darwin" {
		cmdArgs = append(cmdArgs, "--rate-limit=5ms")
	}
	if debug := os.Getenv("FTW_DEBUG"); debug == "true" {
		cmdArgs = append(cmdArgs, "--debug")
	}
	if include := os.Getenv("FTW_INCLUDE"); include != "" {
		cmdArgs = append(cmdArgs, "-i", include)
	}

	// #nosec G204 G702 -- fixed "go" binary with args built from this test's own env vars
	cmd := exec.Command("go", cmdArgs...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Run())
}

// unescapeLogForFTW copies the lines written to src into dst, with every \" turned into ", until the test ends. The
// WAF logs each rule match as a JSON object, so Coraza's message has its quotes escaped in Envoy's log. go-ftw's
// expect_ids allows for that, but a match_regex such as `\[id "941160"\]` needs the quotes as Coraza writes them.
func unescapeLogForFTW(t *testing.T, src, dst string) {
	t.Helper()
	// #nosec G304 G703 -- src and dst are this test's own log files, from envoyLogFmt and ftwLogFmt
	in, err := os.Open(filepath.Clean(src))
	require.NoError(t, err)
	// #nosec G304 G703 -- see above
	out, err := os.Create(filepath.Clean(dst))
	require.NoError(t, err)

	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		r := bufio.NewReader(in)
		var line []byte
		for {
			chunk, err := r.ReadBytes('\n')
			line = append(line, chunk...)
			if err == nil {
				_, _ = out.Write(bytes.ReplaceAll(line, []byte(`\"`), []byte(`"`)))
				line = line[:0]
				continue
			}
			// At the end of what Envoy has written so far: keep the partial line and wait for more.
			select {
			case <-done:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	t.Cleanup(func() {
		close(done)
		<-stopped
		_ = in.Close()
		_ = out.Close()
	})
}

// requireLoadedCRSVersion checks that the WAF loaded crsVersion for alias, from the
// "using OWASP CRS <version>" line it logs when it builds a WAF for an alias. It fails when
// an alias selects another version than the one its go-ftw configuration was reviewed for.
func requireLoadedCRSVersion(t *testing.T, envoyLog, alias, crsVersion string) {
	t.Helper()
	aliasField := fmt.Sprintf("%q:%q", "crs_version", alias)
	var loaded string
	require.Eventually(t, func() bool {
		// #nosec G304 G703 -- envoyLog is this test's own log file, named after an alias of ftwAliases
		data, err := os.ReadFile(filepath.Clean(envoyLog))
		if err != nil {
			return false
		}
		for _, line := range strings.Split(string(data), "\n") {
			if m := loadedCRSRe.FindStringSubmatch(line); m != nil && strings.Contains(line, aliasField) {
				loaded = m[1]
				return true
			}
		}
		return false
	}, 30*time.Second, 100*time.Millisecond, "the WAF did not log the CRS version it uses for crs_version %q", alias)
	require.Equal(t, crsVersion, loaded, "crs_version %q loads CRS %s, but %s was reviewed for CRS %s",
		alias, loaded, ftwAliases[alias], crsVersion)
}

var loadedCRSRe = regexp.MustCompile(`"using OWASP CRS ([^"]+)"`)

// ftwConfig returns the go-ftw configuration of an alias and the CRS version it was reviewed for,
// from its "# CRS version: <version>" line. A CRS bump fails here until the configuration is
// reviewed: the ignored test IDs change between CRS versions.
func ftwConfig(t *testing.T, alias string, embedded []string) (string, string) {
	t.Helper()
	path := ftwAliases[alias]
	data, err := os.ReadFile(filepath.Clean(path))
	require.NoError(t, err)
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "# CRS version: "); ok {
			v = strings.TrimSpace(v)
			require.Contains(t, embedded, v, "%s was reviewed for CRS %s, which is no longer embedded: "+
				"review its ignored test IDs and update its \"# CRS version:\" line", path, v)
			return path, v
		}
	}
	require.FailNow(t, "no \"# CRS version:\" line in "+path)
	return "", ""
}

// embeddedCRSVersions returns the CRS versions embedded in the WAF, read from the header of
// the tailored setup file of each CRS version (waf/crs/setup/v<version>/@crs-setup.conf).
func embeddedCRSVersions(t *testing.T) []string {
	t.Helper()

	confPaths, err := filepath.Glob(filepath.Join("..", "..", "composer", "waf", "crs", "setup", "v*", "@crs-setup.conf"))
	require.NoError(t, err)
	require.NotEmpty(t, confPaths, "no tailored CRS setup files found")

	var versions []string
	for _, confPath := range confPaths {
		confData, err := os.ReadFile(filepath.Clean(confPath))
		require.NoError(t, err, "failed to read CRS config file")

		var crsVersion string
		for _, line := range strings.Split(string(confData), "\n") {
			if v, ok := strings.CutPrefix(line, "# OWASP CRS ver."); ok {
				crsVersion = strings.TrimSpace(v)
				break
			}
		}
		require.NotEmpty(t, crsVersion, "could not determine WAF CRS version from %s", confPath)
		versions = append(versions, crsVersion)
	}
	return versions
}

// TODO: Do not use go tool but just start the server using the right packages.
func startAlbedo(t *testing.T) int {
	t.Helper()

	buffers := internaltesting.TeeOutput(t, albedoLogs, "Albedo stdout", "Albedo stderr")
	port := internaltesting.FreePorts(t, 1)[0]

	t.Logf("Starting albedo on port %d", port)

	// #nosec G204
	cmd := exec.Command("go", "tool", "-modfile=../../../tools/go.mod", "albedo", "--port", strconv.Itoa(port))
	cmd.Stdout = buffers[0]
	cmd.Stderr = buffers[1]
	// Create a new process group so we can kill boe and all its children
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, cmd.Start())

	// `go tool albedo` may take time on first run (toolchain/module setup). Make
	// sure it is listening before Envoy readiness checks depend on it.
	require.Eventually(t, func() bool {
		resp, err := http.Get(fmt.Sprintf("http://localhost:%d/", port))
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode < http.StatusInternalServerError
	}, 180*time.Second, time.Second, "waiting for albedo listener %d", port)

	t.Cleanup(func() {
		pgid := -cmd.Process.Pid
		_ = syscall.Kill(pgid, syscall.SIGTERM)
	})

	return port
}

// TODO: Do not use go tool but just run FTW using hte right packages.
func requireCoreRuleSet(t *testing.T, crsVersion string) string {
	t.Helper()

	if crsDir := os.Getenv("CRS_DIR"); crsDir != "" {
		require.DirExists(t, crsDir)
		return crsDir
	}

	buffers := internaltesting.DumpLogsOnFail(t, t.TempDir(), "CRS stdout", "CRS stderr")

	crsRef := "v" + crsVersion
	const crsRepo = "https://github.com/coreruleset/coreruleset.git"
	const crsCloneDir = "testdata/waf/coreruleset"
	crsDir := filepath.Join(crsCloneDir, "tests", "regression", "tests")

	if _, err := os.Stat(filepath.Join(crsCloneDir, ".git")); errors.Is(err, os.ErrNotExist) {
		t.Logf("Cloning Core Rule Set %s into coreruleset", crsRef)
		// #nosec G204 G702 -- crsRef is the reviewed CRS version of one of the ftw configurations
		cmd := exec.Command("git", "clone", "--depth", "1", "--branch", crsRef, "--single-branch", crsRepo, crsCloneDir)
		cmd.Stdout = buffers[0]
		cmd.Stderr = buffers[1]
		require.NoError(t, cmd.Run(), "failed to clone Core Rule Set")
	} else {
		t.Logf("Syncing coreruleset to %s", crsRef)
		// #nosec G204 G702 -- crsRef is the reviewed CRS version of one of the ftw configurations
		fetch := exec.Command("git", "-C", crsCloneDir, "fetch", "--depth", "1", "origin",
			fmt.Sprintf("refs/tags/%s:refs/tags/%s", crsRef, crsRef))
		fetch.Stdout = buffers[0]
		fetch.Stderr = buffers[1]
		require.NoError(t, fetch.Run(), "failed to fetch Core Rule Set tag %s", crsRef)

		// #nosec G204 G702 -- crsRef is the reviewed CRS version of one of the ftw configurations
		checkout := exec.Command("git", "-C", crsCloneDir, "checkout", "--detach", "tags/"+crsRef)
		checkout.Stdout = buffers[0]
		checkout.Stderr = buffers[1]
		require.NoError(t, checkout.Run(), "failed to checkout Core Rule Set tag %s", crsRef)
	}

	require.DirExists(t, crsDir, "Core Rule Set checkout exists but %s is missing at %s", crsDir, crsRef)
	return crsDir
}
