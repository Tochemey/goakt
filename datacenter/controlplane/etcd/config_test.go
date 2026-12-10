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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestConfigValidate(t *testing.T) {
	t.Run("valid config", func(t *testing.T) {
		config := &Config{
			Endpoints:   []string{"http://127.0.0.1:2379"},
			Namespace:   defaultNamespace,
			TTL:         5 * time.Second,
			DialTimeout: 5 * time.Second,
			Timeout:     5 * time.Second,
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
	require.Equal(t, defaultNamespace, config.Namespace)
	require.Equal(t, 5*time.Second, config.DialTimeout)
	require.Equal(t, 5*time.Second, config.Timeout)

	config = &Config{
		Context:     context.Background(),
		Namespace:   "/custom",
		DialTimeout: 2 * time.Second,
		Timeout:     3 * time.Second,
	}
	config.Sanitize()

	require.Equal(t, "/custom", config.Namespace)
	require.Equal(t, 2*time.Second, config.DialTimeout)
	require.Equal(t, 3*time.Second, config.Timeout)
}

func TestConfigSecurity(t *testing.T) {
	testCases := []struct {
		name   string
		config Config
		err    string // expected error, empty when the configuration is valid
	}{
		{name: "no setting with an http endpoint", config: Config{Endpoints: []string{"http://127.0.0.1:2379"}}},
		{name: "username and password with an http endpoint", config: Config{Endpoints: []string{"http://127.0.0.1:2379"}, Username: "user", Password: "pass"}},
		{name: "TLS with an https endpoint", config: Config{Endpoints: []string{"https://127.0.0.1:2379"}, TLS: &tls.Config{}}},
		{name: "TLS with an endpoint without scheme", config: Config{Endpoints: []string{"127.0.0.1:2379"}, TLS: &tls.Config{}}},
		{name: "TLS with an http endpoint", config: Config{Endpoints: []string{"http://127.0.0.1:2379"}, TLS: &tls.Config{}}, err: "the first endpoint must be an https endpoint to use TLS"},
		{name: "TLS with an upper-case http endpoint", config: Config{Endpoints: []string{"HTTP://127.0.0.1:2379"}, TLS: &tls.Config{}}, err: "the first endpoint must be an https endpoint to use TLS"},
		{name: "TLS with an http endpoint before an https one", config: Config{Endpoints: []string{"http://127.0.0.1:2379", "https://127.0.0.1:2380"}, TLS: &tls.Config{}}, err: "the first endpoint must be an https endpoint to use TLS"},
		{name: "TLS with an http endpoint after an https one", config: Config{Endpoints: []string{"https://127.0.0.1:2379", "http://127.0.0.1:2380"}, TLS: &tls.Config{}}},
		{name: "https endpoint", config: Config{Endpoints: []string{"https://127.0.0.1:2379"}}},
		{name: "https endpoint after an http one", config: Config{Endpoints: []string{"http://127.0.0.1:2379", "https://127.0.0.1:2380"}}, err: "the first endpoint must be an https endpoint to use TLS"},
		{name: "https endpoint after one without scheme", config: Config{Endpoints: []string{"127.0.0.1:2379", "https://127.0.0.1:2380"}}, err: "the first endpoint must be an https endpoint to use TLS"},
		{name: "https endpoint before one without scheme", config: Config{Endpoints: []string{"https://127.0.0.1:2379", "127.0.0.1:2380"}}},
		{name: "no endpoint", config: Config{TLS: &tls.Config{}}, err: "Endpoints must not be empty"},
		{name: "username without password", config: Config{Endpoints: []string{"127.0.0.1:2379"}, Username: "user"}, err: "Username and Password must be set together"},
		{name: "password without username", config: Config{Endpoints: []string{"127.0.0.1:2379"}, Password: "pass"}, err: "Username and Password must be set together"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			config := tc.config
			config.TTL = 5 * time.Second
			config.Sanitize()

			err := config.Validate()
			if tc.err == "" {
				require.NoError(t, err)
				return
			}

			require.EqualError(t, err, tc.err)
		})
	}
}
