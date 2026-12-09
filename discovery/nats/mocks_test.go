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
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/stretchr/testify/require"

	"github.com/tochemey/goakt/v4/log"
)

const (
	certsDir    = "../../test/data/certs" // TLS fixtures
	fixturesDir = "../../test/data/nats"  // NATS server configurations and credentials
)

// MockLogger is a logger double that records the messages the connection handlers log and discards the rest.
type MockLogger struct {
	log.Logger
	messages chan string // recorded messages, each prefixed with its level
}

// NewMockLogger creates a MockLogger with room for the messages of one test.
func NewMockLogger() *MockLogger {
	return &MockLogger{Logger: log.DiscardLogger, messages: make(chan string, 16)}
}

// Debug records the message.
func (x *MockLogger) Debug(args ...any) { x.messages <- "debug: " + fmt.Sprint(args...) }

// Warnf records the formatted message.
func (x *MockLogger) Warnf(format string, args ...any) {
	x.messages <- "warn: " + fmt.Sprintf(format, args...)
}

// Errorf records the formatted message.
func (x *MockLogger) Errorf(format string, args ...any) {
	x.messages <- "error: " + fmt.Sprintf(format, args...)
}

// requireMessage waits for the next recorded message and checks that it starts with prefix.
func (x *MockLogger) requireMessage(t *testing.T, prefix string) string {
	t.Helper()

	select {
	case message := <-x.messages:
		require.Contains(t, message, prefix)
		return message
	case <-time.After(10 * time.Second):
		require.FailNow(t, "no message logged", "expected %q", prefix)
		return ""
	}
}

// fixture returns the path of a file of the NATS fixture directory.
func fixture(name string) string {
	return filepath.Join(fixturesDir, name)
}

// copyFixture copies a file of the NATS fixture directory to path.
func copyFixture(t *testing.T, name, path string) {
	t.Helper()

	content, err := os.ReadFile(fixture(name))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, content, 0o600))
}

// securedOptions returns the options of an embedded NATS server with the authentication of the
// given fixture configuration. The server requires TLS when tlsConfig is set.
func securedOptions(t *testing.T, configFile string, tlsConfig *tls.Config) *natsserver.Options {
	t.Helper()

	opts, err := natsserver.ProcessConfigFile(fixture(configFile))
	require.NoError(t, err)

	opts.Host = "127.0.0.1"
	opts.Port = -1
	opts.NoLog = true
	opts.NoSigs = true
	opts.TLSConfig = tlsConfig
	return opts
}

// startSecuredNatsServer starts an embedded NATS server with the given options.
func startSecuredNatsServer(t *testing.T, opts *natsserver.Options) *natsserver.Server {
	t.Helper()

	server, err := natsserver.NewServer(opts)
	require.NoError(t, err)

	server.Start()
	t.Cleanup(server.Shutdown)
	require.True(t, server.ReadyForConnections(10*time.Second))
	return server
}

// securedConfig returns a discovery configuration for server that gives up after one failed connection.
func securedConfig(server *natsserver.Server, scheme string, port int) *Config {
	return &Config{
		NatsServer:      scheme + server.Addr().String(),
		NatsSubject:     "some-subject",
		Host:            "127.0.0.1",
		DiscoveryPort:   port,
		MaxJoinAttempts: 1,
		ReconnectWait:   10 * time.Millisecond,
	}
}
