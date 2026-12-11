/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package proxmox

import (
	"crypto/tls"
	"net/http"
	"time"

	"github.com/tjjh89017/vrouter-operator/internal/provider/endpoint"
)

// requestTimeout bounds each Proxmox API request.
const requestTimeout = 30 * time.Second

// maxIdleConnsPerHost keeps enough idle connections per Proxmox endpoint for
// the concurrent reconcile workers of the three controllers that call the
// Proxmox API. The default of 2 would close and reopen connections whenever
// more than 2 requests to one endpoint overlap. The transport-wide
// MaxIdleConns (100) and IdleConnTimeout (90s) of http.DefaultTransport still
// bound the pool.
const maxIdleConnsPerHost = 16

// One client per TLS verification mode, built once and shared by every
// ProxmoxCluster. Both are assigned only here and never reassigned;
// http.Client and http.Transport are safe for concurrent use.
//
// Sharing is safe across clusters because the transport holds no
// credentials: each request carries its cluster's API token in its own
// Authorization header. The transport pools connections per scheme and
// host:port, and the two modes never share a pool, so a connection set up
// without certificate verification is never reused for a cluster that
// requires it.
var (
	verifiedClient = newHTTPClient(false)
	insecureClient = newHTTPClient(true)
)

func newHTTPClient(insecureSkipTLSVerify bool) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: insecureSkipTLSVerify} //nolint:gosec
	transport.MaxIdleConnsPerHost = maxIdleConnsPerHost
	return &http.Client{Transport: transport, Timeout: requestTimeout}
}

// HTTPClient returns the shared Proxmox API client for the given
// insecureSkipTLSVerify setting. Callers must set the Authorization header on
// every request and must not modify the returned client.
func HTTPClient(insecureSkipTLSVerify bool) *http.Client {
	if insecureSkipTLSVerify {
		return insecureClient
	}
	return verifiedClient
}

// GatedHTTPClient returns a Proxmox API client that shares the pooled
// transport of HTTPClient(insecureSkipTLSVerify) and sends each request
// through the gate of endpoints: a request to an endpoint that did not
// answer a recent request fails at once. timeout bounds each request; zero
// means the default of 30 s. A nil endpoints gives no gate.
func GatedHTTPClient(insecureSkipTLSVerify bool, endpoints *endpoint.Registry, timeout time.Duration) *http.Client {
	shared := HTTPClient(insecureSkipTLSVerify)
	if timeout <= 0 {
		timeout = requestTimeout
	}
	if endpoints == nil {
		return &http.Client{Transport: shared.Transport, Timeout: timeout}
	}
	// The gate bounds each request itself; see endpoint.WrapTransport.
	return &http.Client{Transport: endpoints.WrapTransport(shared.Transport, timeout)}
}
