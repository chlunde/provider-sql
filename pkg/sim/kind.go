//go:build simtest

package sim

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	pgv1 "github.com/crossplane-contrib/provider-sql/apis/cluster/postgresql/v1alpha1"
)

const (
	repo        = "../.."
	metricsAddr = "127.0.0.1:18090"
	cluster     = "sim"
	pgName      = "sim-pg" // Docker container name
)

// kind runs the provider from this checkout on the host. It connects to
// the kind cluster and a separate PostgreSQL container.
//
//	provider binary ──▶ kind: API server, etcd
//	   │ --debug log       │ watch: Ready and Synced
//	   │  "Reconciling"    ▼
//	   ├──────────────▶ record
//	   ▼                   ▲
//	sim-pg (Docker) ───────┘ docker logs: logins
type kind struct {
	ctx    context.Context
	cancel context.CancelFunc
	rec    *record
	c      client.WithWatch
	dir    string // Temporary directory for the provider and kubeconfig.
	log    string // Provider log path.
	prov   *proc
	pgLog  *proc // Nil before the first start. startServer relies on this.
}

func newKind(ctx context.Context, rec *record, dir, log string) (_ *kind, err error) {
	// Give the provider and clients a kubeconfig with only the kind-sim
	// context so they do not use the current context by mistake.
	conf, err := sh(ctx, "kubectl", "config", "view", "--minify", "--flatten", "--context", "kind-"+cluster)
	if err != nil {
		return nil, fmt.Errorf("%w\nto create the cluster, run kind create cluster --name %s", err, cluster)
	}
	k := &kind{rec: rec, dir: dir, log: log}
	if err := os.WriteFile(k.path("kubeconfig"), []byte(conf), 0o600); err != nil {
		return nil, err
	}
	if _, err := sh(ctx, "go", "build", "-C", repo, "-o", k.path("provider"), "./cmd/provider"); err != nil {
		return nil, err
	}
	for _, args := range [][]string{{"apply", "--server-side", "-f", filepath.Join(repo, "package/crds")},
		{"wait", "--for=condition=Established", "crd", "--all", "--timeout=60s"}} {
		if _, err := sh(ctx, "kubectl", append([]string{"--kubeconfig", k.path("kubeconfig")}, args...)...); err != nil {
			return nil, err
		}
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", k.path("kubeconfig"))
	if err != nil {
		return nil, err
	}
	cfg.QPS = -1 // Let the scenario control the request rate.
	if k.c, err = client.NewWithWatch(cfg, client.Options{Scheme: newScheme()}); err != nil {
		return nil, err
	}
	k.ctx, k.cancel = context.WithCancel(ctx)
	defer func() {
		if err != nil {
			k.cancel()
		}
	}()
	for _, l := range lists() {
		if err := k.c.List(ctx, l); err != nil {
			return nil, err
		}
		if n := meta.LenList(l); n > 0 {
			return nil, fmt.Errorf("found %d objects in %T. Use an empty kind cluster named sim", n, l)
		}
		go k.watch(l)
	}
	return k, nil
}

func (k *kind) path(name string) string { return filepath.Join(k.dir, name) }

// sh includes the command output in any error.
func sh(ctx context.Context, name string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, out)
	}
	return string(out), nil
}

// lists defines which resources must be absent at startup and the order
// in which cleanup deletes them.
func lists() []client.ObjectList {
	return []client.ObjectList{&pgv1.GrantList{}, &pgv1.SchemaList{}, &pgv1.DatabaseList{}, &pgv1.RoleList{},
		&pgv1.ProviderConfigUsageList{}, &pgv1.ProviderConfigList{}}
}

// watch records Ready and Synced changes. The API server can close the
// watch, so retry when it ends. This loop does not request a fresh list.
func (k *kind) watch(l client.ObjectList) {
	wait.Until(func() {
		w, err := k.c.Watch(k.ctx, l)
		if err != nil {
			return
		}
		for ev := range w.ResultChan() {
			if o, ok := ev.Object.(client.Object); ok && ev.Type != watch.Deleted {
				k.rec.seen(o)
			}
		}
	}, 100*time.Millisecond, k.ctx.Done())
}

func (k *kind) put(ctx context.Context, o client.Object) error { return upsert(ctx, k.c, o) }

func (k *kind) startServer() error {
	args := []string{"start", pgName}
	if k.pgLog == nil {
		_, _ = sh(k.ctx, "docker", "rm", "-fv", pgName) // Remove any container left by a stopped run.
		args = []string{"run", "-d", "--name", pgName, "-p", fmt.Sprintf("127.0.0.1:%d:5432", pgPort),
			"-e", "POSTGRES_PASSWORD=" + goodPW, "postgres:17", "-c", "max_connections=500",
			"-c", "log_connections=on", "-c", "log_disconnections=on", "-c", "log_line_prefix=[%p] "}
	}
	if _, err := sh(k.ctx, "docker", args...); err != nil {
		return err
	}
	since, err := sh(k.ctx, "docker", "inspect", "-f", "{{.State.StartedAt}}", pgName)
	if err != nil {
		return err
	}
	k.pgLog, err = k.start(exec.CommandContext(k.ctx, "docker", "logs", "-f", "--since="+strings.TrimSpace(since), pgName), k.pgLine())
	for start := time.Now(); err == nil; time.Sleep(100 * time.Millisecond) {
		// Check TCP because the temporary server that initializes the
		// database on first start accepts only socket connections.
		_, down := sh(k.ctx, "docker", "exec", pgName, "pg_isready", "-U", "postgres", "-h", "127.0.0.1")
		if down == nil {
			return nil
		}
		if time.Since(start) > time.Minute {
			return down
		}
	}
	return err
}

func (k *kind) stopServer() error {
	k.pgLog.ending.Store(true)
	if _, err := sh(k.ctx, "docker", "stop", pgName); err != nil {
		return err
	}
	<-k.pgLog.done
	return nil
}

// proc tracks a process whose output supplies measurements.
type proc struct {
	*exec.Cmd
	ending atomic.Bool   // True means the process may exit now. Any other exit fails the run.
	done   chan struct{} // Closes after we read the output and wait for exit.
}

// start sends each line from stdout and stderr to f.
func (k *kind) start(cmd *exec.Cmd, f func(string)) (*proc, error) {
	p := &proc{Cmd: cmd, done: make(chan struct{})}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		defer close(p.done)
		s := bufio.NewScanner(out)
		s.Buffer(nil, 1<<20)
		for s.Scan() {
			f(s.Text())
		}
		if !p.ending.Load() && k.ctx.Err() == nil {
			k.rec.fail(fmt.Errorf("%s output ended unexpectedly (scanner error %v). Provider log: %s", cmd.Path, s.Err(), k.log))
		}
		_ = out.Close() // A scan error could leave the process blocked on a full pipe.
		_ = cmd.Wait()
	}()
	return p, nil
}

// pgLine tracks sessions by PostgreSQL process ID.
//
//	[71] LOG:  connection authorized: user=postgres database=x
//	[71] FATAL:  database "x" does not exist
//	[71] LOG:  disconnection: session time: ...
//
// PostgreSQL logs "authorized" before it checks the database name.
// Count a successful login only when the session disconnects.
func (k *kind) pgLine() func(string) {
	open := map[string]bool{}
	return func(l string) {
		pid, msg, _ := strings.Cut(l, "] ")
		switch {
		case strings.HasPrefix(msg, "LOG:  connection authorized"):
			open[pid] = true
			k.rec.sessions(len(open))
		case strings.HasPrefix(msg, "FATAL:  password authentication failed"):
			k.rec.login(failPW)
		case strings.HasPrefix(msg, "FATAL:  database \""):
			delete(open, pid)
			k.rec.login(failNoDB)
		case strings.HasPrefix(msg, "LOG:  disconnection") && open[pid]:
			delete(open, pid)
			k.rec.login(okLogin)
		}
	}
}

func (k *kind) startProvider(poll time.Duration) error {
	if answers() { // An existing server could make the new provider appear ready.
		return fmt.Errorf("metrics endpoint %s already responds. Check for a provider left by a stopped run", metricsAddr)
	}
	log, err := os.OpenFile(k.log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	cmd := exec.Command(k.path("provider"), "--debug", "--poll="+poll.String(), "--metrics-bind-address="+metricsAddr)
	cmd.Env = append(os.Environ(), "KUBECONFIG="+k.path("kubeconfig"))
	k.prov, err = k.start(cmd, func(l string) {
		_, _ = fmt.Fprintln(log, l)
		k.providerLine(l)
	})
	if err != nil {
		return err
	}
	for start := time.Now(); !answers(); time.Sleep(50 * time.Millisecond) {
		if err := k.rec.failed(); err != nil {
			return err
		}
		if time.Since(start) > 30*time.Second {
			return fmt.Errorf("provider metrics unavailable at %s after 30s. Check %s", metricsAddr, k.log)
		}
	}
	return nil
}

func answers() bool {
	r, err := http.Get("http://" + metricsAddr + "/metrics")
	if err != nil {
		return false
	}
	return r.Body.Close() == nil
}

// providerLine counts reconcile starts from provider debug logs like this one.
//
//	<time> DEBUG provider-sql Reconciling {"controller": "managed/role...", "request": {"name":"r-0001"}}
func (k *kind) providerLine(l string) {
	_, kv, ok := strings.Cut(l, "\tReconciling\t")
	if !ok {
		return
	}
	var v struct {
		Controller string
		Request    struct{ Name string }
	}
	if err := json.Unmarshal([]byte(kv), &v); err != nil {
		k.rec.fail(fmt.Errorf("cannot parse provider log line %q: %w", l, err))
		return
	}
	if kind := kindOf(v.Controller); kind != "" {
		k.rec.reconcile(kind + "/" + v.Request.Name)
	}
}

func (k *kind) stopProvider() {
	if k.prov == nil {
		return
	}
	k.prov.ending.Store(true)
	_ = k.prov.Process.Signal(syscall.SIGTERM)
	kill := time.AfterFunc(30*time.Second, func() { _ = k.prov.Process.Kill() })
	<-k.prov.done
	kill.Stop()
	k.prov = nil
}

// close tries to remove sim-pg, all objects of the types in lists and the
// matching ProviderConfig Secrets. It clears finalizers because the provider
// has stopped. Use a dedicated cluster. Cleanup does not check ownership.
func (k *kind) close() {
	k.stopProvider()
	k.cancel()
	ctx := context.Background()
	_, _ = sh(ctx, "docker", "rm", "-fv", pgName)
	for _, l := range lists() {
		if err := k.c.List(ctx, l); err != nil {
			k.rec.fail(err)
			continue
		}
		objs, _ := meta.ExtractList(l)
		for _, x := range objs {
			o := x.(client.Object)
			_ = k.c.Patch(ctx, o, client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"finalizers":null}}`)))
			_ = k.c.Delete(ctx, o)
			if _, ok := o.(*pgv1.ProviderConfig); ok {
				_ = k.c.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: o.GetName(), Namespace: "default"}})
			}
		}
	}
}
