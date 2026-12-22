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

package xsql

import (
	"database/sql"
	"errors"
	"fmt"
	"net"
	"syscall"
	"testing"
)

func TestHideClientPort(t *testing.T) {
	read := func(ip string, port int) error {
		return &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET,
			Source: &net.TCPAddr{IP: net.ParseIP(ip), Port: port},
			Addr:   &net.TCPAddr{IP: net.ParseIP(ip), Port: 5432}}
	}
	cases := map[string]struct {
		err  error
		want string
	}{
		"IPv4":    {err: read("10.0.0.1", 41234), want: "read tcp 10.0.0.1->10.0.0.1:5432: connection reset by peer"},
		"IPv6":    {err: read("::1", 41234), want: "read tcp [::1]->[::1]:5432: connection reset by peer"},
		"Wrapped": {err: fmt.Errorf("TLS: %w", read("10.0.0.1", 41234)), want: "TLS: read tcp 10.0.0.1->10.0.0.1:5432: connection reset by peer"},
		// The resolver keeps only the network error message.
		"DNS": {err: &net.DNSError{Err: "read udp 10.0.0.1:41234->10.96.0.10:53: i/o timeout", Name: "db", Server: "10.96.0.10:53"},
			want: "lookup db on 10.96.0.10:53: read udp 10.0.0.1->10.96.0.10:53: i/o timeout"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := HideClientPort(tc.err)
			if got.Error() != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
			if !errors.Is(got, tc.err) {
				t.Error("original error missing from the error chain")
			}
		})
	}
	for _, err := range []error{nil, sql.ErrNoRows, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}} {
		if got := HideClientPort(err); got != err { //nolint:errorlint // must be the same value
			t.Errorf("HideClientPort(%v) = %v, want it unchanged", err, got)
		}
	}
}
