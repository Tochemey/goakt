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
	"crypto/x509"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/tochemey/goakt/v4/discovery"
	dynaport "github.com/tochemey/goakt/v4/internal/net"
	"github.com/tochemey/goakt/v4/internal/tlstest"
	"github.com/tochemey/goakt/v4/log"
)

func startNatsServer(t *testing.T) *natsserver.Server {
	t.Helper()
	serv, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1",
		Port: -1,
	})

	require.NoError(t, err)

	ready := make(chan bool)
	go func() {
		ready <- true
		serv.Start()
	}()
	<-ready

	if !serv.ReadyForConnections(2 * time.Second) {
		t.Fatalf("nats-io server failed to start")
	}

	return serv
}

func newPeer(t *testing.T, serverAddr string) *Discovery {
	// generate the ports for the single node
	nodePorts := dynaport.Get(1)
	gossipPort := nodePorts[0]

	// create a Cluster node
	host := "127.0.0.1"
	natsSubject := "some-subject"

	// create the config
	config := &Config{
		NatsServer:    fmt.Sprintf("nats://%s", serverAddr),
		NatsSubject:   natsSubject,
		Host:          host,
		DiscoveryPort: gossipPort,
	}
	// create the instance of provider
	provider := NewDiscovery(config, WithLogger(log.DiscardLogger))

	// initialize
	err := provider.Initialize()
	require.NoError(t, err)
	// return the provider
	return provider
}

func TestDiscovery(t *testing.T) {
	t.Run("With a new instance", func(t *testing.T) {
		// start the NATS server
		srv := startNatsServer(t)

		// generate the ports for the single node
		nodePorts := dynaport.Get(1)
		gossipPort := nodePorts[0]

		// create a Cluster node
		host := "127.0.0.1"
		// create the various config option
		natsSubject := "some-subject"

		// create the config
		config := &Config{
			NatsServer:    fmt.Sprintf("nats://%s", srv.Addr().String()),
			NatsSubject:   natsSubject,
			Host:          host,
			DiscoveryPort: gossipPort,
		}

		// create the instance of provider
		provider := NewDiscovery(config, WithLogger(log.DiscardLogger))
		require.NotNil(t, provider)
		// assert that provider implements the Discovery interface
		// this is a cheap test
		// assert the type of svc
		assert.IsType(t, &Discovery{}, provider)
		var p any = provider
		_, ok := p.(discovery.Provider)
		assert.True(t, ok)
	})
	t.Run("With ID assertion", func(t *testing.T) {
		// start the NATS server
		srv := startNatsServer(t)

		// generate the ports for the single node
		nodePorts := dynaport.Get(1)
		gossipPort := nodePorts[0]

		// create a Cluster node
		host := "127.0.0.1"
		// create the various config option
		natsSubject := "some-subject"

		// create the config
		config := &Config{
			NatsServer:    fmt.Sprintf("nats://%s", srv.Addr().String()),
			NatsSubject:   natsSubject,
			Host:          host,
			DiscoveryPort: gossipPort,
		}

		// create the instance of provider
		provider := NewDiscovery(config, WithLogger(log.DiscardLogger))
		require.NotNil(t, provider)
		assert.Equal(t, "nats", provider.ID())
	})
	t.Run("With Initialize", func(t *testing.T) {
		// start the NATS server
		srv := startNatsServer(t)

		// generate the ports for the single node
		nodePorts := dynaport.Get(1)
		gossipPort := nodePorts[0]

		// create a Cluster node
		host := "127.0.0.1"

		// create the various config option
		natsServer := srv.Addr().String()
		natsSubject := "some-subject"

		// create the config
		config := &Config{
			NatsServer:    fmt.Sprintf("nats://%s", natsServer),
			NatsSubject:   natsSubject,
			Host:          host,
			DiscoveryPort: gossipPort,
		}

		// create the instance of provider
		provider := NewDiscovery(config, WithLogger(log.DiscardLogger))

		// initialize
		err := provider.Initialize()
		assert.NoError(t, err)

		// stop the NATS server
		t.Cleanup(srv.Shutdown)
	})
	t.Run("With Initialize: already initialized", func(t *testing.T) {
		// start the NATS server
		srv := startNatsServer(t)

		// generate the ports for the single node
		nodePorts := dynaport.Get(1)
		gossipPort := nodePorts[0]

		// create a Cluster node
		host := "127.0.0.1"

		// create the various config option
		natsServer := srv.Addr().String()
		natsSubject := "some-subject"

		// create the config
		config := &Config{
			NatsServer:    fmt.Sprintf("nats://%s", natsServer),
			NatsSubject:   natsSubject,
			Host:          host,
			DiscoveryPort: gossipPort,
		}

		// create the instance of provider
		provider := NewDiscovery(config, WithLogger(log.DiscardLogger))
		provider.initialized = atomic.NewBool(true)
		assert.Error(t, provider.Initialize())
	})
	t.Run("With Register: already registered", func(t *testing.T) {
		// start the NATS server
		srv := startNatsServer(t)

		// generate the ports for the single node
		nodePorts := dynaport.Get(1)
		gossipPort := nodePorts[0]

		// create a Cluster node
		host := "127.0.0.1"

		// create the various config option
		natsServer := srv.Addr().String()
		natsSubject := "some-subject"

		// create the config
		config := &Config{
			NatsServer:    fmt.Sprintf("nats://%s", natsServer),
			NatsSubject:   natsSubject,
			Host:          host,
			DiscoveryPort: gossipPort,
		}

		// create the instance of provider
		provider := NewDiscovery(config, WithLogger(log.DiscardLogger))
		provider.registered = atomic.NewBool(true)
		err := provider.Register()
		assert.Error(t, err)
		assert.EqualError(t, err, discovery.ErrAlreadyRegistered.Error())
	})
	t.Run("With Deregister: already not registered", func(t *testing.T) {
		// start the NATS server
		srv := startNatsServer(t)

		// generate the ports for the single node
		nodePorts := dynaport.Get(1)
		gossipPort := nodePorts[0]

		// create a Cluster node
		host := "127.0.0.1"

		// create the various config option
		natsServer := srv.Addr().String()
		natsSubject := "some-subject"

		// create the config
		config := &Config{
			NatsServer:    fmt.Sprintf("nats://%s", natsServer),
			NatsSubject:   natsSubject,
			Host:          host,
			DiscoveryPort: gossipPort,
		}

		// create the instance of provider
		provider := NewDiscovery(config, WithLogger(log.DiscardLogger))
		err := provider.Deregister()
		assert.Error(t, err)
		assert.EqualError(t, err, discovery.ErrNotRegistered.Error())
	})
	t.Run("With DiscoverPeers", func(t *testing.T) {
		// start the NATS server
		srv := startNatsServer(t)
		// create two peers
		client1 := newPeer(t, srv.Addr().String())
		client2 := newPeer(t, srv.Addr().String())

		// no discovery is allowed unless registered
		peers, err := client1.DiscoverPeers()
		require.Error(t, err)
		assert.EqualError(t, err, discovery.ErrNotRegistered.Error())
		require.Empty(t, peers)

		peers, err = client2.DiscoverPeers()
		require.Error(t, err)
		assert.EqualError(t, err, discovery.ErrNotRegistered.Error())
		require.Empty(t, peers)

		// register client 2
		require.NoError(t, client2.Register())
		peers, err = client2.DiscoverPeers()
		require.NoError(t, err)
		require.Empty(t, peers)

		// register client 1
		require.NoError(t, client1.Register())
		peers, err = client1.DiscoverPeers()
		require.NoError(t, err)
		require.NotEmpty(t, peers)
		require.Len(t, peers, 1)
		discoveredNodeAddr := client2.address
		require.Equal(t, peers[0], discoveredNodeAddr)

		// discover more peers from client 2
		peers, err = client2.DiscoverPeers()
		require.NoError(t, err)
		require.NotEmpty(t, peers)
		require.Len(t, peers, 1)
		discoveredNodeAddr = client1.address
		require.Equal(t, peers[0], discoveredNodeAddr)

		// after de-registering client 2, it can no longer discover peers
		require.NoError(t, client2.Deregister())
		peers, err = client2.DiscoverPeers()
		require.Error(t, err)
		assert.EqualError(t, err, discovery.ErrNotRegistered.Error())
		require.Empty(t, peers)

		// client-1 cannot see the deregistered client
		peers, err = client1.DiscoverPeers()
		require.NoError(t, err)
		require.Empty(t, peers)

		require.NoError(t, client1.Close())
		require.NoError(t, client2.Close())

		// stop the NATS server
		t.Cleanup(srv.Shutdown)
	})
	t.Run("With DiscoverPeers: not initialized", func(t *testing.T) {
		// start the NATS server
		srv := startNatsServer(t)

		// generate the ports for the single node
		nodePorts := dynaport.Get(1)
		gossipPort := nodePorts[0]

		// create a Cluster node
		host := "127.0.0.1"

		// create the various config option
		natsServer := srv.Addr().String()
		natsSubject := "some-subject"

		// create the config
		config := &Config{
			NatsServer:    fmt.Sprintf("nats://%s", natsServer),
			NatsSubject:   natsSubject,
			Host:          host,
			DiscoveryPort: gossipPort,
		}

		provider := NewDiscovery(config, WithLogger(log.DiscardLogger))
		peers, err := provider.DiscoverPeers()
		assert.Error(t, err)
		assert.Empty(t, peers)
		assert.EqualError(t, err, discovery.ErrNotInitialized.Error())
	})
	t.Run("With Initialize: invalid config", func(t *testing.T) {
		config := &Config{}
		provider := NewDiscovery(config, WithLogger(log.DiscardLogger))

		// initialize
		err := provider.Initialize()
		assert.Error(t, err)
	})
	t.Run("With Register after Deregister", func(t *testing.T) {
		// start the NATS server
		srv := startNatsServer(t)
		t.Cleanup(srv.Shutdown)

		provider := newPeer(t, srv.Addr().String())

		require.NoError(t, provider.Register())
		require.True(t, provider.registered.Load())

		require.NoError(t, provider.Deregister())
		require.False(t, provider.registered.Load(), "registered must be cleared after Deregister")

		// re-register must succeed
		require.NoError(t, provider.Register())
		require.True(t, provider.registered.Load())

		require.NoError(t, provider.Close())
	})
}

func TestDiscoveryAuthentication(t *testing.T) {
	testCases := []struct {
		name         string
		serverConfig string
		valid        func(*Config) // sets a credential the server accepts
		invalid      func(*Config) // sets a credential the server rejects
	}{
		{
			name:         "username and password",
			serverConfig: "password.conf",
			valid:        func(c *Config) { c.Username, c.Password = "goakt", "s3cr3t" },
			invalid:      func(c *Config) { c.Username, c.Password = "goakt", "wrong" },
		},
		{
			name:         "token",
			serverConfig: "token.conf",
			valid:        func(c *Config) { c.Token = "s3cr3t" },
			invalid:      func(c *Config) { c.Token = "wrong" },
		},
		{
			name:         "nkey seed file",
			serverConfig: "nkey.conf",
			valid:        func(c *Config) { c.NKeySeedFile = fixture("user.nk") },
			invalid:      func(c *Config) { c.NKeySeedFile = fixture("unknown.nk") },
		},
		{
			name:         "credentials file",
			serverConfig: "operator.conf",
			valid:        func(c *Config) { c.CredentialsFile = fixture("user.creds") },
			invalid:      func(c *Config) { c.CredentialsFile = fixture("unknown.creds") },
		},
		{
			name:         "token in the URL",
			serverConfig: "token.conf",
			valid:        func(c *Config) { c.NatsServer = natsScheme + "s3cr3t@" + c.NatsServer[len(natsScheme):] },
			invalid:      func(c *Config) { c.NatsServer = natsScheme + "wrong@" + c.NatsServer[len(natsScheme):] },
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			server := startSecuredNatsServer(t, securedOptions(t, tc.serverConfig, nil))

			config := securedConfig(server, natsScheme, dynaport.Get(1)[0])
			tc.valid(config)
			provider := NewDiscovery(config)
			require.NoError(t, provider.Initialize())
			require.NoError(t, provider.Close())

			config = securedConfig(server, natsScheme, dynaport.Get(1)[0])
			tc.invalid(config)
			require.ErrorIs(t, NewDiscovery(config).Initialize(), nats.ErrAuthorization)
		})
	}

	t.Run("no credential", func(t *testing.T) {
		server := startSecuredNatsServer(t, securedOptions(t, "password.conf", nil))
		config := securedConfig(server, natsScheme, dynaport.Get(1)[0])
		require.ErrorIs(t, NewDiscovery(config).Initialize(), nats.ErrAuthorization)
	})

	t.Run("a replaced credentials file is read on reconnect", func(t *testing.T) {
		server := startSecuredNatsServer(t, securedOptions(t, "operator.conf", nil))
		credentialsFile := filepath.Join(t.TempDir(), "goakt.creds")
		copyFixture(t, "user.creds", credentialsFile)

		config := securedConfig(server, natsScheme, dynaport.Get(1)[0])
		config.CredentialsFile = credentialsFile
		provider := NewDiscovery(config)
		require.NoError(t, provider.Initialize())

		// the server rejects the new credential, which shows that the file was read again
		copyFixture(t, "unknown.creds", credentialsFile)
		require.NoError(t, provider.connection.ForceReconnect())
		require.Eventually(t, provider.connection.IsClosed, 10*time.Second, 10*time.Millisecond)
		require.ErrorIs(t, provider.connection.LastError(), nats.ErrAuthorization)
	})

	t.Run("credentials in a malformed URL are not in the error", func(t *testing.T) {
		config := &Config{
			NatsServer:      "nats://s3cr3t%zz@127.0.0.1:4222",
			NatsSubject:     "some-subject",
			Host:            "127.0.0.1",
			DiscoveryPort:   123,
			MaxJoinAttempts: 1,
			ReconnectWait:   10 * time.Millisecond,
		}

		err := NewDiscovery(config).Initialize()
		require.ErrorContains(t, err, "invalid nats server URL")
		require.NotContains(t, err.Error(), "s3cr3t")
		require.NotContains(t, err.Error(), "%zz")
	})
}

func TestDiscoveryTLS(t *testing.T) {
	info, err := tlstest.Load(certsDir)
	require.NoError(t, err)

	serverTLS := info.ServerConfig.Clone()
	serverTLS.ClientAuth = tls.NoClientCert

	withoutCertificate := info.ClientConfig.Clone()
	withoutCertificate.Certificates = nil

	untrusted := info.ClientConfig.Clone()
	untrusted.RootCAs = x509.NewCertPool()

	testCases := []struct {
		name   string
		server *tls.Config
		scheme string
		client *tls.Config
		err    string // pattern of the expected error, empty when the connection succeeds
	}{
		{name: "private CA", server: serverTLS, scheme: tlsScheme, client: withoutCertificate},
		{name: "private CA with the nats scheme", server: serverTLS, scheme: natsScheme, client: withoutCertificate},
		{name: "untrusted CA", server: serverTLS, scheme: tlsScheme, client: untrusted, err: "failed to verify certificate"},
		{name: "system trust store", server: serverTLS, scheme: tlsScheme, err: "failed to verify certificate"},
		{name: "client certificate", server: info.ServerConfig, scheme: tlsScheme, client: info.ClientConfig},
		// TLS 1.3 clients end the handshake before the server checks their certificate, so the
		// refusal reaches them as an alert or as a closed connection, depending on timing
		{name: "missing client certificate", server: info.ServerConfig, scheme: tlsScheme, client: withoutCertificate, err: "certificate required|after TLS handshake"},
		{name: "server without TLS", scheme: natsScheme, client: withoutCertificate, err: nats.ErrSecureConnWanted.Error()},
		{name: "TLS scheme with a server without TLS", scheme: tlsScheme, err: nats.ErrSecureConnWanted.Error()},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			server := startSecuredNatsServer(t, securedOptions(t, "password.conf", tc.server))
			config := securedConfig(server, tc.scheme, dynaport.Get(1)[0])
			config.Username, config.Password = "goakt", "s3cr3t"
			config.TLS = tc.client

			provider := NewDiscovery(config)
			if tc.err != "" {
				require.Regexp(t, tc.err, provider.Initialize())
				return
			}

			require.NoError(t, provider.Initialize())
			require.NoError(t, provider.Close())
		})
	}

	t.Run("three nodes discover each other", func(t *testing.T) {
		server := startSecuredNatsServer(t, securedOptions(t, "operator.conf", info.ServerConfig))

		providers := make([]*Discovery, 0, 3)
		for _, port := range dynaport.Get(3) {
			config := securedConfig(server, tlsScheme, port)
			config.CredentialsFile = fixture("user.creds")
			config.TLS = info.ClientConfig

			provider := NewDiscovery(config)
			require.NoError(t, provider.Initialize())
			require.NoError(t, provider.Register())
			// a subscription is only visible to the other nodes once the server has processed it
			require.NoError(t, provider.connection.Flush())
			providers = append(providers, provider)
		}

		for i, provider := range providers {
			peers, err := provider.DiscoverPeers()
			require.NoError(t, err)
			require.ElementsMatch(t, []string{providers[(i+1)%3].address, providers[(i+2)%3].address}, peers)
		}

		for _, provider := range providers {
			require.NoError(t, provider.Close())
		}
	})
}

func TestDiscoveryConnectionLogging(t *testing.T) {
	t.Run("With a credential rejected after a reconnect", func(t *testing.T) {
		server := startSecuredNatsServer(t, securedOptions(t, "password.conf", nil))
		config := securedConfig(server, natsScheme, dynaport.Get(1)[0])
		config.Username, config.Password = "goakt", "s3cr3t"

		logger := NewMockLogger()
		provider := NewDiscovery(config, WithLogger(logger))
		require.NoError(t, provider.Initialize())
		require.NoError(t, provider.Register())

		rotated := securedOptions(t, "password.conf", nil)
		rotated.Password = "rotated"
		require.NoError(t, server.ReloadOptions(rotated))

		logger.requireMessage(t, "warn: disconnected from the NATS server")
		message := logger.requireMessage(t, "error: the NATS connection is closed and peer discovery has stopped")
		require.NotContains(t, message, "s3cr3t")

		_, err := provider.DiscoverPeers()
		require.ErrorIs(t, err, nats.ErrConnectionClosed)
	})
	t.Run("With Close", func(t *testing.T) {
		server := startNatsServer(t)
		t.Cleanup(server.Shutdown)

		logger := NewMockLogger()
		provider := NewDiscovery(securedConfig(server, natsScheme, dynaport.Get(1)[0]), WithLogger(logger))
		require.NoError(t, provider.Initialize())
		require.NoError(t, provider.Close())

		// the first message being the closure shows that no disconnection was logged
		logger.requireMessage(t, "debug: the NATS connection is closed")
		require.Empty(t, logger.messages)
	})
}
