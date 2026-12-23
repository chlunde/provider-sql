# PostgreSQL scenario simulator

How will a retry or rate limit change affect login counts and recovery time?
The answer can depend on when you fix the problem in the retry cycle.
Testing different timings on kind takes minutes. The simulator lets you try them
in seconds with the provider's own controllers, work queue and PostgreSQL client.
It uses PostgreSQL in Docker and shows results from each branch side by side.
**Check each simulated result on kind before you quote it or change a default.**

## Quick start
Simulated runs use virtual time and a simulated API server.
Runs on kind use a real cluster in real time. Allow 1 to 10 minutes per scenario.
To run the simulator, install Go and Docker. Start at the repository root.

    cd pkg/sim
    ./sim list
    ./sim run wrong-password
    ./sim run

Give one or more scenario names, or omit them to run all scenarios in parallel.
Running them all takes about 30 s. Each scenario uses its own Docker container.
The test removes any container named `sim-pg-<scenario>` before and after the run.
From the root, `go test -tags simtest ./pkg/sim` tests without saving results.

## Read the table
Each column is a saved run. The prefix on a metric names a phase, or part of a scenario.
In this simulated `wrong-password` run on `simulator`, `broken` starts with a bad password.
The `fixed` phase starts when we correct it.

| metric | sim-simulator |
|---|---|
| broken.logins_wrong_password | 1800 |
| broken.not_ready | 200 |
| fixed.ready_p50_s | 30.55 |
| fixed.ready_p99_s | 31.56 |

After 1800 failed logins, all 200 Roles were unready. The median recovery time was 30.55 s.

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

Give each phase a distinct name. Choose each `hold` so it ends between retries.
Add new operations to `world` and implement them in `simulated.go` and `kind.go`.
Test both modes.

## How closely do simulated runs and kind agree?
We measured v0.17.0-rc.0 (`c42356fe`) on a laptop. On kind, we ran `wrong-order`
and `restart` at least five times each. We ran the other scenarios three or four times each. The simulator ran three times.

| scenario | metric | kind | simulated |
|---|---|---|---|
| wrong-password | failed logins | 1800 | 1800 |
| | Ready after the fix, p99 | 32.1 s | 31.3 - 31.6 s |
| new-roles | Ready, p50 | 8.9 - 11.1 s | 10.9 - 11.0 s |
| | Ready, p99 | 16.2 - 18.2 s | 17.7 s |
| | logins | 5029 - 5034 | 5014 - 5015 |
| restart | time until each Role starts a reconcile | 2.4 - 2.8 s | 2.6 s |
| server-down | reconciles while down | 3000 | 3000 |
| | Ready after restart, p99 | 31.8 s | 32.0 - 32.1 s |
| wrong-order | Ready, p50 | 65 - 73 s | 51 or 111 s |
| | Ready, p99 | 127 - 171 s | 171 s |
| | logins to missing databases | 260 - 278 | 242 - 246 |

The largest difference was in `wrong-order`. On kind, p99 was about 130 s or 171 s.
It was 171 s in every simulated run. The difference can span a full retry interval.
In some `restart` runs on kind, hundreds of logins failed with `EOF`. The provider
opens a connection for each call, and Docker had no free ports for a while.
Check the provider log for `EOF`, and wait a minute between runs.

## Limits
- Virtual time ignores actual query times. A successful login and its statements
  cost 6 ms of simulated CPU time. `CREATE DATABASE` costs extra.
- Virtual time stops while a connection waits for PostgreSQL. A pending read
  between calls could stop it indefinitely, for example after `LISTEN`.
- Match `options` in `manager.go` to the defaults in `cmd/provider/main.go`.
- Scenarios cover cluster-scoped PostgreSQL Roles, Databases, Schemas and Grants.
  They omit MySQL, MSSQL, namespaced resources, Extension and DefaultPrivileges.
- Simulated runs omit the ProviderConfig controller and the API cost of Events.
  Timings come from a laptop running kind. Each informer receives watch events
  in order after a simulated delay of 0.3 ms. This can miss races between watches.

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
- `apiserver.go` stores objects and sends watch events to client-go informers.
- `postgres.go` starts PostgreSQL, simulates login delays and counts logins.
- `sim_seam.go` in `pkg/clients/postgresql` lets `postgres.go` open the connections.
- `self_test.go` tests the simulator.
