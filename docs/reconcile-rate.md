# Reconcile rate and concurrency

Three provider flags control the load that provider-sql places on database servers and the Kubernetes API server.

`--max-reconcile-rate` (default `10`) caps reconciles per second across all managed resource controllers,
with bursts of up to 10 times that rate.
Each reconcile waits for its turn before it runs, so a burst after a restart or a large apply is spread out.
A resource that keeps failing, for example because its ProviderConfig has a wrong password,
still backs off exponentially, up to 60s between retries.
Every retry is a database login, so this keeps a handful of broken resources from tripping a failed-login lockout.

`--max-concurrent-reconciles` (default `32`) sets how many resources each controller reconciles at the same time.
A reconcile waiting for its turn counts toward that limit.

`--max-sessions-per-server` (default `7`) sets how many resources may use one database server (`host:port`) at the same time.
A resource waiting for a free slot on its server retries in less than a second. These retries do not count toward `--max-reconcile-rate`.

The provider refuses to start if `--max-reconcile-rate` or `--max-concurrent-reconciles` is 0 or less.

Set them through a `DeploymentRuntimeConfig`:

```yaml
apiVersion: pkg.crossplane.io/v1beta1
kind: DeploymentRuntimeConfig
metadata:
  name: provider-sql
spec:
  deploymentTemplate:
    spec:
      selector: {}
      template:
        spec:
          containers:
            - name: package-runtime
              args:
                - --max-reconcile-rate=5
                - --max-concurrent-reconciles=20
```

Raise `--max-reconcile-rate` for a large installation.
The provider schedules each resource for a check once per `--poll` interval.
With the defaults (`10` per second, `--poll=10m`), the provider cannot check more than 6000 resources every 10 minutes.
Creating 1000 resources at once takes several minutes.
Lower `--max-sessions-per-server` to protect a small database server.
Raise `--max-concurrent-reconciles` when reconciles are slow, for example against a remote server,
and the rate limit is not what holds them back.
