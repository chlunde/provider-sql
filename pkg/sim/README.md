# Scenario simulator

Shows how the PostgreSQL controllers behave under load and faults: how soon
resources get Ready, and how many logins it takes.

Each scenario runs in two worlds:

| | `./sim run` | `./sim kind` |
|---|---|---|
| time | virtual: seconds | real: 1 to 10 minutes each |
| reconcilers, work queue, rate limits | real | real |
| API server, PostgreSQL | fake | real |
| use it to | try an idea, compare branches | check the result |

> **Iterate with `run`, decide with `kind`.** Do not quote a simulated number
> or change a default before the scenario was run on kind.

## Use

    cd pkg/sim
    ./sim list
    ./sim run                      # all scenarios
    ./sim run wrong-password       # one

    kind create cluster --name sim # once; also needs docker and kubectl
    ./sim kind wrong-password
    kind delete cluster --name sim

Every run prints a table with one column per result in `out/`, which is not in
git. A column is named after the branch, and a new run replaces it. The
comment on `metrics` in `record.go` explains the rows. Delete `out/` when the
simulator itself has changed.

To compare a change, run it on both branches:

    git switch my-change && git merge sim/scenarios
    ./sim run && ./sim kind wrong-password

How soon a resource recovers depends on where in its retry cycle the fix comes.
Before you believe a difference, repeat with other waits:

    SIM_SHIFT=17s SIM_LABEL=my-change-17s ./sim run

The simulator adds files only, all behind the build tag `simtest`.
`go test -tags simtest ./pkg/sim` tests it and keeps no results.

`./sim kind` builds the provider from this checkout and runs it on the host.
It uses only the context `kind-sim`, a container named `sim-pg` and ports 15541
and 18090. It refuses a cluster that already has PostgreSQL resources, and
removes its own afterwards.
After a run that was killed, stop its `provider` process and create the cluster
again.
The provider's log is in `out/<scenario>/kind-provider.log`.

## How well do they agree?

v0.17.0-rc.0 (`c42356fe`) on a laptop. Kind: two or three runs each,
`wrong-order` and `restart` four.

| scenario | metric | kind | simulated |
|---|---|---|---|
| wrong-password | failed logins | 1800 | 1800 |
| | Ready after the fix, p99 | 32.1 s | 31.2 s |
| new-roles | Ready, p50 | 8.9 - 11.1 s | 12.7 s |
| | Ready, p99 | 16.2 - 18.0 s | 19.3 s |
| | logins | 5029 - 5034 | 4858 |
| restart | all reconciled once | 2.4 - 2.8 s | 2.6 s |
| server-down | reconciles while down | 3000 | 3041 |
| | Ready once it is back, p99 | 31.8 s | 32.3 s |
| wrong-order | Ready, p50 | 65 - 73 s | 51 s |
| | Ready, p99 | 127 - 171 s | 171 s |
| | logins, database missing | 265 - 278 | 273 |

`wrong-order` waits in whole retries: on kind p99 is about 130 s or 171 s, two
runs of each; simulated it is always 171 s. A difference of one retry between
two single runs means nothing.

In two of four `restart` runs on kind, hundreds of reads failed with `EOF`,
cause unknown. Look for errors in `kind-provider.log` before you compare.

## Add a scenario

Add a function to `scenarios.go`. The steps are in `run.go`:

```go
r.startServer()
r.providerConfig(badPW)
r.startProvider()
r.phase("broken")                           // metrics are per phase
r.apply(2*time.Second, roles(200)...)
r.hold(210 * time.Second)
r.phase("fixed")
r.providerConfig(goodPW)
r.waitReady(200, 10*time.Minute)
```

A new kind of fault is a method on `world`, in `simulated.go` and `kind.go`.
A SQL statement that `postgres.go` does not know ends the run with an error.

## What it cannot tell you

- **Changes to the PostgreSQL client** (`pkg/clients/postgresql`): the fake
  replaces it. Use kind.
- **Changes to a controller's `Setup` or to flag defaults in `main.go`**: the
  simulator has copies, in `sim_seam.go` in each controller and `options` in
  `manager.go`. Change those too.
- **Refused logins at `max_connections`**: not modelled.
- MySQL, MSSQL, the namespaced kinds, Extension and DefaultPrivileges.
- What the ProviderConfig controller and Events cost the API server: neither
  runs in the simulation.
- Races between watches: fake watch events arrive in order, 0.3 ms after the
  response to the write, as measured on kind.
- The time a statement takes on your server: `costs` in `simulated.go` was
  measured on kind on a laptop.
