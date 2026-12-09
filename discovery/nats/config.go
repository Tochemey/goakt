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
	"crypto/tls"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nats-io/nats.go"

	gerrors "github.com/tochemey/goakt/v4/errors"
	"github.com/tochemey/goakt/v4/internal/validation"
)

const (
	natsPrefix = "nats"             // start of a server address without the TLS scheme
	natsScheme = natsPrefix + "://" // scheme of a server address
	tlsScheme  = "tls://"           // scheme of a server address that requires TLS
	// jwtPrefix starts every JWT: it is the base64url encoding of the opening {" of the JWT header.
	jwtPrefix = "eyJ"
)

// Config represents the nats provider discoConfig
type Config struct {
	// NatsServer defines the nats server in the format nats://host:port or tls://host:port
	NatsServer string
	// NatsSubject defines the custom NATS subject
	NatsSubject string
	// Timeout defines the nodes discovery timeout
	Timeout time.Duration
	// MaxJoinAttempts denotes the maximum number of attempts to connect an existing NATs server
	// Default to 5
	MaxJoinAttempts int
	// ReconnectWait sets the time to backoff after attempting a reconnect
	// to a server that we were already connected to previously.
	// Defaults to 2s.
	ReconnectWait time.Duration
	// specifies the host address
	Host string
	// specifies the discovery port
	DiscoveryPort int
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

// Validate checks whether the given discovery configuration is valid
func (x Config) Validate() error {
	if err := validation.New(validation.FailFast()).
		AddValidator(validation.NewEmptyStringValidator("NatsServer", x.NatsServer)).
		AddValidator(NewServerAddrValidator(x.NatsServer)).
		AddValidator(validation.NewEmptyStringValidator("NatsSubject", x.NatsSubject)).
		AddValidator(validation.NewEmptyStringValidator("Host", x.Host)).
		AddAssertion(x.DiscoveryPort > 0, "DiscoveryPort is invalid").
		Validate(); err != nil {
		return err
	}

	return x.validateCredentials()
}

// ServerAddrValidator helps validates the NATs server address
type ServerAddrValidator struct {
	server string
}

// NewServerAddrValidator validates the nats server address
func NewServerAddrValidator(server string) validation.Validator {
	return &ServerAddrValidator{server: server}
}

// Validate execute the validation code
func (x *ServerAddrValidator) Validate() error {
	hostAndPort, found := strings.CutPrefix(x.server, tlsScheme)
	if !found && strings.HasPrefix(x.server, natsPrefix) {
		_, hostAndPort, found = strings.Cut(x.server, natsScheme)
	}

	if !found {
		return fmt.Errorf("invalid nats server address: %s", redactCredentials(x.server))
	}

	err := validation.NewTCPAddressValidator(hostAndPort).Validate()
	if err != nil && strings.Contains(hostAndPort, "@") {
		// the validator quotes the whole address, credentials included
		return gerrors.NewErrInvalidTCPAddress(redactCredentials(hostAndPort))
	}

	return err
}

// validateCredentials checks that at most one credential source is set and that its file can be
// read and holds a credential. It accepts any URL when no credential is set. Its errors never
// contain a secret.
func (x Config) validateCredentials() error {
	sources := 0

	for _, set := range [...]bool{
		x.CredentialsFile != "",
		x.NKeySeedFile != "",
		x.Username != "" || x.Password != "",
		x.Token != "",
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
		AddAssertion((x.Username == "") == (x.Password == ""), "Username and Password must be set together").
		AddAssertion(!strings.Contains(x.NatsServer, "@"), "credentials cannot be set both in NatsServer and in the configuration").
		Validate(); err != nil {
		return err
	}

	// nats.go reads the credential file when the option is applied, so a scratch
	// value checks the file the way the connection will read it
	opts := new(nats.Options)
	if err := x.applySecurity(opts); err != nil {
		return err
	}

	if x.CredentialsFile == "" {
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
func (x Config) applySecurity(opts *nats.Options) error {
	if x.TLS != nil {
		// clone so that the connection never shares the caller's configuration
		opts.Secure = true
		opts.TLSConfig = x.TLS.Clone()
	}

	switch {
	case x.CredentialsFile != "":
		if err := nats.UserCredentials(x.CredentialsFile)(opts); err != nil {
			return fmt.Errorf("invalid CredentialsFile: %w", err)
		}
	case x.NKeySeedFile != "":
		option, err := nats.NkeyOptionFromSeed(x.NKeySeedFile)
		if err != nil {
			return fmt.Errorf("invalid NKeySeedFile: %w", err)
		}

		return option(opts)
	case x.Username != "":
		return nats.UserInfo(x.Username, x.Password)(opts)
	case x.Token != "":
		return nats.Token(x.Token)(opts)
	}

	return nil
}

// redactCredentials masks everything that precedes the host in a server address
// carrying credentials.
func redactCredentials(server string) string {
	if i := strings.LastIndexByte(server, '@'); i >= 0 {
		return "xxxxx" + server[i:]
	}

	return server
}

// enforce compilation error
var _ validation.Validator = (*ServerAddrValidator)(nil)
