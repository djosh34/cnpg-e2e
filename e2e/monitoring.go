package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/testcontainers/testcontainers-go"
)

// The monitoring outside k3s, stock images with the files of monitoring/:
// the OTel service the collectors in k3s send to, Prometheus as the rule
// evaluator, Alertmanager, and Grafana with the dashboard. The e2e is the
// receiver of monitoring/alertmanager.yaml.
const (
	otelIP         = "10.77.0.50"
	prometheusIP   = "10.77.0.51"
	alertmanagerIP = "10.77.0.52"
	grafanaIP      = "10.77.0.53"

	otelName         = "otel.example.test"
	prometheusName   = "prometheus.example.test"
	alertmanagerName = "alertmanager.example.test"
	grafanaName      = "grafana.example.test"
	receiverName     = "alerts.example.com"
	receiverPort     = "8443"

	// Grafana's data source of monitoring/grafana/datasources.yaml.
	grafanaSource   = "prometheus"
	grafanaPassword = "example-password"
	grafanaURL      = "http://admin:" + grafanaPassword + "@" + grafanaIP + ":3000"
)

// runMonitoring starts the monitoring and the receiver, and waits until
// each answers.
func (l *lab) runMonitoring(ctx context.Context, images map[string]string) (*monitoring, error) {
	cert, key, err := l.root.serverCert(otelName)
	if err != nil {
		return nil, err
	}
	ca := string(l.root.certPEM)
	containers := []labContainer{
		{
			name: "otel", ip: otelIP, image: images["otel"], cmd: []string{"--config=/etc/otel/config.yaml"},
			files:     map[string]string{"/tls/tls.crt": string(cert), "/tls/tls.key": string(key), "/tls/ca.crt": ca},
			hostFiles: map[string]string{"/etc/otel/config.yaml": "monitoring/otel.yaml"},
		},
		{
			name: "prometheus", ip: prometheusIP, image: images["prometheus"],
			cmd: []string{"--config.file=/etc/prometheus/prometheus.yml", "--storage.tsdb.path=/prometheus", "--web.enable-remote-write-receiver"},
			hostFiles: map[string]string{
				"/etc/prometheus/prometheus.yml": "monitoring/prometheus.yml", "/etc/prometheus/rules.yaml": "monitoring/rules.yaml",
			},
		},
		{
			name: "alertmanager", ip: alertmanagerIP, image: images["alertmanager"],
			cmd:       []string{"--config.file=/etc/alertmanager/alertmanager.yml", "--storage.path=/alertmanager", "--cluster.listen-address="},
			files:     map[string]string{"/etc/ssl/certs/ca-certificates.crt": ca},
			hostFiles: map[string]string{"/etc/alertmanager/alertmanager.yml": "monitoring/alertmanager.yaml"},
		},
		{
			name: "grafana", ip: grafanaIP, image: images["grafana"],
			hostFiles: map[string]string{
				"/etc/grafana/provisioning/datasources/e2e.yaml": "monitoring/grafana/datasources.yaml",
				"/etc/grafana/provisioning/dashboards/e2e.yaml":  "monitoring/grafana/dashboards.yaml",
				"/etc/grafana/dashboards/dashboard.json":         "monitoring/grafana/dashboard.json",
			},
			opts: []testcontainers.ContainerCustomizer{testcontainers.WithEnv(map[string]string{"GF_SECURITY_ADMIN_PASSWORD": grafanaPassword})},
		},
	}
	for _, c := range containers {
		if _, err := l.run(ctx, c); err != nil {
			return nil, err
		}
	}
	data, err := os.ReadFile("monitoring/grafana/dashboard.json")
	if err != nil {
		return nil, err
	}
	var dashboard struct {
		UID string `json:"uid"`
	}
	if err := json.Unmarshal(data, &dashboard); err != nil {
		return nil, fmt.Errorf("monitoring/grafana/dashboard.json: %w", err)
	}
	m := &monitoring{http: &http.Client{Timeout: 20 * time.Second}, dashboard: dashboard.UID}
	if err := m.receive(l.root); err != nil {
		return nil, err
	}
	err = poll(ctx, time.Now().Add(2*time.Minute), func(ctx context.Context) error {
		return errors.Join(
			m.get(ctx, "http://"+otelIP+":13133/", nil),
			m.get(ctx, "http://"+prometheusIP+":9090/-/ready", nil),
			m.get(ctx, "http://"+alertmanagerIP+":9093/-/ready", nil),
			m.get(ctx, grafanaURL+"/api/health", nil),
		)
	})
	return m, err
}

// monitoring is the e2e's view of the monitoring: Prometheus's,
// Alertmanager's and Grafana's APIs, and the notifications the receiver got.
type monitoring struct {
	http      *http.Client
	dashboard string // the uid of the dashboard
	server    *http.Server

	mu            sync.Mutex
	notifications []notification
}

// One alert of a notification Alertmanager sent the receiver.
type notification struct {
	at     time.Time
	labels map[string]string
	status string // firing or resolved
}

// receive serves the receiver of alertmanager.yaml on the lab network's
// gateway, this machine's address there, with a certificate of the CA.
func (m *monitoring) receive(root *ca) error {
	cert, key, err := root.serverCert(receiverName)
	if err != nil {
		return err
	}
	pair, err := tls.X509KeyPair(cert, key)
	if err != nil {
		return err
	}
	listener, err := tls.Listen("tcp", net.JoinHostPort(gatewayIP, receiverPort),
		&tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12})
	if err != nil {
		return err
	}
	m.server = &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(m.notified)}
	go func() {
		if err := m.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			say(os.Stderr, "e2e: the receiver: %v\n", err)
		}
	}()
	return nil
}

func (m *monitoring) close() error { return m.server.Close() }

// notified keeps the alerts of one webhook notification of Alertmanager.
func (m *monitoring) notified(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Alerts []struct {
			Status string            `json:"status"`
			Labels map[string]string `json:"labels"`
		} `json:"alerts"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, a := range body.Alerts {
		m.notifications = append(m.notifications, notification{at: time.Now(), labels: a.Labels, status: a.Status})
	}
}

// sent: since from, the receiver got an alert with the labels, with that
// status: firing or resolved.
func (m *monitoring) sent(labels map[string]string, status string, from time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, n := range m.notifications {
		if n.status == status && !n.at.Before(from) && hasLabels(n.labels, labels) {
			return nil
		}
	}
	return fmt.Errorf("the receiver got no notification of %s %s", selector(labels), status)
}

// hasLabels: got has each of the labels, where "" means that it lacks the
// label, as in a PromQL matcher.
func hasLabels(got, labels map[string]string) bool {
	for k, v := range labels {
		if got[k] != v {
			return false
		}
	}
	return true
}

// selector is a PromQL selector of the labels, in a fixed order.
func selector(labels map[string]string) string {
	var matchers []string
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		matchers = append(matchers, fmt.Sprintf("%s=%q", k, labels[k]))
	}
	return "{" + strings.Join(matchers, ", ") + "}"
}

// get fetches url and decodes its JSON into out, when out is not nil.
func (m *monitoring) get(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	return callJSON(m.http, req, out)
}

// A series of a Prometheus query result.
type series struct {
	Metric map[string]string `json:"metric"`
	Value  [2]any            `json:"value"`
}

// query runs a PromQL query at Prometheus, or through Grafana's data source
// when grafana is true.
func (m *monitoring) query(ctx context.Context, promql string, grafana bool) ([]series, error) {
	base := "http://" + prometheusIP + ":9090"
	if grafana {
		base = grafanaURL + "/api/datasources/proxy/uid/" + grafanaSource
	}
	var resp struct {
		Status string `json:"status"`
		Data   struct {
			Result []series `json:"result"`
		} `json:"data"`
	}
	if err := m.get(ctx, base+"/api/v1/query?query="+url.QueryEscape(promql), &resp); err != nil {
		return nil, err
	}
	if resp.Status != "success" {
		return nil, fmt.Errorf("query %s: status %q", promql, resp.Status)
	}
	return resp.Data.Result, nil
}

// pods are the values of the pod label of a query's result.
func (m *monitoring) pods(ctx context.Context, promql string) (map[string]bool, error) {
	result, err := m.query(ctx, promql, false)
	if err != nil {
		return nil, err
	}
	pods := map[string]bool{}
	for _, s := range result {
		pods[s.Metric["pod"]] = true
	}
	return pods, nil
}

// values are the values of a query's result by its pod label.
func (m *monitoring) values(ctx context.Context, promql string) (map[string]float64, error) {
	result, err := m.query(ctx, promql, false)
	if err != nil {
		return nil, err
	}
	values := map[string]float64{}
	for _, s := range result {
		text, ok := s.Value[1].(string)
		if !ok {
			return nil, fmt.Errorf("query %s: the value of %v is not a string", promql, s.Metric)
		}
		v, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return nil, fmt.Errorf("query %s: %w", promql, err)
		}
		values[s.Metric["pod"]] = v
	}
	return values, nil
}

// firing are the alerts that fire now, and fired those that fired since
// from, each as "<alertname> <pod>".
func (m *monitoring) firing(ctx context.Context) (map[string]bool, error) {
	return m.alerts(ctx, `ALERTS{alertstate="firing"}`)
}

func (m *monitoring) fired(ctx context.Context, from time.Time) (map[string]bool, error) {
	window := int(time.Since(from).Seconds()) + 1
	return m.alerts(ctx, fmt.Sprintf(`max by (alertname, pod) (max_over_time(ALERTS{alertstate="firing"}[%ds]))`, window))
}

// alertFires: an alert with the labels fires now, or, when from is not zero,
// fired since from.
func (m *monitoring) alertFires(ctx context.Context, labels map[string]string, from time.Time) (bool, error) {
	firing := maps.Clone(labels)
	firing["alertstate"] = "firing"
	promql := "ALERTS" + selector(firing)
	if !from.IsZero() {
		promql = fmt.Sprintf("max_over_time(%s[%ds])", promql, int(time.Since(from).Seconds())+1)
	}
	result, err := m.query(ctx, promql, false)
	return len(result) > 0, err
}

func (m *monitoring) alerts(ctx context.Context, promql string) (map[string]bool, error) {
	result, err := m.query(ctx, promql, false)
	if err != nil {
		return nil, err
	}
	alerts := map[string]bool{}
	for _, s := range result {
		alerts[alertKey(s.Metric["alertname"], s.Metric["pod"])] = true
	}
	return alerts, nil
}

func alertKey(name, pod string) string {
	if pod == "" {
		pod = "-"
	}
	return name + " " + pod
}

// amState is the state Alertmanager holds the alert with the labels in:
// active, suppressed, or "" when it has none.
func (m *monitoring) amState(ctx context.Context, labels map[string]string) (string, error) {
	var alerts []struct {
		Labels map[string]string `json:"labels"`
		Status struct {
			State string `json:"state"`
		} `json:"status"`
	}
	if err := m.get(ctx, "http://"+alertmanagerIP+":9093/api/v2/alerts", &alerts); err != nil {
		return "", err
	}
	for _, a := range alerts {
		if hasLabels(a.Labels, labels) {
			return a.Status.State, nil
		}
	}
	return "", nil
}

// amSend sends Alertmanager the critical alert name for pod of the
// database, for 2 min, as the rule evaluator would.
func (m *monitoring) amSend(ctx context.Context, name, pod string) error {
	body, err := json.Marshal([]map[string]any{{
		"labels": map[string]string{
			"alertname": name, "severity": "critical", "namespace": namespace, "cluster": clusterName, "pod": pod,
		},
		"endsAt": time.Now().Add(2 * time.Minute).UTC().Format(time.RFC3339),
	}})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+alertmanagerIP+":9093/api/v2/alerts", strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return callJSON(m.http, req, nil)
}

// A panel of the dashboard: its queries, and the queries whose value it
// shows in red, by their refId.
type panel struct {
	Title   string `json:"title"`
	Type    string `json:"type"`
	Targets []struct {
		Expr  string `json:"expr"`
		RefID string `json:"refId"`
	} `json:"targets"`
	FieldConfig struct {
		Overrides []struct {
			Matcher struct {
				ID      string `json:"id"`
				Options string `json:"options"`
			} `json:"matcher"`
			Properties []struct {
				ID    string          `json:"id"`
				Value json.RawMessage `json:"value"`
			} `json:"properties"`
		} `json:"overrides"`
	} `json:"fieldConfig"`
	Panels []json.RawMessage `json:"panels"`
}

// dashboardVars sets the dashboard's variables to the database.
var dashboardVars = strings.NewReplacer("$namespace", namespace, "$cluster", clusterName, "$__rate_interval", "1m")

// panels are the panels of the dashboard as Grafana has it, those in rows
// included.
func (m *monitoring) panels(ctx context.Context) ([]panel, error) {
	var resp struct {
		Dashboard struct {
			Panels []panel `json:"panels"`
		} `json:"dashboard"`
	}
	if err := m.get(ctx, grafanaURL+"/api/dashboards/uid/"+m.dashboard, &resp); err != nil {
		return nil, err
	}
	var panels []panel
	for _, p := range resp.Dashboard.Panels {
		panels = append(panels, p)
		for _, raw := range p.Panels {
			var inner panel
			if err := json.Unmarshal(raw, &inner); err != nil {
				return nil, err
			}
			panels = append(panels, inner)
		}
	}
	return panels, nil
}

// statPanel is the dashboard's first stat panel with the title.
func (m *monitoring) statPanel(ctx context.Context, title string) (panel, error) {
	panels, err := m.panels(ctx)
	if err != nil {
		return panel{}, err
	}
	for _, p := range panels {
		if p.Title == title && p.Type == "stat" {
			return p, nil
		}
	}
	return panel{}, fmt.Errorf("the dashboard has no stat panel %s", title)
}

// dashboardHasData: Grafana has the dashboard, and each of its panels gets
// data through Grafana's data source: at least one value that is not NaN,
// with the dashboard's variables set to the database.
func (m *monitoring) dashboardHasData(ctx context.Context) error {
	panels, err := m.panels(ctx)
	if err != nil {
		return err
	}
	checked := 0
	for _, p := range panels {
		if len(p.Targets) == 0 {
			continue
		}
		values := 0
		for _, t := range p.Targets {
			result, err := m.query(ctx, dashboardVars.Replace(t.Expr), true)
			if err != nil {
				return fmt.Errorf("panel %s: %w", p.Title, err)
			}
			for _, s := range result {
				if v, ok := s.Value[1].(string); ok && v != "NaN" {
					values++
				}
			}
		}
		if values == 0 {
			return fmt.Errorf("dashboard panel %s has no data", p.Title)
		}
		checked++
	}
	if checked == 0 {
		return errors.New("the dashboard has no panel with a query")
	}
	return nil
}

// panelNotRed: the stat panel with the title shows nothing in red now, as
// it does while its alert fires: every query it colours red has no result.
// A NaN result shows as red "Missing".
func (m *monitoring) panelNotRed(ctx context.Context, title string) error {
	p, err := m.statPanel(ctx, title)
	if err != nil {
		return err
	}
	red, err := p.redQueries()
	if err != nil {
		return err
	}
	for _, t := range p.Targets {
		if !red[t.RefID] {
			continue
		}
		result, err := m.query(ctx, dashboardVars.Replace(t.Expr), true)
		if err != nil {
			return err
		}
		if len(result) > 0 {
			return fmt.Errorf("the dashboard's %s panel shows %v in red", title, result[0].Value[1])
		}
	}
	return nil
}

// longestGap is the longest time a panel did not show a pod: the longest
// run of evaluations from from to end, every step seconds, missing from
// shown, one step each.
func longestGap(shown map[int64]bool, from, end, step int64) time.Duration {
	var run, longest int64
	for t := from; t <= end; t += step {
		run += step
		if shown[t] {
			run = 0
		}
		longest = max(longest, run)
	}
	return time.Duration(longest) * time.Second
}

// redQueries are the refIds of the queries the panel shows in red.
func (p panel) redQueries() (map[string]bool, error) {
	red := map[string]bool{}
	for _, o := range p.FieldConfig.Overrides {
		for _, prop := range o.Properties {
			if o.Matcher.ID != "byFrameRefID" || prop.ID != "color" {
				continue
			}
			var color struct {
				FixedColor string `json:"fixedColor"`
			}
			if err := json.Unmarshal(prop.Value, &color); err != nil {
				return nil, fmt.Errorf("the colour of panel %s: %w", p.Title, err)
			}
			if color.FixedColor == "red" {
				red[o.Matcher.Options] = true
			}
		}
	}
	if len(red) == 0 {
		return nil, fmt.Errorf("the dashboard's %s panel has no query it shows in red", p.Title)
	}
	return red, nil
}

// shownSince: the stat panel with the title never lost one of the pods for
// 60 s, four evaluations every 15 s in a row, from from to now. One missing
// evaluation, as after a change of the Cluster, is no gap on-call needs to
// see. It returns the longest gap.
func (m *monitoring) shownSince(ctx context.Context, title string, pods []string, from time.Time) (time.Duration, error) {
	p, err := m.statPanel(ctx, title)
	if err != nil {
		return 0, err
	}
	if len(p.Targets) != 1 {
		return 0, fmt.Errorf("the dashboard's %s panel has %d queries, not one", title, len(p.Targets))
	}
	const step = 15
	end := time.Now()
	q := url.Values{}
	q.Set("query", dashboardVars.Replace(p.Targets[0].Expr))
	q.Set("start", strconv.FormatInt(from.Unix(), 10))
	q.Set("end", strconv.FormatInt(end.Unix(), 10))
	q.Set("step", strconv.Itoa(step))
	var resp struct {
		Data struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Values [][2]any          `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	err = m.get(ctx, grafanaURL+"/api/datasources/proxy/uid/"+grafanaSource+"/api/v1/query_range?"+q.Encode(), &resp)
	if err != nil {
		return 0, err
	}
	var longest time.Duration
	for _, pod := range pods {
		shown := map[int64]bool{}
		for _, r := range resp.Data.Result {
			for _, v := range r.Values {
				if t, ok := v[0].(float64); ok && r.Metric["pod"] == pod {
					shown[int64(t)] = true
				}
			}
		}
		longest = max(longest, longestGap(shown, from.Unix(), end.Unix(), step))
		if longest >= time.Minute {
			return longest, fmt.Errorf("the dashboard's %s panel lacked %s at %d evaluations in a row, every %d s", title, pod, longest/(step*time.Second), step)
		}
	}
	return longest, nil
}

// everySource: Prometheus has the metrics of every source the rules read:
// for each instance the four compliance checks and its data disk, the
// chart's two certificates and a backup the plugin reports; and no alert
// fires.
func (m *monitoring) everySource(ctx context.Context) error {
	wants := []struct {
		promql string
		n      int
	}{
		{`count by (pod) (cnpg_compliance_violations{cluster="` + clusterName + `"}) == 4`, nodeCount},
		{`cnpg_sample:data_disk_used_ratio{cluster="` + clusterName + `"}`, nodeCount},
		{`cnpg_sample:certificate_expiration_timestamp_seconds{cluster="` + clusterName + `"}`, 2},
		{`max(barman_cloud_cloudnative_pg_io_last_available_backup_timestamp{cluster="` + clusterName + `"}) > 0`, 1},
		{`ALERTS{alertstate="firing"}`, 0},
	}
	for _, want := range wants {
		result, err := m.query(ctx, want.promql, false)
		if err != nil {
			return err
		}
		if len(result) != want.n {
			return fmt.Errorf("%d series of %s, not %d", len(result), want.promql, want.n)
		}
	}
	return nil
}

// history is when each alert was pending and firing since from, as
// Prometheus recorded it, for the state of a failed run: one span per run of
// samples, as "15:04:05 to 15:06:20".
func (m *monitoring) history(ctx context.Context, from time.Time) string {
	const step = 15
	q := url.Values{}
	q.Set("query", "ALERTS")
	q.Set("start", strconv.FormatInt(from.Unix(), 10))
	q.Set("end", strconv.FormatInt(time.Now().Unix(), 10))
	q.Set("step", strconv.Itoa(step))
	var resp struct {
		Data struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Values [][2]any          `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := m.get(ctx, "http://"+prometheusIP+":9090/api/v1/query_range?"+q.Encode(), &resp); err != nil {
		return "The alerts: " + err.Error() + "\n"
	}
	clock := func(t float64) string { return time.Unix(int64(t), 0).UTC().Format(time.TimeOnly) }
	out := "The alerts since the cluster was built, from Prometheus (UTC):\n"
	for _, r := range resp.Data.Result {
		var spans []string
		var first, last float64
		for i, v := range r.Values {
			t, ok := v[0].(float64)
			if !ok {
				continue
			}
			if i > 0 && t-last > step {
				spans = append(spans, clock(first)+" to "+clock(last))
				first = t
			}
			if i == 0 {
				first = t
			}
			last = t
		}
		spans = append(spans, clock(first)+" to "+clock(last))
		out += fmt.Sprintf("  %s %s: %s\n", alertKey(r.Metric["alertname"], r.Metric["pod"]), r.Metric["alertstate"], strings.Join(spans, ", "))
	}
	return out
}

// evidenceQueries are the series that metrics.txt keeps, every 5 s.
var evidenceQueries = []string{
	`ALERTS{alertname=~"CNPGWritesBlocked|CNPGBackupFailing"}`,
	`cnpg_sync_replication_waiting`,
	`cnpg_sync_replication_longest_seconds`,
	`cnpg_sync_waiters_seconds`,
	`cnpg_sync_waiters_xact_seconds`,
	`barman_cloud_cloudnative_pg_io_last_available_backup_timestamp`,
	`barman_cloud_cloudnative_pg_io_last_failed_backup_timestamp`,
	`cnpg_pg_stat_archiver_last_archived_time`,
	`cnpg_pg_stat_archiver_last_failed_time`,
	`cnpg_sample:primary`,
}

// evidence is each of evidenceQueries since from, every 5 s, one line per
// sample: the time (UTC) and the value.
func (m *monitoring) evidence(ctx context.Context, from time.Time) string {
	out := ""
	for _, query := range evidenceQueries {
		q := url.Values{}
		q.Set("query", query)
		q.Set("start", strconv.FormatInt(from.Unix(), 10))
		q.Set("end", strconv.FormatInt(time.Now().Unix(), 10))
		q.Set("step", "5")
		var resp struct {
			Data struct {
				Result []struct {
					Metric map[string]string `json:"metric"`
					Values [][2]any          `json:"values"`
				} `json:"result"`
			} `json:"data"`
		}
		if err := m.get(ctx, "http://"+prometheusIP+":9090/api/v1/query_range?"+q.Encode(), &resp); err != nil {
			out += fmt.Sprintf("## %s\n%v\n\n", query, err)
			continue
		}
		for _, r := range resp.Data.Result {
			out += fmt.Sprintf("## %s %v\n", query, r.Metric)
			for _, v := range r.Values {
				t, ok := v[0].(float64)
				if !ok {
					continue
				}
				out += fmt.Sprintf("%s %v\n", time.Unix(int64(t), 0).UTC().Format(time.TimeOnly), v[1])
			}
			out += "\n"
		}
	}
	return out
}
