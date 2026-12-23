//go:build simtest

// Package sim runs the same scenarios in simulated time and on kind.
//
//	          scenario (scenarios.go)
//	                   │  write objects, stop or start PostgreSQL, restart provider
//	       ┌───────────┴────────────┐
//	simulated (simulated.go)   kind (kind.go)
//	provider controllers       provider binary
//	simulated API server       kind's API server
//	PostgreSQL container       PostgreSQL container
//	virtual time               real time
//	       └───────────┬────────────┘
//	                   ▼
//	    record (record.go): logins, readiness, reconcile starts -> metrics
//
// See README.md.
package sim
