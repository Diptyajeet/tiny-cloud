package api

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Diptyajeet/tiny-cloud/internal/reconcile"
	"github.com/Diptyajeet/tiny-cloud/internal/store"
)

// collector turns the current state into metrics on every scrape, so there
// are no counters that could drift away from the truth.
type collector struct{ s *Server }

func desc(name, help string, labels ...string) *prometheus.Desc {
	return prometheus.NewDesc("tcloud_"+name, help, labels, nil)
}

var (
	mWanted   = desc("app_replicas_wanted", "Replicas an app should have.", "app")
	mHealthy  = desc("app_replicas_healthy", "Replicas that receive traffic.", "app")
	mRelease  = desc("app_release", "Number of the running release.", "app")
	mFailures = desc("app_crashes_in_a_row", "Crashes since the app was last stable.", "app")
	mRate     = desc("app_requests_per_second", "Request rate over the last ten seconds.", "app")
	mCPU      = desc("container_cpu_cores", "CPU in use.", "app", "instance", "node")
	mMem      = desc("container_memory_bytes", "Memory in use.", "app", "instance", "node")
	mUp       = desc("node_up", "1 while a machine reports.", "node")
	mNodeMem  = desc("node_memory_bytes", "Memory offered to containers.", "node")
	mNodeUsed = desc("node_memory_assigned_bytes", "Memory assigned to containers.", "node")
	mDeploys  = desc("deploys", "Remembered deploys by phase.", "phase")
)

func (c collector) Describe(ch chan<- *prometheus.Desc) { prometheus.DescribeByCollect(c, ch) }

func (c collector) Collect(ch chan<- prometheus.Metric) {
	g := func(d *prometheus.Desc, v float64, l ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, l...)
	}
	c.s.view(func(c *reconcile.Controller) {
		healthy, used := map[string]float64{}, map[string]float64{}
		for id, i := range c.St.Instances {
			used[i.Node] += float64(i.Memory)
			if i.Phase == store.Ready && i.Healthy {
				healthy[i.App]++
			}
			if o, ok := c.Observed(id); ok && o.State == reconcile.Running {
				g(mCPU, o.CPU, i.App, id, i.Node)
				g(mMem, float64(o.Memory), i.App, id, i.Node)
			}
		}
		for n, a := range c.St.Apps {
			g(mWanted, float64(a.Replicas), n)
			g(mHealthy, healthy[n], n)
			g(mRelease, float64(a.Stable), n)
			g(mFailures, float64(a.Failures), n)
			g(mRate, c.Rate(n), n)
		}
		for name, n := range c.St.Nodes {
			up := 1.0
			if n.Dead {
				up = 0
			}
			g(mUp, up, name)
			g(mNodeMem, float64(n.Memory), name)
			g(mNodeUsed, used[name], name)
		}
		phases := map[store.DeployPhase]float64{store.Succeeded: 0, store.Failed: 0}
		for _, d := range c.St.Deploys {
			phases[d.Phase]++
		}
		for p, n := range phases {
			g(mDeploys, n, string(p))
		}
	})
}

func (s *Server) metrics() http.Handler {
	r := prometheus.NewRegistry()
	r.MustRegister(collector{s}, collectors.NewGoCollector())
	return promhttp.HandlerFor(r, promhttp.HandlerOpts{})
}
