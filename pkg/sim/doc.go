//go:build simtest

// Package sim runs one scenario against either of two worlds:
//
//	          scenario (scenarios.go)
//	                   │  put, stop/start server, restart provider
//	       ┌───────────┴────────────┐
//	simulated (simulated.go)   kind (kind.go)
//	real reconcilers           real provider binary
//	fake API server            kind's API server
//	fake PostgreSQL            postgres containers
//	virtual time               real time
//	       └───────────┬────────────┘
//	                   ▼
//	    record (record.go): logins, Ready, reconciles -> metrics
//
// See README.md.
package sim
