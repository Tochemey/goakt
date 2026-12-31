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

package address

import (
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gerrors "github.com/tochemey/goakt/v4/errors"
)

func TestAddressValidate(t *testing.T) {
	t.Run("No sender is valid", func(t *testing.T) {
		addr := NoSender()
		assert.NoError(t, addr.Validate())
	})

	t.Run("Valid address passes", func(t *testing.T) {
		addr := New("name", "system", "host", 1234)
		assert.NoError(t, addr.Validate())
	})

	t.Run("Validate returns the same result on every call", func(t *testing.T) {
		addr := New("$omeN@me", "system", "host", 1234)
		first := addr.Validate()
		require.Error(t, first)
		require.Same(t, first, addr.Validate())
	})

	t.Run("the first validation allocates only the host:port string", func(t *testing.T) {
		allocs := testing.AllocsPerRun(100, func() {
			require.NoError(t, New("name", "system", "host", 1234).Validate())
		})
		// New itself makes four allocations: the address, its incarnation ID
		// and its two cached strings. The validation adds two, the port and
		// the host:port strings the TCP check parses; it was fourteen when the
		// rules were chained through validator objects.
		assert.LessOrEqual(t, allocs, 6.0)
	})

	t.Run("Validate allocates nothing after the first call", func(t *testing.T) {
		parent := New("parent", "system", "host", 1234)
		child := NewWithParent("child", "system", "host", 1234, parent)
		require.NoError(t, child.Validate())
		assert.Zero(t, testing.AllocsPerRun(100, func() { _ = child.Validate() }))
		assert.Zero(t, testing.AllocsPerRun(100, func() { _ = parent.Validate() }))
	})

	t.Run("Invalid TCP endpoint", func(t *testing.T) {
		addr := New("name", "system", "", 1234)
		err := addr.Validate()
		assert.Error(t, err)
		assert.ErrorIs(t, err, gerrors.ErrInvalidTCPAddress)
	})

	t.Run("Missing system", func(t *testing.T) {
		addr := New("name", "", "host", 1234)
		err := addr.Validate()
		assert.Error(t, err)
		assert.ErrorContains(t, err, "the [system] is required")
	})

	t.Run("Missing name", func(t *testing.T) {
		addr := New("", "system", "host", 1234)
		err := addr.Validate()
		assert.Error(t, err)
		assert.ErrorContains(t, err, "the [name] is required")
	})

	t.Run("Invalid system pattern", func(t *testing.T) {
		addr := New("name", "-system", "host", 1234)
		err := addr.Validate()
		assert.Error(t, err)
		assert.ErrorContains(t, err, "must contain only word characters")
	})

	t.Run("Invalid name pattern", func(t *testing.T) {
		addr := New("invalid name", "system", "host", 1234)
		err := addr.Validate()
		assert.Error(t, err)
		assert.ErrorContains(t, err, "must contain only word characters")
	})

	t.Run("Valid parent with different case system passes", func(t *testing.T) {
		parent := New("parent", "SYSTEM", "host", 1234)
		child := NewWithParent("child", "system", "host", 1234, parent)
		assert.NoError(t, child.Validate())
	})

	t.Run("Invalid parent", func(t *testing.T) {
		parent := New("", "system", "host", 1234)
		child := NewWithParent("child", "system", "host", 1234, parent)
		err := child.Validate()
		assert.Error(t, err)
		assert.ErrorIs(t, err, ErrInvalidParent)
		assert.ErrorContains(t, err, "the [name] is required")
	})

	t.Run("Parent system mismatch", func(t *testing.T) {
		parent := New("parent", "other", "host", 1234)
		child := NewWithParent("child", "system", "host", 1234, parent)
		err := child.Validate()
		assert.Error(t, err)
		assert.ErrorIs(t, err, ErrInvalidActorSystem)
	})

	t.Run("Parent host mismatch", func(t *testing.T) {
		parent := New("parent", "system", "otherhost", 4321)
		child := NewWithParent("child", "system", "host", 1234, parent)
		err := child.Validate()
		assert.Error(t, err)
		assert.ErrorIs(t, err, ErrInvalidHostAddress)
	})

	t.Run("Parent name reuse", func(t *testing.T) {
		parent := New("child", "system", "host", 1234)
		child := NewWithParent("child", "system", "host", 1234, parent)
		require.NoError(t, child.Validate())
		assert.Equal(t, "child/child", child.QualifiedName())
	})

	t.Run("With actor name too long", func(t *testing.T) {
		addr := New(strings.Repeat("a", 256), "system", "host", 1234)
		err := addr.Validate()
		assert.Error(t, err)
	})

	t.Run("Name with a slash", func(t *testing.T) {
		// a name never contains '/', so no top-level actor can share the
		// qualified name of a child
		addr := New("parent/child", "system", "host", 1234)
		err := addr.Validate()
		assert.Error(t, err)
		assert.ErrorContains(t, err, "must contain only word characters")
	})
}

func TestAddress(t *testing.T) {
	t.Run("With happy path", func(t *testing.T) {
		expected := "goakt://system@host:1234/name"
		addr := New("name", "system", "host", 1234)
		assert.Equal(t, "host:1234", addr.HostPort())
		assert.Equal(t, "host", addr.Host())
		assert.Equal(t, "name", addr.Name())
		assert.NoError(t, uuid.Validate(addr.IncarnationID()))
		assert.EqualValues(t, 1234, addr.Port())
		assert.Nil(t, addr.Parent())
		assert.Equal(t, expected, addr.String())
	})

	t.Run("With distinct incarnations", func(t *testing.T) {
		first := New("name", "system", "host", 1234)
		second := New("name", "system", "host", 1234)

		assert.True(t, first.Equals(second))
		assert.False(t, first.SameIncarnation(second))
	})

	t.Run("With reference address", func(t *testing.T) {
		minted := New("name", "system", "host", 1234)
		reference := NewReference("name", "system", "host", 1234)

		assert.Empty(t, reference.IncarnationID())
		assert.Equal(t, minted.String(), reference.String())
		assert.True(t, minted.Equals(reference))
		assert.False(t, minted.SameIncarnation(reference))
		assert.Error(t, reference.Validate())
	})

	t.Run("With parent string", func(t *testing.T) {
		parent := New("parent", "system", "host", 1234)
		child := NewWithParent("child", "system", "host", 1234, parent)
		assert.Equal(t, "goakt://system@host:1234/parent/child", child.String())
	})

	t.Run("With nested parents string", func(t *testing.T) {
		grand := New("grand", "system", "host", 1234)
		parent := NewWithParent("parent", "system", "host", 1234, grand)
		child := NewWithParent("child", "system", "host", 1234, parent)
		assert.Equal(t, "goakt://system@host:1234/grand/parent/child", child.String())
	})

	t.Run("With nested parents under different roots", func(t *testing.T) {
		firstParent := NewWithParent("parent", "system", "host", 1234, New("first", "system", "host", 1234))
		secondParent := NewWithParent("parent", "system", "host", 1234, New("second", "system", "host", 1234))
		first := NewWithParent("child", "system", "host", 1234, firstParent)
		second := NewWithParent("child", "system", "host", 1234, secondParent)
		assert.Equal(t, "goakt://system@host:1234/first/parent/child", first.String())
		assert.Equal(t, "goakt://system@host:1234/second/parent/child", second.String())
	})

	t.Run("Equals returns false when to be compared to is nil", func(t *testing.T) {
		addr := New("name", "system", "host", 1234)
		assert.False(t, addr.Equals(nil))
	})

	t.Run("With Parent", func(t *testing.T) {
		parent := New("parent", "system", "host", 1234)
		child := NewWithParent("child", "system", "host", 1234, parent)
		assert.NotNil(t, child.Parent())
		assert.True(t, child.Parent().Equals(parent))
		assert.True(t, child.Parent().Equals(parent))
	})

	t.Run("Qualified name of a top-level actor", func(t *testing.T) {
		addr := New("orders", "system", "host", 1234)
		assert.Equal(t, "orders", addr.QualifiedName())
	})

	t.Run("Qualified name of a child", func(t *testing.T) {
		orders := New("orders", "system", "host", 1234)
		cart := NewWithParent("cart", "system", "host", 1234, orders)
		assert.Equal(t, "orders/cart", cart.QualifiedName())
	})

	t.Run("Qualified name of a nested child", func(t *testing.T) {
		orders := New("orders", "system", "host", 1234)
		cart := NewWithParent("cart", "system", "host", 1234, orders)
		item := NewWithParent("item", "system", "host", 1234, cart)
		assert.Equal(t, "orders/cart/item", item.QualifiedName())
	})

	t.Run("Qualified name of a parsed address", func(t *testing.T) {
		addr, err := Parse("goakt://system@host:1234/orders/cart/item")
		assert.NoError(t, err)
		assert.Equal(t, "orders/cart/item", addr.QualifiedName())
	})

	t.Run("Qualified name of a reference", func(t *testing.T) {
		addr := NewReference("orders/cart", "system", "host", 1234)
		assert.Equal(t, "orders/cart", addr.QualifiedName())
		assert.Equal(t, "goakt://system@host:1234/orders/cart", addr.String())
	})

	t.Run("Qualified name of nil and of NoSender", func(t *testing.T) {
		var addr *Address
		assert.Empty(t, addr.QualifiedName())
		assert.Empty(t, NoSender().QualifiedName())
	})
}

func TestParseWithIncarnationID(t *testing.T) {
	t.Run("With valid inputs", func(t *testing.T) {
		incarnationID := uuid.NewString()
		addr, err := ParseWithIncarnationID("goakt://system@host:1234/name", incarnationID)

		assert.NoError(t, err)
		assert.Equal(t, incarnationID, addr.IncarnationID())
	})

	t.Run("With invalid address", func(t *testing.T) {
		addr, err := ParseWithIncarnationID("", uuid.NewString())
		assert.Error(t, err)
		assert.Nil(t, addr)
	})

	t.Run("With invalid incarnation", func(t *testing.T) {
		addr, err := ParseWithIncarnationID("goakt://system@host:1234/name", "not-a-uuid")
		assert.Error(t, err)
		assert.Nil(t, addr)
	})
}

func TestAddressNilReceiver(t *testing.T) {
	var addr *Address
	assert.Nil(t, addr.Parent())
	assert.Equal(t, "", addr.Name())
	assert.Equal(t, "", addr.Host())
	assert.EqualValues(t, 0, addr.Port())
	assert.Equal(t, "", addr.System())
	assert.Equal(t, "", addr.IncarnationID())
	assert.Equal(t, "", addr.String())
	assert.Equal(t, ":0", addr.HostPort())
	assert.False(t, addr.Equals(nil))
	assert.NoError(t, addr.Validate())
}

func TestParse(t *testing.T) {
	t.Run("Without parent", func(t *testing.T) {
		addr, err := Parse("goakt://system@host:1234/name")
		assert.NoError(t, err)
		if assert.NotNil(t, addr) {
			assert.Equal(t, "system", addr.System())
			assert.Equal(t, "host", addr.Host())
			assert.EqualValues(t, 1234, addr.Port())
			assert.Equal(t, "name", addr.Name())
		}
	})

	t.Run("With parent", func(t *testing.T) {
		addr, err := Parse("goakt://system@host:1234/parent/child")
		assert.NoError(t, err)
		if assert.NotNil(t, addr) {
			assert.Equal(t, "system", addr.System())
			assert.Equal(t, "host", addr.Host())
			assert.EqualValues(t, 1234, addr.Port())
			assert.Equal(t, "child", addr.Name())
			assert.NotNil(t, addr.Parent())
			if assert.NotNil(t, addr.Parent()) {
				assert.Equal(t, "parent", addr.Parent().Name())
				assert.Equal(t, "system", addr.Parent().System())
				assert.Equal(t, "host", addr.Parent().Host())
				assert.EqualValues(t, 1234, addr.Parent().Port())
			}
		}
	})

	t.Run("With nested parents", func(t *testing.T) {
		addr, err := Parse("goakt://system@host:1234/grand/parent/child")
		assert.NoError(t, err)
		if assert.NotNil(t, addr) {
			assert.Equal(t, "child", addr.Name())
			assert.Equal(t, "goakt://system@host:1234/grand/parent/child", addr.String())
			if assert.NotNil(t, addr.Parent()) {
				assert.Equal(t, "parent", addr.Parent().Name())
				assert.Equal(t, "goakt://system@host:1234/grand/parent", addr.Parent().String())
				if assert.NotNil(t, addr.Parent().Parent()) {
					assert.Equal(t, "grand", addr.Parent().Parent().Name())
					assert.Equal(t, "system", addr.Parent().Parent().System())
					assert.Equal(t, "host", addr.Parent().Parent().Host())
					assert.EqualValues(t, 1234, addr.Parent().Parent().Port())
					assert.Nil(t, addr.Parent().Parent().Parent())
				}
			}
		}
	})

	t.Run("Round-trip with String", func(t *testing.T) {
		// Parse(s).String() must equal s for any string Parse accepts.
		// The receive path in actorSystem.deliverRemoteTellMessage relies on
		// this property to skip Parse on the happy path and look up actors
		// directly by the wire receiver string.
		cases := []string{
			"goakt://system@host:1234/name",
			"goakt://system@host:1234/parent/child",
			"goakt://system@host:1234/grand/parent/child",
			"goakt://system@host:1234/root/grand/parent/child",
			"goakt://orders@127.0.0.1:9000/checkout",
			"goakt://orders@127.0.0.1:9000/root/checkout",
			"goakt://Sys@HOST:1/Name",
			"goakt://s@h:0/n",
			"goakt://s@h:65535/n",
		}
		for _, s := range cases {
			t.Run(s, func(t *testing.T) {
				addr, err := Parse(s)
				assert.NoError(t, err)
				assert.NotNil(t, addr)
				assert.Equal(t, s, addr.String())
			})
		}
	})

	t.Run("Invalid address", func(t *testing.T) {
		tests := []struct {
			name        string
			addr        string
			errContains string
		}{
			{name: "Empty", addr: "", errContains: "address is required"},
			{name: "Wrong scheme", addr: "http://system@host:1234/name", errContains: "address protocol is not supported"},
			{name: "Missing scheme separator", addr: "goakt:/system@host:1234/name", errContains: "address format is invalid"},
			{name: "Missing system separator", addr: "goakt://systemhost:1234/name", errContains: "address format is invalid"},
			{name: "Missing path separator", addr: "goakt://system@host:1234", errContains: "address format is invalid"},
			{name: "Missing host port separator", addr: "goakt://system@host1234/name", errContains: "address format is invalid"},
			{name: "Invalid port", addr: "goakt://system@host:abc/name", errContains: "invalid syntax"},
			{name: "Empty name", addr: "goakt://system@host:1234/", errContains: "address format is invalid"},
			{name: "Double slash path", addr: "goakt://system@host:1234//child", errContains: "address format is invalid"},
			{name: "Empty middle segment", addr: "goakt://system@host:1234/parent//child", errContains: "address format is invalid"},
			{name: "Trailing slash", addr: "goakt://system@host:1234/parent/child/", errContains: "address format is invalid"},
			{name: "Extra scheme separator", addr: "goakt://system@host://1234/name", errContains: "address format is invalid"},
			{name: "Extra system separator", addr: "goakt://system@host@other:1234/name", errContains: "address format is invalid"},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				parsed, err := Parse(tt.addr)
				assert.Nil(t, parsed)
				assert.Error(t, err)
				assert.ErrorContains(t, err, tt.errContains)
			})
		}
	})
}

func TestHostPortOf(t *testing.T) {
	tests := []struct {
		name   string
		addr   string
		wantHP string
		wantOK bool
	}{
		{name: "IPv4 address", addr: "goakt://system@127.0.0.1:8080/name", wantHP: "127.0.0.1:8080", wantOK: true},
		{name: "hostname address", addr: "goakt://sys@node-1.svc:9000/root/child", wantHP: "node-1.svc:9000", wantOK: true},
		{name: "IPv6 address is raw and un-bracketed", addr: "goakt://system@::1:8080/name", wantHP: "::1:8080", wantOK: true},
		{name: "matches what the address embeds", addr: New("actor", "system", "10.0.0.5", 7000).String(), wantHP: "10.0.0.5:7000", wantOK: true},
		{name: "no path segment", addr: "goakt://system@127.0.0.1:8080", wantHP: "", wantOK: false},
		{name: "no system separator", addr: "goakt://127.0.0.1:8080/name", wantHP: "", wantOK: false},
		{name: "empty endpoint", addr: "goakt://system@/name", wantHP: "", wantOK: false},
		{name: "empty string", addr: "", wantHP: "", wantOK: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hostPort, ok := HostPortOf(tt.addr)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantHP, hostPort)
		})
	}
}

func TestFormatHostPort(t *testing.T) {
	// FormatHostPort must be the inverse of HostPortOf for both IPv4 and IPv6,
	// and must match the raw endpoint an address embeds (no IPv6 brackets).
	tests := []struct {
		name string
		host string
		port int
		want string
	}{
		{name: "IPv4", host: "127.0.0.1", port: 8080, want: "127.0.0.1:8080"},
		{name: "hostname", host: "node-1.svc", port: 9000, want: "node-1.svc:9000"},
		{name: "IPv6 stays un-bracketed", host: "::1", port: 9003, want: "::1:9003"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			formatted := FormatHostPort(tt.host, tt.port)
			assert.Equal(t, tt.want, formatted)

			// round-trip: the endpoint embedded in a full address extracts back
			// to exactly the formatted value.
			embedded, ok := HostPortOf(New("actor", "system", tt.host, tt.port).String())
			assert.True(t, ok)
			assert.Equal(t, formatted, embedded)
		})
	}
}

func TestJoinNames(t *testing.T) {
	assert.Equal(t, "", JoinNames())
	assert.Equal(t, "orders", JoinNames("orders"))
	assert.Equal(t, "orders/cart/item", JoinNames("orders", "cart", "item"))
}

func TestValidateName(t *testing.T) {
	t.Run("accepts a valid name", func(t *testing.T) {
		assert.NoError(t, ValidateName("orders-cart_v2.1"))
	})

	t.Run("rejects an empty name", func(t *testing.T) {
		assert.Error(t, ValidateName(""))
	})

	t.Run("rejects a name that is too long", func(t *testing.T) {
		assert.Error(t, ValidateName(strings.Repeat("a", 256)))
	})

	t.Run("rejects a name with characters outside the pattern", func(t *testing.T) {
		assert.Error(t, ValidateName("orders/cart"))
		assert.Error(t, ValidateName("-orders"))
		assert.Error(t, ValidateName("or ders"))
	})

	t.Run("agrees with Validate on an address name", func(t *testing.T) {
		addr := New("orders/cart", "sys", "127.0.0.1", 9000)
		assert.Error(t, addr.Validate())
		assert.Error(t, ValidateName(addr.Name()))
	})
}

func TestValidName(t *testing.T) {
	// the pattern validName replaced; the loop must accept and reject exactly
	// what it did
	pattern := regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-_\.]*$`)
	names := []string{
		"a", "Z", "7", "orders-cart_v2.1", "a.b", "a-", "a_", "a.",
		"", "-a", "_a", ".a", "or ders", "orders/cart", "a\n", "\na", "caf\u00e9", "a\x00",
		strings.Repeat("x", 300), "A1-b2_c3.d4",
	}

	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, pattern.MatchString(name), validName(name))
		})
	}
}

func TestNewIncarnationID(t *testing.T) {
	t.Run("is a version 4 UUID that Validate accepts", func(t *testing.T) {
		id := newIncarnationID()
		require.NoError(t, uuid.Validate(id))
		parsed, err := uuid.Parse(id)
		require.NoError(t, err)
		assert.Equal(t, uuid.Version(4), parsed.Version())
		assert.Equal(t, uuid.RFC4122, parsed.Variant())
	})

	t.Run("differs between calls", func(t *testing.T) {
		seen := make(map[string]struct{}, 10000)
		for range 10000 {
			id := newIncarnationID()
			_, dup := seen[id]
			require.False(t, dup, "duplicate incarnation id %s", id)
			seen[id] = struct{}{}
		}
	})

	t.Run("is the incarnation of a new address", func(t *testing.T) {
		addr := New("orders", "sys", "127.0.0.1", 9000)
		require.NoError(t, addr.Validate())
		child := NewWithParent("cart", "sys", "127.0.0.1", 9000, addr)
		require.NoError(t, child.Validate())
		assert.NotEqual(t, addr.IncarnationID(), child.IncarnationID())
	})
}
