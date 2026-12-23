# PostgreSQL scenario simulator

Trying a retry or rate limit change on kind takes minutes.
Recovery time also depends on when the fix arrives in the retry cycle.
The simulator runs the provider's own controllers and work queue in seconds.
Its table lets you compare login counts and recovery times across branches.
As controllers change, we must update copied SQL and settings by hand.
For PostgreSQL client changes, use kind instead.
**Check each simulated number on kind before you quote it or change a default.**

## Quick start
Simulated runs use virtual time and stand-ins for the API server and PostgreSQL.
A kind run uses a real cluster and PostgreSQL in real time. Allow 1 to 10 minutes per scenario.
For a simulated run, you need Go. Start at the repository root.

    cd pkg/sim
    ./sim list
    ./sim run wrong-password
    ./sim run

Omit the scenario name to run all scenarios. You can also give several names.
From the root, `go test -tags simtest ./pkg/sim` tests without saving results.

## Read the table
Each column is a saved run. The prefix on a metric names a phase, or part of a scenario.
In this simulated `wrong-password` run on `simulator`, `broken` starts with a bad password.
The `fixed` phase starts when we correct it.

| metric | sim-simulator |
|---|---|
| broken.logins_wrong_password | 1800 |
| broken.not_ready | 200 |
| fixed.ready_p50_s | 30.35 |
| fixed.ready_p99_s | 31.23 |

After 1800 failed logins, all 200 Roles were unready. The median recovery time was 30.35 s.

- **Check `not_ready` first.** It counts resources seen by the watch
  that lacked Ready or Synced at the end of the phase.
  A wait can time out and the test can still pass.
- `ready_p50_s` and `ready_p99_s` give the median and 99th percentile in seconds.
  Time starts at the phase boundary and ends when both conditions stay true
  through phase end. Resources already ready throughout count as zero.
  The calculation excludes resources still unready at phase end.
- `reconciles` counts starts, including retries. `reconciled_all_s` measures
  seconds until the provider starts a reconcile for every resource in the phase.
- `logins_ok`, `logins_wrong_password` and `logins_no_database` count outcomes.
  `failed_logins_peak_1s` counts the most failures in any one-second window.
  A refused connection never reaches login.
- `open_sessions_max` gives the peak number of open sessions over the whole run.

A dash means no value. The table hides rows with only zeros or missing values.

## Compare two branches
From `pkg/sim`, use a clean checkout. Skip the merge if both branches already have the same simulator.

    git switch simulator
    ./sim run wrong-password
    git switch my-change
    git merge simulator
    ./sim run wrong-password

Compare `sim-simulator` and `sim-my-change` in the second table. The script saves
JSON in `out/<scenario>/`. Git ignores this directory. A new run with the same
mode and label replaces the old result. The label defaults to the branch name.
Move old results out of `out/` when you change the simulator.

When a resource fails, the controller waits 1 s, then 2 s, then 4 s between retries.
The wait doubles up to 60 s. A fix just after a retry can go unnoticed until the next one.
To see how much timing matters, try the same shift on both branches.

    SIM_SHIFT=17s SIM_LABEL=my-change-17s ./sim run wrong-password

Here `SIM_SHIFT` extends each `hold` by 17 s. Use a distinct label for each run.

## Check on kind
Install kind, Docker and kubectl. Reserve host ports 15541 and 18090.
In `pkg/sim`, use a dedicated cluster named `sim` and reserve the Docker name `sim-pg`.
The script removes any existing container with that name.

    kind create cluster --name sim
    ./sim kind wrong-password

The test builds the provider from this checkout and runs it on the host.
It uses context `kind-sim`, applies the CRDs and checks for existing Grants,
Schemas, Databases, Roles, ProviderConfigUsages and ProviderConfigs.
It stops if it finds any. Cleanup clears finalizers and deletes objects of
these types without checking who created them. It also removes the matching
ProviderConfig Secret in `default`. The cluster and CRDs remain.

Check `out/wrong-password/kind-provider.log` for errors before comparing
the `kind-` and `sim-` columns. Each kind run replaces that scenario's log.
When finished, run `kind delete cluster --name sim`.

If a run stops early, find the process listening on port 18090 with
`lsof -iTCP:18090 -sTCP:LISTEN`. Verify it is the test's `provider` before
running `kill <PID>`. If the test's container remains, run `docker rm -fv sim-pg`.
Recreate the dedicated cluster before trying again.

    kind delete cluster --name sim
    kind create cluster --name sim

## Add a scenario
Copy an entry in `scenarios.go`. For `./sim list`, keep `name:` and `asks:` on
consecutive lines. Keep the quotes and trailing commas.

Use steps from `run.go` in the entry’s `run` function. Mark each phase before the change.

    r.startServer()
    r.providerConfig(badPW)
    r.startProvider()
    r.phase("broken")
    r.apply(2*time.Second, roles(200)...)
    r.hold(210 * time.Second)
    r.phase("fixed")
    r.providerConfig(goodPW)
    r.waitReady(200, 10*time.Minute)

Use distinct phase names. Choose each `hold` so it ends between retries. For a new operation,
extend `world` and implement it in `simulated.go` and `kind.go`. Unrecognized
SQL fails the simulated run. Extend `postgres.go` as needed. Test both modes.

## How closely do simulated runs and kind agree?
Laptop measurements for v0.17.0-rc.0 (`c42356fe`). Each scenario ran on kind
two or three times, except `wrong-order` and `restart`, which ran four times each.

| scenario | metric | kind | simulated |
|---|---|---|---|
| wrong-password | failed logins | 1800 | 1800 |
| | Ready after the fix, p99 | 32.1 s | 31.2 s |
| new-roles | Ready, p50 | 8.9 - 11.1 s | 12.7 s |
| | Ready, p99 | 16.2 - 18.0 s | 19.3 s |
| | logins | 5029 - 5034 | 4858 |
| restart | time until each Role starts a reconcile | 2.4 - 2.8 s | 2.6 s |
| server-down | reconciles while down | 3000 | 3041 |
| | Ready after restart, p99 | 31.8 s | 32.3 s |
| wrong-order | Ready, p50 | 65 - 73 s | 51 s |
| | Ready, p99 | 127 - 171 s | 171 s |
| | logins to missing databases | 265 - 278 | 273 |

On kind, `wrong-order` p99 was about 130 s twice and 171 s twice. Simulated
runs gave 171 s each time. A single comparison can differ by a whole retry.
In two of four `restart` runs on kind, hundreds of reads failed with `EOF`.
The cause is unknown. Check the provider log.

## Limits
- Simulated runs replace `pkg/clients/postgresql` and ignore `max_connections`.
- Keep each `sim_seam.go` in sync with its controller's `Setup`.
  Match `options` in `manager.go` to the defaults in `cmd/provider/main.go`.
- Scenarios cover cluster-scoped PostgreSQL Roles, Databases, Schemas and Grants.
  They omit MySQL, MSSQL, namespaced resources, Extension and DefaultPrivileges.
- Simulated runs omit the ProviderConfig controller and the API cost of Events.
  They use laptop timings from kind. Watch events arrive in queue order with
  a simulated delay of 0.3 ms. This misses races between watches.

## Where to look
- `doc.go` diagrams both modes.
- `scenarios.go` defines the questions and steps.
- `run.go` builds resources and implements shared steps.
- `sim` lists scenarios and runs the tagged Go tests.
- `sim_test.go` selects scenarios, saves results and prints tables.
- `record.go` calculates metrics from events.
- `simulated.go` sets timings and connects the simulated services.
- `kind.go` runs the provider, watches resources and reads logs.
- `manager.go` starts controllers and counts reconcile starts.
- The four `sim_seam.go` files copy settings for Database, Grant, Role and Schema.
- `apiserver.go` stores objects and delivers watch events.
- `index.go` handles cache lookups and field indexes.
- `postgres.go` simulates sessions, SQL and catalog reads.
- `self_test.go` tests the simulator.
