//go:build simtest

package sim

import "time"

// Each scenario asks the same question and runs the same steps in both modes.
//
// Retries wait 1, 2, 4, ... up to 60 s. Expect retries about 1, 3, 7, 15,
// 31, 63, 123 and 183 s after the first attempt. End a wait between retries.
// A fix just after a retry can take a minute longer to detect than a fix
// just before it.
type scenario struct {
	name string
	asks string
	poll time.Duration // A zero value uses the default --poll of 10 minutes.
	run  func(r *run)
}

var scenarios = []scenario{
	{
		name: "wrong-password",
		asks: "200 Roles use the wrong password for 3.5 min. How many logins fail? How soon are the Roles ready after the fix?",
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
		asks: "Apply 20 sets of Grants, Schemas, Databases and Roles. Apply each resource before the one it needs. Wait 45 s before adding the ProviderConfig. How soon are the resources ready?",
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
		asks: "How soon are 1000 new Roles ready when PostgreSQL is available?",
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
		asks: "Restart the provider with 1000 ready Roles. How long until it starts a reconcile for each Role?",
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
		asks: "Stop PostgreSQL for 5.5 min with 300 ready Roles. How many reconciles start during the outage? How soon are the Roles ready after restart?",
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
