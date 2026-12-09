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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gerrors "github.com/tochemey/goakt/v4/errors"
)

func TestConfig(t *testing.T) {
	t.Run("With valid configuration", func(t *testing.T) {
		config := &Config{
			NatsServer:    "nats://127.0.0.1:2322",
			NatsSubject:   "nats-subject",
			Host:          "host",
			DiscoveryPort: 123,
		}
		assert.NoError(t, config.Validate())
	})
	t.Run("With invalid nats address server", func(t *testing.T) {
		config := &Config{
			NatsServer:    "127.0.0.1:2322",
			NatsSubject:   "nats-subject",
			Host:          "host",
			DiscoveryPort: 123,
		}
		assert.Error(t, config.Validate())
	})
	t.Run("With invalid nats server address", func(t *testing.T) {
		config := &Config{
			NatsServer:    "nats://:2322",
			NatsSubject:   "nats-subject",
			Host:          "host",
			DiscoveryPort: 123,
		}
		assert.Error(t, config.Validate())
	})
	t.Run("With invalid configuration", func(t *testing.T) {
		config := &Config{
			NatsServer:  "nats://127.0.0.1:2322",
			NatsSubject: "nats-subject",
		}
		assert.Error(t, config.Validate())
	})
}

func TestConfigCredentials(t *testing.T) {
	emptyFile := filepath.Join(t.TempDir(), "empty.creds")
	require.NoError(t, os.WriteFile(emptyFile, nil, 0o600))

	testCases := []struct {
		name   string
		config Config
		err    string // expected error fragment, empty when the configuration is valid
	}{
		{name: "credentials file", config: Config{CredentialsFile: fixture("user.creds")}},
		{name: "nkey seed file", config: Config{NKeySeedFile: fixture("user.nk")}},
		{name: "username and password", config: Config{Username: "goakt", Password: "s3cr3t"}},
		{name: "token", config: Config{Token: "s3cr3t"}},
		{name: "TLS with credentials in the URL", config: Config{NatsServer: "nats://s3cr3t@127.0.0.1:4222", TLS: &tls.Config{}}},
		{name: "credentials file and nkey seed file", config: Config{CredentialsFile: fixture("user.creds"), NKeySeedFile: fixture("user.nk")}, err: "only one of"},
		{name: "credentials file and username", config: Config{CredentialsFile: fixture("user.creds"), Username: "goakt", Password: "s3cr3t"}, err: "only one of"},
		{name: "credentials file and token", config: Config{CredentialsFile: fixture("user.creds"), Token: "s3cr3t"}, err: "only one of"},
		{name: "nkey seed file and username", config: Config{NKeySeedFile: fixture("user.nk"), Username: "goakt", Password: "s3cr3t"}, err: "only one of"},
		{name: "nkey seed file and token", config: Config{NKeySeedFile: fixture("user.nk"), Token: "s3cr3t"}, err: "only one of"},
		{name: "username and token", config: Config{Username: "goakt", Password: "s3cr3t", Token: "s3cr3t"}, err: "only one of"},
		{name: "username without password", config: Config{Username: "goakt"}, err: "must be set together"},
		{name: "password without username", config: Config{Password: "s3cr3t"}, err: "must be set together"},
		{name: "token and credentials in the URL", config: Config{NatsServer: "nats://s3cr3t@127.0.0.1:4222", Token: "s3cr3t"}, err: "cannot be set both"},
		{name: "missing credentials file", config: Config{CredentialsFile: fixture("missing.creds")}, err: "invalid CredentialsFile"},
		{name: "nkey seed file as credentials file", config: Config{CredentialsFile: fixture("user.nk")}, err: "invalid CredentialsFile"},
		{name: "empty credentials file", config: Config{CredentialsFile: emptyFile}, err: "invalid CredentialsFile"},
		{name: "missing nkey seed file", config: Config{NKeySeedFile: fixture("missing.nk")}, err: "invalid NKeySeedFile"},
		{name: "nkey seed file without a seed", config: Config{NKeySeedFile: fixture("token.conf")}, err: "invalid NKeySeedFile"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			config := tc.config
			config.NatsSubject = "nats-subject"
			config.Host = "host"
			config.DiscoveryPort = 123

			if config.NatsServer == "" {
				config.NatsServer = "nats://127.0.0.1:4222"
			}

			err := config.Validate()
			if tc.err == "" {
				require.NoError(t, err)
				return
			}

			require.ErrorContains(t, err, tc.err)
			require.NotContains(t, err.Error(), "s3cr3t")
		})
	}
}

func TestConfigApplySecurity(t *testing.T) {
	t.Run("With no setting the options are unchanged", func(t *testing.T) {
		opts := nats.GetDefaultOptions()
		require.NoError(t, Config{NatsServer: "nats://127.0.0.1:4222"}.applySecurity(&opts))
		require.Equal(t, nats.GetDefaultOptions(), opts)
	})
	t.Run("With TLS the caller's configuration is cloned", func(t *testing.T) {
		config := Config{TLS: &tls.Config{ServerName: "nats.local"}} //nolint:gosec // never used for a handshake
		opts := nats.GetDefaultOptions()
		require.NoError(t, config.applySecurity(&opts))
		require.True(t, opts.Secure)
		require.NotSame(t, config.TLS, opts.TLSConfig)
		require.Equal(t, "nats.local", opts.TLSConfig.ServerName)
	})
	t.Run("Configurations stay comparable", func(t *testing.T) {
		first, second := Config{Token: "a"}, Config{Token: "a"}
		require.True(t, first == second)

		second.Token = "b"
		require.False(t, first == second)
	})
}

func TestServerAddrValidator(t *testing.T) {
	testCases := []struct {
		server string
		err    string // expected error, empty when the address is valid
	}{
		{server: "nats://127.0.0.1:4222"},
		{server: "nats://s3cr3t@127.0.0.1:4222"},
		{server: "tls://127.0.0.1:4222"},
		{server: "tls://s3cr3t@127.0.0.1:4222"},
		{server: "nats://user:s3cr3t@127.0.0.1:4222", err: "address=(xxxxx@127.0.0.1:4222) invalid TCP address"}, //nolint:gosec // test address
		{server: "tls://user:s3cr3t@127.0.0.1:4222", err: "address=(xxxxx@127.0.0.1:4222) invalid TCP address"},  //nolint:gosec // test address
		{server: "http://user:s3cr3t@127.0.0.1:4222", err: "invalid nats server address: xxxxx@127.0.0.1:4222"},  //nolint:gosec // test address
		{server: "nats-server:4222", err: "invalid nats server address: nats-server:4222"},
		{server: "http://nats://127.0.0.1:4222", err: "invalid nats server address: http://nats://127.0.0.1:4222"},
		{server: "nats", err: "invalid nats server address: nats"},
		{server: "127.0.0.1:4222", err: "invalid nats server address: 127.0.0.1:4222"},
		{server: "nats://:4222", err: "address=(:4222) invalid TCP address"},
		{server: "tls://127.0.0.1", err: "address=(127.0.0.1) invalid TCP address"},
	}

	for _, tc := range testCases {
		t.Run(tc.server, func(t *testing.T) {
			err := NewServerAddrValidator(tc.server).Validate()
			if tc.err == "" {
				require.NoError(t, err)
				return
			}

			require.ErrorContains(t, err, tc.err)
			require.NotContains(t, err.Error(), "s3cr3t")
			require.Equal(t, strings.HasPrefix(tc.err, "address="), errors.Is(err, gerrors.ErrInvalidTCPAddress))
		})
	}
}
