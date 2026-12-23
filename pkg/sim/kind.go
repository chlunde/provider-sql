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
	pgName      = "sim-pg" // container
)

// kind is the real world: the provider built from this checkout runs on the
// host, against a kind cluster with only the CRDs and PostgreSQL containers.
//
//	provider binary ──▶ kind: API server, etcd
//	   │ --debug log       │ watch: Ready
//	   │  "Reconciling"    ▼
//	   ├──────────────▶ record
//	   ▼                   ▲
//	sim-pg (docker) ───────┘ docker logs: logins
type kind struct {
	ctx    context.Context
	cancel context.CancelFunc
	rec    *record
	c      client.WithWatch
	dir    string // provider binary and its kubeconfig
	log    string // file for the provider's output
	prov   *proc  // the running provider
	pgLog  *proc  // docker logs of PostgreSQL; nil before its first start
}

func newKind(ctx context.Context, rec *record, dir, log string) (_ *kind, err error) {
	// One file with one context, so nothing here can reach another cluster.
	conf, err := sh(ctx, "kubectl", "config", "view", "--minify", "--flatten", "--context", "kind-"+cluster)
	if err != nil {
		return nil, fmt.Errorf("%w\ncreate the cluster with: kind create cluster --name %s", err, cluster)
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
	cfg.QPS = -1 // the scenario sets the pace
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
			return nil, fmt.Errorf("the cluster already has %d %T, from a run that was killed? Delete the cluster and create it again", n, l)
		}
		go k.watch(l)
	}
	return k, nil
}

func (k *kind) path(name string) string { return filepath.Join(k.dir, name) }

// sh runs a command; its output is part of the error.
func sh(ctx context.Context, name string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, out)
	}
	return string(out), nil
}

// lists are the kinds a run makes, in the order to delete them.
func lists() []client.ObjectList {
	return []client.ObjectList{&pgv1.GrantList{}, &pgv1.SchemaList{}, &pgv1.DatabaseList{}, &pgv1.RoleList{},
		&pgv1.ProviderConfigUsageList{}, &pgv1.ProviderConfigList{}}
}

// watch records Ready until the run ends. The API server ends a watch now and
// then; the next one starts with the current state of every object.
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
		_, _ = sh(k.ctx, "docker", "rm", "-fv", pgName) // from a run that was killed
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
		// -h: on its first start the image runs a server to set up, on the socket only.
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
	_, err := sh(k.ctx, "docker", "stop", pgName)
	<-k.pgLog.done
	return err
}

// proc is a process whose output is part of the measurement.
type proc struct {
	*exec.Cmd
	ending atomic.Bool   // it may end now; before that, its end fails the run
	done   chan struct{} // closed after its last line and its exit
}

// start starts cmd and calls f with every line it prints.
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
			k.rec.fail(fmt.Errorf("lost the output of %s (%v), see %s", cmd.Path, s.Err(), k.log))
		}
		_ = out.Close() // if the scan failed, cmd must not block on a full pipe
		_ = cmd.Wait()
	}()
	return p, nil
}

// pgLine counts logins and open sessions, by backend:
//
//	[71] LOG:  connection authorized: user=postgres database=x
//	[71] FATAL:  database "x" does not exist
//	[71] LOG:  disconnection: session time: ...
//
// "authorized" comes before the database is looked up, so a login counts as ok
// only at its disconnection.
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
	if answers() { // or a scenario would run without its own provider
		return fmt.Errorf("something already listens on %s, the provider of a run that was killed?", metricsAddr)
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
			return fmt.Errorf("the provider does not answer on %s, see %s", metricsAddr, k.log)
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

// providerLine records the managed reconciler's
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
		k.rec.fail(fmt.Errorf("provider log line %q: %w", l, err))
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

// close removes the containers and every object the run made. No provider is
// left to remove the finalizers.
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
