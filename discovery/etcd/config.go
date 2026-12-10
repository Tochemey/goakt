// MIT License
//
// Copyright (c) 2022-2026 GoAkt Team
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in all
// copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
// SOFTWARE.

package etcd

import (
	"context"
	"crypto/tls"
	"slices"
	"strings"
	"time"

	"github.com/tochemey/goakt/v4/internal/validation"
)

const (
	httpScheme  = "http://"  // scheme of an endpoint reached in plain text
	httpsScheme = "https://" // scheme of an endpoint reached over TLS
)

// Config holds configuration for etcd service discovery
type Config struct {
	// Context specifies the long-lived execution context for etcd operations,
	// including the lease keep-alive. Must outlive the provider — if it is
	// cancelled, the lease keep-alive stops and the node is removed from etcd.
	// If nil, context.Background() will be used.
	Context context.Context
	// Endpoints is a list of etcd cluster endpoints
	Endpoints []string
	// ActorSystemName is the name of the actor system.
	// It is used as the namespace prefix under which nodes register in etcd.
	ActorSystemName string
	// Host is the hostname or IP address of the actor system.
	Host string
	// DiscoveryPort is the TCP port on which the actor system listens
	// for service discovery requests.
	DiscoveryPort int
	// TTL is the time-to-live for the registration lease in seconds
	TTL int64
	// TLS configuration (optional). Set RootCAs to trust a private CA and Certificates to
	// present a client certificate. The first endpoint must then be an https one or have
	// no scheme, because the etcd client applies its transport to every endpoint.
	TLS *tls.Config
	// DialTimeout for etcd client connections
	DialTimeout time.Duration
	// Username for etcd authentication (optional). Set it together with Password.
	Username string
	// Password for etcd authentication (optional). Set it together with Username.
	Password string
	// Timeout for etcd operations
	Timeout time.Duration
}

var _ validation.Validator = (*Config)(nil)

// Validate implements validation.Validator.
func (c *Config) Validate() error {
	return validation.New(validation.FailFast()).
		AddValidator(validation.NewEmptyStringValidator("ActorSystemName", c.ActorSystemName)).
		AddValidator(validation.NewEmptyStringValidator("Host", c.Host)).
		AddAssertion(c.DiscoveryPort > 0, "DiscoveryPort is invalid").
		AddAssertion(c.TTL > 0, "TTL must be greater than 0").
		AddAssertion(c.DialTimeout > 0, "DialTimeout must be greater than 0").
		AddAssertion(c.Timeout > 0, "Timeout must be greater than 0").
		AddAssertion(len(c.Endpoints) > 0, "Endpoints must not be empty").
		AddAssertion((c.Username == "") == (c.Password == ""), "Username and Password must be set together").
		AddAssertion(!c.dropsTLS(), "the first endpoint must be an https endpoint to use TLS").
		Validate()
}

// dropsTLS reports whether the etcd client would connect in plain text although TLS or an https
// endpoint is set. The client takes the transport of all its connections from the first endpoint:
// TLS for https, plain text for http, and for any other endpoint TLS only when TLS is set.
func (c *Config) dropsTLS() bool {
	if len(c.Endpoints) == 0 {
		return false
	}

	first := c.Endpoints[0]
	if isHTTPS(first) || (c.TLS != nil && !hasScheme(first, httpScheme)) {
		return false
	}

	return c.TLS != nil || slices.ContainsFunc(c.Endpoints, isHTTPS)
}

// isHTTPS reports whether endpoint has the https scheme.
func isHTTPS(endpoint string) bool {
	return hasScheme(endpoint, httpsScheme)
}

// hasScheme reports whether endpoint starts with scheme, in any case.
func hasScheme(endpoint, scheme string) bool {
	return strings.HasPrefix(strings.ToLower(endpoint), scheme)
}
