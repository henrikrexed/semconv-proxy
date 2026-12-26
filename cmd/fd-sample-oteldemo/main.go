// Command fd-sample-oteldemo emits a MODELED OpenTelemetry-demo telemetry
// sample as OTLP-JSON (traces, metrics, logs), for running the ISI-8543 FD
// validation measurement when a capture from the real OTel-demo cluster is not
// available to this agent.
//
// IMPORTANT — fidelity caveat: this is a model, not customer traffic. Its value
// is that every functional-dependency it contains is a HARD Kubernetes/OTel
// invariant that holds in ANY such deployment, not a pair planted to flatter
// the detector:
//
//   - k8s.pod.name ↔ k8s.pod.uid        : the uid is the pod's identity (1:1)
//   - k8s.pod.name ↔ service.instance.id: OTel sets instance.id per pod (1:1)
//   - k8s.pod.name ↔ k8s.pod.ip         : one IP per pod lifetime (1:1)
//   - k8s.node.name ↔ host.name         : the node IS the host (1:1)
//   - service.name ↔ k8s.deployment.name↔ k8s.container.name (1:1 in the demo)
//   - k8s.pod.name → k8s.node.name       : many pods per node (determined)
//
// and genuinely INDEPENDENT high-card attributes that must NOT collapse:
// enduser.id (random per request), http.url (route+query), plus a near-unique
// request id that must be excluded by the detector's near-unique guard.
//
// Pods churn over the window (restarts mint new pod.name/uid/ip), so the pod
// identity cluster is genuinely high-cardinality — exactly the redundancy the
// spike targets, and invisible to WS3's per-attribute view.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/ptrace"
)

// services in the OTel demo (astronomy shop).
var services = []string{
	"frontend", "cartservice", "checkoutservice", "productcatalogservice",
	"currencyservice", "paymentservice", "shippingservice", "emailservice",
	"recommendationservice", "adservice", "quoteservice", "accountingservice",
	"frauddetectionservice", "loadgenerator", "imageprovider", "kafka",
	"flagd", "otel-collector",
}

var routes = []string{
	"/", "/cart", "/cart/checkout", "/product/{id}", "/currency", "/setCurrency",
	"/api/products", "/api/cart", "/api/checkout", "/api/recommendations",
	"/api/ads", "/health", "/metrics", "/api/quote", "/api/shipping",
	"/api/payment", "/api/email", "/flags", "/api/data", "/api/orders",
	"/api/users", "/api/catalog", "/api/search", "/api/reviews", "/api/images",
	"/api/kafka", "/api/fraud", "/api/accounting", "/api/currency/convert",
	"/api/cart/add", "/api/cart/remove", "/api/checkout/complete",
	"/api/products/featured", "/api/products/trending", "/api/session",
	"/api/config", "/api/telemetry",
}

const (
	numPods  = 300 // distinct pods over the window (with restarts) → high-card
	numUsers = 2000
	numSpans = 6000
)

// podModel holds the per-pod identity cluster — all 1:1 by k8s invariant.
type podModel struct {
	podName    string
	podUID     string
	instanceID string
	podIP      string
	nodeName   string
	hostName   string
	service    string
	deployment string
	container  string
	namespace  string
}

func podFor(i int) podModel {
	svc := services[i%len(services)]
	node := i % 5 // ~5 nodes; many pods per node (pod → node is determined)
	return podModel{
		podName:    fmt.Sprintf("%s-%d-%05d", svc, i%7, i),
		podUID:     fmt.Sprintf("uid-%08x", i*2654435761&0xffffffff),
		instanceID: fmt.Sprintf("%s-inst-%05d", svc, i),
		podIP:      fmt.Sprintf("10.%d.%d.%d", i/256%256, i%256, (i*7)%256),
		nodeName:   fmt.Sprintf("gke-node-%d", node),
		hostName:   fmt.Sprintf("gke-node-%d", node), // node IS the host (1:1)
		service:    svc,
		deployment: svc, // deployment.name == service.name in the demo (1:1)
		container:  svc, // container.name == service.name (1:1)
		namespace:  "otel-demo",
	}
}

func (p podModel) putResource(attrs pcommon.Map) {
	attrs.PutStr("service.name", p.service)
	attrs.PutStr("service.namespace", "opentelemetry-demo")
	attrs.PutStr("service.instance.id", p.instanceID)
	attrs.PutStr("service.version", "1.12.0")
	attrs.PutStr("k8s.pod.name", p.podName)
	attrs.PutStr("k8s.pod.uid", p.podUID)
	attrs.PutStr("k8s.pod.ip", p.podIP)
	attrs.PutStr("k8s.namespace.name", p.namespace)
	attrs.PutStr("k8s.node.name", p.nodeName)
	attrs.PutStr("k8s.deployment.name", p.deployment)
	attrs.PutStr("k8s.container.name", p.container)
	attrs.PutStr("host.name", p.hostName)
	attrs.PutStr("telemetry.sdk.language", "go")
	attrs.PutStr("cloud.region", "us-central1")
}

func main() {
	outDir := flag.String("out", ".", "output directory for OTLP-JSON files")
	flag.Parse()

	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	writeFile(filepath.Join(*outDir, "otel-demo-traces.json"), genTraces(), "traces")
	writeFile(filepath.Join(*outDir, "otel-demo-metrics.json"), genMetrics(), "metrics")
	writeFile(filepath.Join(*outDir, "otel-demo-logs.json"), genLogs(), "logs")
}

func genTraces() []byte {
	td := ptrace.NewTraces()
	byPod := map[string]ptrace.SpanSlice{}
	for i := 0; i < numSpans; i++ {
		p := podFor(i % numPods)
		spans, ok := byPod[p.podName]
		if !ok {
			rs := td.ResourceSpans().AppendEmpty()
			p.putResource(rs.Resource().Attributes())
			ss := rs.ScopeSpans().AppendEmpty()
			ss.Scope().SetName("io.opentelemetry.contrib.http")
			spans = ss.Spans()
			byPod[p.podName] = spans
		}
		sp := spans.AppendEmpty()
		sp.SetName("HTTP " + routes[i%len(routes)])
		a := sp.Attributes()
		a.PutStr("http.route", routes[i%len(routes)])
		a.PutStr("http.request.method", []string{"GET", "POST"}[i%2])
		a.PutInt("http.response.status_code", int64(200+(i%3)*100))
		a.PutStr("http.url", "https://shop.example"+routes[i%len(routes)]+fmt.Sprintf("?q=%d", i%500))
		a.PutStr("enduser.id", fmt.Sprintf("user-%d", i%numUsers)) // independent of pod
		a.PutStr("request.id", fmt.Sprintf("req-%d", i))           // near-unique
	}
	b, err := (&ptrace.JSONMarshaler{}).MarshalTraces(td)
	must(err)
	return b
}

func genMetrics() []byte {
	md := pmetric.NewMetrics()
	for pi := 0; pi < numPods; pi++ {
		p := podFor(pi)
		rm := md.ResourceMetrics().AppendEmpty()
		p.putResource(rm.Resource().Attributes())
		sm := rm.ScopeMetrics().AppendEmpty()
		sm.Scope().SetName("io.opentelemetry.runtime")
		// A few gauges per pod (runtime + a Kepler-style energy metric).
		for _, mn := range []string{"process.runtime.go.mem.heap", "kepler.container.joules.total", "http.server.duration"} {
			m := sm.Metrics().AppendEmpty()
			m.SetName(mn)
			g := m.SetEmptyGauge()
			for k := 0; k < 3; k++ {
				dp := g.DataPoints().AppendEmpty()
				da := dp.Attributes()
				da.PutStr("state", []string{"used", "free", "idle"}[k])
				// a per-datapoint high-card independent label:
				da.PutStr("endpoint", routes[(pi+k)%len(routes)])
			}
		}
	}
	b, err := (&pmetric.JSONMarshaler{}).MarshalMetrics(md)
	must(err)
	return b
}

func genLogs() []byte {
	ld := plog.NewLogs()
	for pi := 0; pi < numPods; pi++ {
		p := podFor(pi)
		rl := ld.ResourceLogs().AppendEmpty()
		p.putResource(rl.Resource().Attributes())
		sl := rl.ScopeLogs().AppendEmpty()
		sl.Scope().SetName("io.opentelemetry.collector.filelog")
		for k := 0; k < 20; k++ {
			lr := sl.LogRecords().AppendEmpty()
			lr.SetSeverityText([]string{"INFO", "WARN", "ERROR"}[k%3])
			la := lr.Attributes()
			la.PutStr("log.file.name", "/var/log/pods/"+p.namespace+"_"+p.podName+".log")
			la.PutStr("enduser.id", fmt.Sprintf("user-%d", (pi*20+k)%numUsers))
		}
	}
	b, err := (&plog.JSONMarshaler{}).MarshalLogs(ld)
	must(err)
	return b
}

func writeFile(path string, b []byte, label string) {
	// collector file exporter writes one batch per line; a single batch is fine.
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "wrote %s (%d bytes) %s\n", path, len(b), label)
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
