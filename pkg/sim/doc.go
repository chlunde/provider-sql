//go:build simtest

// Package sim runs the same scenarios in simulated time and on kind.
//
//	          scenario (scenarios.go)
//	                   │  write objects, stop or start PostgreSQL, restart provider
//	       ┌───────────┴────────────┐
//	simulated (simulated.go)   kind (kind.go)
//	provider reconcilers       provider binary
//	simulated API server       kind's API server
//	simulated PostgreSQL       PostgreSQL container
//	virtual time               real time
//	       └───────────┬────────────┘
//	                   ▼
//	    record (record.go): logins, readiness, reconcile starts -> metrics
//
// See README.md.
package sim
