//go:build simtest

package postgresql

import "github.com/lib/pq"

// SetDialer lets the simulator in pkg/sim open every connection.
func SetDialer(d pq.Dialer) { dialer = d }
