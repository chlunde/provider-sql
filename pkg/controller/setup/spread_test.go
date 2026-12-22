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

package setup

import (
	"testing"
	"time"
)

// TestSpread checks that each interval varies by at most 10%.
// An interval below 0 stops further polls.
func TestSpread(t *testing.T) {
	for _, interval := range []time.Duration{time.Second, 10 * time.Minute} {
		lo, hi := time.Hour, time.Duration(0)
		for range 1000 {
			d := spread(nil, interval)
			lo, hi = min(lo, d), max(hi, d)
		}
		if lo <= 0 || lo < interval*9/10 || hi > interval*11/10 || hi-lo < interval/10 {
			t.Errorf("1000 polls at %v ranged from %v to %v, want ±10%%", interval, lo, hi)
		}
	}
}
