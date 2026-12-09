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
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
)

func TestConfigValidate(t *testing.T) {
	t.Run("valid config", func(t *testing.T) {
		config := &Config{
			URL:            "nats://127.0.0.1:4222",
			Bucket:         defaultBucket,
			TTL:            5 * time.Second,
			Timeout:        5 * time.Second,
			ConnectTimeout: 5 * time.Second,
		}
		require.NoError(t, config.Validate())
	})

	t.Run("invalid config", func(t *testing.T) {
		config := &Config{}
		require.Error(t, config.Validate())
	})
}

func TestConfigSanitize(t *testing.T) {
	config := &Config{}
	config.Sanitize()

	require.NotNil(t, config.Context)
	require.Equal(t, defaultBucket, config.Bucket)
	require.Equal(t, 5*time.Second, config.ConnectTimeout)
	require.Equal(t, 5*time.Second, config.Timeout)

	config = &Config{
		Context:        context.Background(),
		Bucket:         "custom_bucket",
		ConnectTimeout: 2 * time.Second,
		Timeout:        3 * time.Second,
	}
	config.Sanitize()

	require.Equal(t, "custom_bucket", config.Bucket)
	require.Equal(t, 2*time.Second, config.ConnectTimeout)
	require.Equal(t, 3*time.Second, config.Timeout)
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
		{name: "TLS with credentials in the URL", config: Config{URL: "nats://user:s3cr3t@127.0.0.1:4222", TLS: &tls.Config{}}}, //nolint:gosec // test address
		{name: "credentials file and nkey seed file", config: Config{CredentialsFile: fixture("user.creds"), NKeySeedFile: fixture("user.nk")}, err: "only one of"},
		{name: "credentials file and username", config: Config{CredentialsFile: fixture("user.creds"), Username: "goakt", Password: "s3cr3t"}, err: "only one of"},
		{name: "credentials file and token", config: Config{CredentialsFile: fixture("user.creds"), Token: "s3cr3t"}, err: "only one of"},
		{name: "nkey seed file and username", config: Config{NKeySeedFile: fixture("user.nk"), Username: "goakt", Password: "s3cr3t"}, err: "only one of"},
		{name: "nkey seed file and token", config: Config{NKeySeedFile: fixture("user.nk"), Token: "s3cr3t"}, err: "only one of"},
		{name: "username and token", config: Config{Username: "goakt", Password: "s3cr3t", Token: "s3cr3t"}, err: "only one of"},
		{name: "username without password", config: Config{Username: "goakt"}, err: "must be set together"},
		{name: "password without username", config: Config{Password: "s3cr3t"}, err: "must be set together"},
		{name: "token and credentials in the URL", config: Config{URL: "nats://user:s3cr3t@127.0.0.1:4222", Token: "s3cr3t"}, err: "cannot be set both"},                              //nolint:gosec // test address
		{name: "token and credentials in the second URL", config: Config{URL: "nats://127.0.0.1:4222,nats://user:s3cr3t@127.0.0.1:4223", Token: "s3cr3t"}, err: "cannot be set both"}, //nolint:gosec // test address
		{name: "missing credentials file", config: Config{CredentialsFile: fixture("missing.creds")}, err: "invalid CredentialsFile"},
		{name: "nkey seed file as credentials file", config: Config{CredentialsFile: fixture("user.nk")}, err: "invalid CredentialsFile"},
		{name: "empty credentials file", config: Config{CredentialsFile: emptyFile}, err: "invalid CredentialsFile"},
		{name: "missing nkey seed file", config: Config{NKeySeedFile: fixture("missing.nk")}, err: "invalid NKeySeedFile"},
		{name: "nkey seed file without a seed", config: Config{NKeySeedFile: fixture("token.conf")}, err: "invalid NKeySeedFile"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			config := tc.config
			config.TTL = time.Second

			if config.URL == "" {
				config.URL = "nats://127.0.0.1:4222"
			}

			config.Sanitize()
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
	t.Run("no setting leaves the options unchanged", func(t *testing.T) {
		config := &Config{URL: "nats://127.0.0.1:4222"}
		opts := nats.GetDefaultOptions()
		require.NoError(t, config.applySecurity(&opts))
		require.Equal(t, nats.GetDefaultOptions(), opts)
	})

	t.Run("the caller's TLS configuration is cloned", func(t *testing.T) {
		config := &Config{TLS: &tls.Config{ServerName: "nats.local"}} //nolint:gosec // never used for a handshake
		opts := nats.GetDefaultOptions()
		require.NoError(t, config.applySecurity(&opts))
		require.True(t, opts.Secure)
		require.NotSame(t, config.TLS, opts.TLSConfig)
		require.Equal(t, "nats.local", opts.TLSConfig.ServerName)
	})

	t.Run("configurations stay comparable", func(t *testing.T) {
		first, second := Config{Token: "a"}, Config{Token: "a"}
		require.True(t, first == second)

		second.Token = "b"
		require.False(t, first == second)
	})
}
