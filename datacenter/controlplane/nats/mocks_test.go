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
	"path/filepath"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/stretchr/testify/require"
)

const (
	certsDir    = "../../../test/data/certs" // TLS fixtures
	fixturesDir = "../../../test/data/nats"  // NATS server configurations and credentials
	natsScheme  = "nats://"                  // scheme of a server address
	tlsScheme   = "tls://"                   // scheme of a server address that requires TLS
)

// fixture returns the path of a file of the NATS fixture directory.
func fixture(name string) string {
	return filepath.Join(fixturesDir, name)
}

// startSecuredNatsServer starts an embedded JetStream server with the authentication of the given
// fixture configuration. It requires TLS when tlsConfig is set.
func startSecuredNatsServer(t *testing.T, configFile string, tlsConfig *tls.Config) *natsserver.Server {
	t.Helper()

	opts, err := natsserver.ProcessConfigFile(fixture(configFile))
	require.NoError(t, err)

	opts.Host = "127.0.0.1"
	opts.Port = -1
	opts.NoLog = true
	opts.NoSigs = true
	opts.JetStream = true
	opts.StoreDir = t.TempDir()
	opts.TLSConfig = tlsConfig

	server, err := natsserver.NewServer(opts)
	require.NoError(t, err)

	server.Start()
	t.Cleanup(server.Shutdown)
	require.True(t, server.ReadyForConnections(10*time.Second))
	return server
}

// securedConfig returns a control plane configuration for server without any credential.
func securedConfig(server *natsserver.Server, scheme string) *Config {
	return &Config{
		URL: scheme + server.Addr().String(),
		TTL: 10 * time.Second,
	}
}

// requireRoundTrip connects with config, stores a record and reads it back.
func requireRoundTrip(t *testing.T, config *Config) {
	t.Helper()

	controlPlane, err := NewControlPlane(config)
	require.NoError(t, err)

	record := newRecord(nextID())
	_, _, err = controlPlane.Register(context.Background(), record)
	require.NoError(t, err)

	records, err := controlPlane.ListActive(context.Background())
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.Equal(t, record.ID, records[0].ID)
	require.NoError(t, controlPlane.Close())
}
