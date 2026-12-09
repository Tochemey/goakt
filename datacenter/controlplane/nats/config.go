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

package nats

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/tochemey/goakt/v4/internal/validation"
)

const (
	defaultBucket = "goakt_datacenters"
	// jwtPrefix starts every JWT: it is the base64url encoding of the opening {" of the JWT header.
	jwtPrefix = "eyJ"
)

// Config holds configuration for the NATS JetStream control plane provider.
type Config struct {
	// Context specifies the execution context for NATS operations.
	// If nil, context.Background() will be used.
	Context context.Context
	// URL is the NATS server URL (e.g. nats://127.0.0.1:4222).
	URL string
	// Bucket is the JetStream KeyValue bucket name for datacenter records.
	// Must be alphanumeric, dashes, or underscores. Defaults to goakt_datacenters.
	Bucket string
	// TTL is the time-to-live for keys; each Put/Update resets the key age.
	// Used as bucket TTL for liveness.
	TTL time.Duration
	// Timeout sets the timeout for NATS/JetStream operations.
	Timeout time.Duration
	// ConnectTimeout sets the timeout for establishing the NATS connection.
	ConnectTimeout time.Duration
	// TLS configures the client side of the TLS connection to the NATS server (optional).
	// Set RootCAs to trust a private CA and Certificates to present a client certificate
	// for mutual TLS. When set, the connection requires TLS whatever the URL scheme.
	TLS *tls.Config
	// CredentialsFile is the path to a NATS credentials file (.creds) holding a user JWT
	// and its NKey seed (optional). Environment variables and a leading ~ are expanded.
	CredentialsFile string
	// NKeySeedFile is the path to a file holding an NKey user seed (optional).
	// The path is used as given, without expansion.
	NKeySeedFile string
	// Username sets the user for user/password authentication (optional).
	Username string
	// Password sets the password for user/password authentication (optional).
	Password string //nolint:gosec // internal config struct, never serialized
	// Token sets the token for token authentication (optional).
	Token string //nolint:gosec // internal config struct, never serialized
}

var _ validation.Validator = (*Config)(nil)

// Validate implements validation.Validator.
func (c *Config) Validate() error {
	if err := validation.New(validation.FailFast()).
		AddAssertion(strings.TrimSpace(c.URL) != "", "URL must not be empty").
		AddAssertion(c.TTL >= time.Second, "TTL must be at least 1s").
		AddAssertion(c.Timeout > 0, "Timeout must be greater than 0").
		AddAssertion(c.ConnectTimeout > 0, "ConnectTimeout must be greater than 0").
		Validate(); err != nil {
		return err
	}

	return c.validateCredentials()
}

// Sanitize sets defaults for empty fields.
func (c *Config) Sanitize() {
	if c.Context == nil {
		c.Context = context.Background()
	}
	if strings.TrimSpace(c.Bucket) == "" {
		c.Bucket = defaultBucket
	}
	if c.ConnectTimeout == 0 {
		c.ConnectTimeout = 5 * time.Second
	}
	if c.Timeout == 0 {
		c.Timeout = 5 * time.Second
	}
}

// validateCredentials checks that at most one credential source is set and that its file can be
// read and holds a credential. It accepts any URL when no credential is set. Its errors never
// contain a secret.
func (c *Config) validateCredentials() error {
	sources := 0

	for _, set := range [...]bool{
		c.CredentialsFile != "",
		c.NKeySeedFile != "",
		c.Username != "" || c.Password != "",
		c.Token != "",
	} {
		if set {
			sources++
		}
	}

	if sources == 0 {
		return nil
	}

	if err := validation.New(validation.FailFast()).
		AddAssertion(sources == 1, "only one of CredentialsFile, NKeySeedFile, Username/Password and Token can be set").
		AddAssertion((c.Username == "") == (c.Password == ""), "Username and Password must be set together").
		AddAssertion(!strings.Contains(c.URL, "@"), "credentials cannot be set both in URL and in the configuration").
		Validate(); err != nil {
		return err
	}

	// nats.go reads the credential file when the option is applied, so a scratch
	// value checks the file the way the connection will read it
	opts := new(nats.Options)
	if err := c.applySecurity(opts); err != nil {
		return err
	}

	if c.CredentialsFile == "" {
		return nil
	}

	// nats.go takes the whole file for the JWT when it finds none in it: it would send an
	// NKey seed to the server, and connect without authentication when the file is empty
	if jwt, err := opts.UserJWT(); err != nil || !strings.HasPrefix(jwt, jwtPrefix) {
		return errors.New("invalid CredentialsFile: no user JWT found")
	}

	return nil
}

// applySecurity sets the TLS and authentication settings on opts and leaves every other option
// as it is. It has the signature of nats.Option.
func (c *Config) applySecurity(opts *nats.Options) error {
	if c.TLS != nil {
		// clone so that the connection never shares the caller's configuration
		opts.Secure = true
		opts.TLSConfig = c.TLS.Clone()
	}

	switch {
	case c.CredentialsFile != "":
		if err := nats.UserCredentials(c.CredentialsFile)(opts); err != nil {
			return fmt.Errorf("invalid CredentialsFile: %w", err)
		}
	case c.NKeySeedFile != "":
		option, err := nats.NkeyOptionFromSeed(c.NKeySeedFile)
		if err != nil {
			return fmt.Errorf("invalid NKeySeedFile: %w", err)
		}

		return option(opts)
	case c.Username != "":
		return nats.UserInfo(c.Username, c.Password)(opts)
	case c.Token != "":
		return nats.Token(c.Token)(opts)
	}

	return nil
}
