//go:build simtest

package sim

import "time"

// scenario is one question and the steps that answer it. The steps run
// unchanged in both worlds.
//
// A failing resource retries after 1, 2, 4 ... 60 s, so about 1, 3, 7, 15, 31,
// 63, 123, 183 s after the first try. End a hold between two of these. At one,
// chance decides whether the fix comes just before a retry or a minute early.
type scenario struct {
	name string
	asks string
	poll time.Duration // --poll; 0: 10 minutes
	run  func(r *run)
}

var scenarios = []scenario{
	{
		name: "wrong-password",
		asks: "200 Roles behind a wrong password for 3.5 min. How many failed logins, and how soon Ready once it is fixed?",
		run: func(r *run) {
			r.startServer()
			r.providerConfig(badPW)
			r.startProvider()
			r.phase("broken")
			r.apply(2*time.Second, roles(200)...)
			r.hold(210 * time.Second)
			r.phase("fixed")
			r.providerConfig(goodPW)
			r.waitReady(200, 10*time.Minute)
		},
	},
	{
		name: "wrong-order",
		asks: "20 chains Grant -> Schema -> Database -> Role, applied last kind first, the ProviderConfig 45 s later. How soon Ready?",
		run: func(r *run) {
			r.startServer()
			r.startProvider()
			r.phase("no_config")
			r.apply(time.Second, chains(20)...)
			r.hold(45 * time.Second)
			r.phase("config")
			r.providerConfig(goodPW)
			r.waitReady(80, 30*time.Minute)
		},
	},
	{
		name: "new-roles",
		asks: "1000 Roles in one apply, nothing broken. How soon Ready?",
		run: func(r *run) {
			r.startServer()
			r.providerConfig(goodPW)
			r.startProvider()
			r.phase("apply")
			r.apply(14*time.Second, roles(1000)...)
			r.waitReady(1000, 10*time.Minute)
		},
	},
	{
		name: "restart",
		asks: "The provider restarts with 1000 Ready Roles. How long until each was reconciled once?",
		run: func(r *run) {
			r.startServer()
			r.providerConfig(goodPW)
			r.startProvider()
			r.phase("apply")
			r.apply(14*time.Second, roles(1000)...)
			r.waitReady(1000, 10*time.Minute)
			r.stopProvider()
			r.phase("restarted")
			r.startProvider()
			r.hold(2 * time.Minute)
		},
	},
	{
		name: "server-down",
		asks: "PostgreSQL is down for 5.5 min with 300 Ready Roles. How many attempts, and how soon Ready once it is back?",
		poll: time.Minute,
		run: func(r *run) {
			r.startServer()
			r.providerConfig(goodPW)
			r.startProvider()
			r.phase("apply")
			r.apply(4*time.Second, roles(300)...)
			r.waitReady(300, 10*time.Minute)
			r.phase("down")
			r.stopServer()
			r.hold(330 * time.Second)
			r.phase("up")
			r.startServer()
			r.waitReady(300, 10*time.Minute)
		},
	},
}
