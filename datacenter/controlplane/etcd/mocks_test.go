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
	"crypto/tls"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	testcontainer "github.com/testcontainers/testcontainers-go/modules/etcd"
	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/tochemey/goakt/v4/internal/tlstest"
)

const certsDir = "../../../test/data/certs" // TLS fixtures

// startSecuredEtcd starts an etcd node that requires TLS, a client certificate and authentication.
// It returns the endpoint of the node and a client TLS configuration the node accepts.
//
// The user goakt, with the password s3cr3t, can only read and write the keys under prefix. So can
// the user client.com, which etcd recognizes by the common name of the client certificate.
func startSecuredEtcd(t *testing.T, prefix string) (string, *tls.Config) {
	t.Helper()

	container, err := testcontainer.Run(
		t.Context(),
		"gcr.io/etcd-development/etcd:v3.5.14",
		testcontainers.WithFiles(
			testcontainers.ContainerFile{HostFilePath: certsDir + "/auto.pem", ContainerFilePath: "/certs/server.pem", FileMode: 0o644},
			testcontainers.ContainerFile{HostFilePath: certsDir + "/auto.key", ContainerFilePath: "/certs/server.key", FileMode: 0o644},
			testcontainers.ContainerFile{HostFilePath: certsDir + "/client-auth-ca.pem", ContainerFilePath: "/certs/client-ca.pem", FileMode: 0o644},
		),
		testcontainer.WithAdditionalArgs(
			"--listen-client-urls=https://0.0.0.0:2379",
			"--advertise-client-urls=https://0.0.0.0:2379",
			"--cert-file=/certs/server.pem",
			"--key-file=/certs/server.key",
			"--client-cert-auth",
			"--trusted-ca-file=/certs/client-ca.pem",
		),
	)
	t.Cleanup(func() {
		require.NoError(t, testcontainers.TerminateContainer(container))
	})
	require.NoError(t, err)

	endpoint, err := container.PortEndpoint(t.Context(), "2379/tcp", "https")
	require.NoError(t, err)

	info, err := tlstest.Load(certsDir)
	require.NoError(t, err)

	// the host of the container is not always one the server certificate names
	clientTLS := info.ClientConfig
	clientTLS.ServerName = "localhost"

	enableAuthentication(t, endpoint, clientTLS, prefix)
	return endpoint, clientTLS
}

// enableAuthentication creates the users root, goakt and client.com, then turns authentication on.
func enableAuthentication(t *testing.T, endpoint string, clientTLS *tls.Config, prefix string) {
	t.Helper()

	ctx := t.Context()
	client, err := clientv3.New(clientv3.Config{Endpoints: []string{endpoint}, TLS: clientTLS, DialTimeout: 10 * time.Second})
	require.NoError(t, err)

	defer func() {
		require.NoError(t, client.Close())
	}()

	require.Eventually(t, func() bool {
		_, err := client.MemberList(ctx)
		return err == nil
	}, 30*time.Second, 100*time.Millisecond)

	for _, name := range []string{"root", "goakt"} {
		_, err = client.RoleAdd(ctx, name)
		require.NoError(t, err)
		_, err = client.UserAdd(ctx, name, "s3cr3t")
		require.NoError(t, err)
		_, err = client.UserGrantRole(ctx, name, name)
		require.NoError(t, err)
	}

	_, err = client.UserAddWithOptions(ctx, "client.com", "", &clientv3.UserAddOptions{NoPassword: true})
	require.NoError(t, err)
	_, err = client.UserGrantRole(ctx, "client.com", "goakt")
	require.NoError(t, err)

	permission := clientv3.PermissionType(clientv3.PermReadWrite)
	_, err = client.RoleGrantPermission(ctx, "goakt", prefix, clientv3.GetPrefixRangeEnd(prefix), permission)
	require.NoError(t, err)
	_, err = client.AuthEnable(ctx)
	require.NoError(t, err)
}
