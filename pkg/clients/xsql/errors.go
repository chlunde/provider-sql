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

import "regexp"

// clientPort matches the client port and arrow in a network error.
//
//	read tcp 10.0.0.1:41234->10.0.0.2:5432: connection reset by peer
//	                 ^^^^^^^^
var clientPort = regexp.MustCompile(`:\d+->`)

// HideClientPort removes the client port from a network error message.
// The port is usually new on each attempt. Including it in the resource's
// conditions would change the status on each failure and trigger an
// immediate retry, bypassing backoff.
// The returned error unwraps to err.
func HideClientPort(err error) error {
	if err == nil || !clientPort.MatchString(err.Error()) {
		return err
	}
	return &portlessError{err: err}
}

type portlessError struct{ err error }

func (e *portlessError) Error() string {
	return clientPort.ReplaceAllString(e.err.Error(), "->")
}

func (e *portlessError) Unwrap() error { return e.err }
