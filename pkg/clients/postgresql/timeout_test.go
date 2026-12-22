/*
Copyright 2026 The Crossplane Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package postgresql

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"

	"github.com/crossplane-contrib/provider-sql/pkg/clients/xsql"
)

// serve starts a local listener, runs handle for each connection and
// returns credentials for the listener.
func serve(t *testing.T, handle func(net.Conn)) map[string][]byte {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go handle(c)
		}
	}()
	host, port, _ := net.SplitHostPort(l.Addr().String())
	return map[string][]byte{
		xpv2.CredentialsSecretEndpointKey: []byte(host),
		xpv2.CredentialsSecretPortKey:     []byte(port),
		xpv2.CredentialsSecretUserKey:     []byte("u"),
		xpv2.CredentialsSecretPasswordKey: []byte("p"),
	}
}

// silent reads without replying, like a hung proxy.
func silent(c net.Conn) { _, _ = io.Copy(io.Discard, c) }

// slowQuery accepts any login immediately and delays each reply by d.
func slowQuery(d time.Duration) func(net.Conn) {
	ready := []byte{'Z', 0, 0, 0, 5, 'I'}
	return func(c net.Conn) {
		size := make([]byte, 4)
		if _, err := io.ReadFull(c, size); err != nil {
			return
		}
		if _, err := io.CopyN(io.Discard, c, int64(binary.BigEndian.Uint32(size))-4); err != nil {
			return
		}
		_, _ = c.Write(append([]byte{'R', 0, 0, 0, 8, 0, 0, 0, 0}, ready...))
		if _, err := c.Read(make([]byte, 1024)); err != nil {
			return
		}
		time.Sleep(d)
		_, _ = c.Write(append([]byte("C\x00\x00\x00\x0dSELECT 1\x00"), ready...))
	}
}

// setTimeout sets the default timeout and clears PGCONNECT_TIMEOUT.
func setTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	t.Setenv("PGCONNECT_TIMEOUT", "") // Restore the original value after the test.
	_ = os.Unsetenv("PGCONNECT_TIMEOUT")
	old := connectTimeout
	connectTimeout = d
	t.Cleanup(func() { connectTimeout = old })
}

// selectOne reports whether a single statement finished within 5 s.
func selectOne(db xsql.DB) (bool, error) {
	done := make(chan error, 1)
	go func() { done <- db.Exec(context.Background(), xsql.Query{String: "SELECT now()"}) }()
	select {
	case err := <-done:
		return true, err
	case <-time.After(5 * time.Second):
		return false, nil
	}
}

func TestConnectTimeout(t *testing.T) {
	token := func(context.Context) (string, error) { return "token", nil }

	cases := map[string]struct {
		db func(creds map[string][]byte) xsql.DB
	}{
		"Plain":            {db: func(c map[string][]byte) xsql.DB { return New(c, "postgres", "disable") }},
		"TLS":              {db: func(c map[string][]byte) xsql.DB { return New(c, "postgres", "require") }},
		"PasswordProvider": {db: func(c map[string][]byte) xsql.DB { return NewWithPasswordProvider(c, "postgres", "disable", token) }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			setTimeout(t, time.Second)
			returned, err := selectOne(tc.db(serve(t, silent)))
			if !returned {
				t.Fatal("still waiting for the server to reply after 5 s")
			}
			if err == nil {
				t.Error("expected an error when the server did not reply")
			}
		})
	}
}

// TestConnectTimeoutEndsAtLogin checks that a statement can take
// longer than the connection timeout.
func TestConnectTimeoutEndsAtLogin(t *testing.T) {
	setTimeout(t, time.Second)
	if returned, err := selectOne(New(serve(t, slowQuery(1500*time.Millisecond)), "postgres", "disable")); !returned || err != nil {
		t.Errorf("returned %v, error %v, want a result after 1.5 s", returned, err)
	}
}

func TestConnectTimeoutEnvironmentWins(t *testing.T) {
	setTimeout(t, time.Hour)
	t.Setenv("PGCONNECT_TIMEOUT", "1")
	if returned, _ := selectOne(New(serve(t, silent), "postgres", "disable")); !returned {
		t.Error("still connecting after 5 s with PGCONNECT_TIMEOUT=1")
	}
}

// reset sends a TCP RST after the client writes data.
func reset(c net.Conn) {
	_, _ = c.Read(make([]byte, 64))
	_ = c.(*net.TCPConn).SetLinger(0)
	_ = c.Close()
}

// TestConnectErrorTextIsStable checks that repeated failures produce
// the same error text. A change to the text in the resource's conditions
// triggers an immediate retry.
func TestConnectErrorTextIsStable(t *testing.T) {
	setTimeout(t, 100*time.Millisecond)
	for name, handle := range map[string]func(net.Conn){"Reset": reset, "Silent": silent} {
		t.Run(name, func(t *testing.T) {
			db := New(serve(t, handle), "postgres", "disable")
			_, first := selectOne(db)
			_, second := selectOne(db)
			if first == nil || second == nil || first.Error() != second.Error() {
				t.Errorf("got errors %v and %v, want identical text", first, second)
			}
			var op *net.OpError
			if !errors.As(first, &op) {
				t.Errorf("errors.As(%T, *net.OpError) = false", first)
			}
		})
	}
}
